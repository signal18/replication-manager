// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/peer"
)

// The remote replication-manager of a CDC link (MONITOR_PLUGIN.md, monitor_cdc): the repman on
// the other side of the link, read so the link shows real remote state, not only what the bucket
// says. repman to repman only, never the CRM.
//   - Identity: the Cloud18 token of audience replication-manager-api that repman obtains from the
//     credential it keeps for the account this instance is registered with
//     (Config.Cloud18InstanceLoginToken), never a typed password, never a token copied by hand. The
//     remote side's ACL decides what that account sees; nothing is widened here.
//   - Bounded: every call has a deadline (cdcRemoteTimeout), the cache holds at most
//     cdcRemoteMaxEntries remotes, the read runs in the background at most every cdcRemoteEvery,
//     never on the monitor's goroutine (F2).
//   - Unreachable: a tracked state (WARN0371) and the bucket's view (the subscriber object) as the
//     fallback, as a server that does not answer.

const (
	cdcRemoteEvery      = 30 * time.Second
	cdcRemoteTimeout    = 10 * time.Second
	cdcRemoteMaxEntries = 64
	cdcRemoteMaxAlerts  = 20
	cdcRemoteMaxServers = 32
)

// CDCRemote is the remote side of a link as its replication-manager answers.
type CDCRemote struct {
	URL       string `json:"url"`
	Cluster   string `json:"cluster"`
	Reachable bool   `json:"reachable"`
	ReadAt    string `json:"readAt,omitempty"`
	Error     string `json:"error,omitempty"`
	// Servers: the remote cluster's servers and their states
	Servers []CDCRemoteServer `json:"servers,omitempty"`
	// Errors, Warnings: the remote cluster's open states (their texts, at most cdcRemoteMaxAlerts)
	Errors   []string `json:"errors,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// Reader: the apply side of the link, its feed as the remote cluster reports it
	Reader *ReplicationStreamStatus `json:"reader,omitempty"`
}

// CDCRemoteServer is a server of the remote cluster.
type CDCRemoteServer struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type cdcRemoteEntry struct {
	mu      sync.Mutex
	last    *CDCRemote
	at      time.Time
	running bool
}

// cdcRemoteToken: the token the background read signs in with; a variable for the tests.
var cdcRemoteToken = func(cluster *Cluster) (string, error) { return cluster.Conf.Cloud18InstanceLoginToken() }

// cdcRemoteOf is the last read of the remote cluster remoteCluster at base (its public API
// address), nil before the first; a read is started in the background when the last one is older
// than cdcRemoteEvery. stream: the index stream of the link, its reader picked by it.
func (cluster *Cluster) cdcRemoteOf(base, remoteCluster, stream string) *CDCRemote {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" || remoteCluster == "" {
		return nil
	}
	key := base + "|" + remoteCluster + "|" + stream
	v, ok := cluster.cdcRemotes.Load(key)
	if !ok {
		n := 0
		cluster.cdcRemotes.Range(func(_, _ any) bool { n++; return n < cdcRemoteMaxEntries })
		if n >= cdcRemoteMaxEntries {
			return &CDCRemote{URL: base, Cluster: remoteCluster, Error: fmt.Sprintf("not read: %d remotes already followed", cdcRemoteMaxEntries)}
		}
		v, _ = cluster.cdcRemotes.LoadOrStore(key, &cdcRemoteEntry{})
	}
	e := v.(*cdcRemoteEntry)
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.running && time.Since(e.at) >= cdcRemoteEvery {
		e.running = true
		go func() {
			r := cluster.readCDCRemote(base, remoteCluster, stream)
			e.mu.Lock()
			e.last, e.at, e.running = r, time.Now(), false
			e.mu.Unlock()
		}()
	}
	if e.last == nil {
		return nil
	}
	r := *e.last
	return &r
}

// readCDCRemote signs in on the remote replication-manager with this instance's Cloud18 token and
// reads the remote cluster's servers, open states and the link's reader.
func (cluster *Cluster) readCDCRemote(base, remoteCluster, stream string) *CDCRemote {
	r := &CDCRemote{URL: base, Cluster: remoteCluster, ReadAt: time.Now().UTC().Format(time.RFC3339)}
	fail := func(err error) *CDCRemote {
		r.Error = err.Error()
		return r
	}
	if _, err := url.ParseRequestURI(base); err != nil {
		return fail(fmt.Errorf("its address %q: %w", base, err))
	}
	token, err := cdcRemoteToken(cluster)
	if err != nil || token == "" {
		return fail(fmt.Errorf("no Cloud18 token of this instance for it: %v", err))
	}
	pc := peer.NewPeerClient(base+"/", cdcRemoteTimeout)
	if err := pc.PeerLoginWithBearer(token, "", ""); err != nil {
		return fail(fmt.Errorf("login: %w", err))
	}
	get := func(path string, into any) error {
		status, body, err := pc.Get(path)
		if err != nil {
			return err
		}
		if status != 200 {
			return fmt.Errorf("%s answered %d", path, status)
		}
		return json.Unmarshal(body, into)
	}
	c := url.PathEscape(remoteCluster)
	var servers []struct {
		Name   string `json:"name"`
		URL    string `json:"url"`
		State  string `json:"state"`
		Source string `json:"sourceClusterName"`
	}
	if err := get("api/clusters/"+c+"/topology/servers", &servers); err != nil {
		return fail(err)
	}
	for _, s := range servers {
		if len(r.Servers) >= cdcRemoteMaxServers {
			break
		}
		if s.Source != "" && s.Source != remoteCluster {
			continue // a child's master the remote cluster follows for its failovers: the child's, not its own
		}
		name := s.URL
		if name == "" {
			name = s.Name
		}
		r.Servers = append(r.Servers, CDCRemoteServer{Name: name, State: s.State})
	}
	var alerts struct {
		Errors []struct {
			Desc string `json:"desc"`
		} `json:"errors"`
		Warnings []struct {
			Desc string `json:"desc"`
		} `json:"warnings"`
	}
	if err := get("api/clusters/"+c+"/topology/alerts", &alerts); err == nil {
		for _, a := range alerts.Errors {
			if len(r.Errors) < cdcRemoteMaxAlerts {
				r.Errors = append(r.Errors, a.Desc)
			}
		}
		for _, a := range alerts.Warnings {
			if len(r.Warnings) < cdcRemoteMaxAlerts {
				r.Warnings = append(r.Warnings, a.Desc)
			}
		}
	}
	var streams []ReplicationStreamStatus
	if err := get("api/clusters/"+c+"/replication-plugin-stream", &streams); err == nil {
		for i := range streams {
			if streams[i].Side == "feed" && (streams[i].Stream == stream || (stream == "" && streams[i].Stream == "all")) {
				s := streams[i]
				r.Reader = &s
				break
			}
		}
	}
	r.Reachable = true
	return r
}
