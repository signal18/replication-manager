// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The S3 CDC stream between replication-manager instances (CDC_CORE.md "The S3 stream", #2473).
// The source cluster publishes the tables of replication-plugin-publish-tables into a bucket
// prefix (publish.toml: the plugin repl-mariadb-mariadb-cdc in its capture role, the cluster's
// master as its source); the destination cluster applies them to its master (feed.toml: the
// same plugin in its apply role). The bucket and its storage are the link's settings on each
// side: an S3 provider of the cluster, a bucket (empty: the provider's own), a prefix. An empty
// provider is the off switch. A provider reached with the Cloud18 SSO gives keys of an hour:
// the source gets them for its Cloud18 account (replication-plugin-publish-cloud18-user,
// empty: the account this instance is registered with; another account it holds no login for
// is refused), the destination signs in with the account and password of its link
// (replication-plugin-feed-cloud18-user and -password, in the credential store); both reach
// that account's folder (the token's sub). The keys go to the plugin in its environment and
// are renewed on its stdin (wire.InputS3Credentials), never written to a file or a log.

const (
	publishTOMLName = "publish.toml"
	// replStreamPlugin: the plugin of both ends, MariaDB to MariaDB (InnoDB)
	replStreamPlugin = "innodb"
)

// replStreamKeysRenew: the keys pushed again to a running plugin this often (they live an hour)
var replStreamKeysRenew = 20 * time.Minute

var replStreamPrefixRe = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)

// CheckReplicationStreamPrefix refuses a prefix that is not a path of plain names.
func CheckReplicationStreamPrefix(p string) error {
	if p == "" || replStreamPrefixRe.MatchString(p) && !strings.Contains(p, "..") {
		return nil
	}
	return fmt.Errorf("%q: names of letters, digits, '.', '_' and '-' separated by '/'", p)
}

// CheckReplicationTablePatterns refuses a list that is not schema.table or schema.*, comma separated.
func CheckReplicationTablePatterns(v string) error {
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		s, t, ok := strings.Cut(p, ".")
		if !ok || s == "" || t == "" || strings.ContainsAny(s, "*`") || (t != "*" && strings.ContainsAny(t, ".*`")) {
			return fmt.Errorf("%q: schema.table or schema.*", p)
		}
	}
	return nil
}

// SetReplicationStreamS3Provider sets the provider of the publish or the S3 feed: one of the
// cluster's providers, or empty (the off switch).
func (cluster *Cluster) SetReplicationStreamS3Provider(setting, value string) error {
	v := strings.TrimSpace(value)
	if v != "" {
		if _, ok := cluster.s3ProviderNamed(v); !ok {
			return fmt.Errorf("invalid value for %s: %q is not an S3 provider of the cluster", setting, v)
		}
	}
	if setting == "replication-plugin-publish-s3-provider" {
		cluster.Conf.ReplicationPluginPublishS3Provider = v
	} else {
		cluster.Conf.ReplicationPluginFeedS3Provider = v
	}
	return nil
}

func (cluster *Cluster) s3ProviderNamed(name string) (config.S3Provider, bool) {
	for _, p := range cluster.GetS3ProvidersSnapshot() {
		if p.Name == name {
			return p, true
		}
	}
	return config.S3Provider{}, false
}

func (cluster *Cluster) replPublishPath() string {
	return filepath.Join(cluster.replPluginDir(), publishTOMLName)
}

// replStreamIdentity is the Cloud18 identity of a stream's SSO keys: the source's account (its
// registered one, or another it holds a login for: none today, refused), the destination's
// link account.
func (cluster *Cluster) replStreamIdentity(publish bool) (func() (string, string, error), error) {
	if publish {
		want := strings.TrimSpace(cluster.Conf.ReplicationPluginPublishCloud18User)
		reg := cluster.Conf.Cloud18RegisteredUser()
		if err := cluster.Cloud18SSOReady(); err != nil {
			return nil, err
		}
		if want != "" && !strings.EqualFold(want, reg) {
			return nil, fmt.Errorf("replication-plugin-publish-cloud18-user %s is not the account this replication-manager is registered with, and it holds no login for it: the stream is not published into another folder", want)
		}
		return nil, nil // the registered account: cluster_s3_sso.go's own path
	}
	user := strings.TrimSpace(cluster.Conf.ReplicationPluginFeedCloud18User)
	pass := cluster.Conf.GetDecryptedValue("replication-plugin-feed-cloud18-password")
	if user == "" || pass == "" {
		return nil, errors.New("the provider is reached with the Cloud18 SSO: set replication-plugin-feed-cloud18-user and replication-plugin-feed-cloud18-password, the account the stream was published with")
	}
	return func() (string, string, error) { return cluster.Conf.Cloud18AccountToken(user, pass) }, nil
}

// replStreamKeys gives the keys of a stream's storage now, renewed by each call.
type replStreamKeys func() (wire.S3Credentials, error)

// replStream resolves the bucket, prefix and keys of the publish (publish) or the S3 feed.
func (cluster *Cluster) replStream(publish bool) (wire.S3Stream, replStreamKeys, error) {
	providerName, bucket, prefix := cluster.Conf.ReplicationPluginFeedS3Provider, cluster.Conf.ReplicationPluginFeedS3Bucket, cluster.Conf.ReplicationPluginFeedPrefix
	if publish {
		providerName, bucket, prefix = cluster.Conf.ReplicationPluginPublishS3Provider, cluster.Conf.ReplicationPluginPublishS3Bucket, cluster.Conf.ReplicationPluginPublishPrefix
		if prefix == "" {
			prefix = "cdc/" + cluster.Name
		}
	}
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return wire.S3Stream{}, nil, errors.New("replication-plugin-feed-prefix is empty: set the stream's prefix, the source's replication-plugin-publish-prefix (default cdc/<source cluster>)")
	}
	p, ok := cluster.s3ProviderNamed(strings.TrimSpace(providerName))
	if !ok {
		return wire.S3Stream{}, nil, fmt.Errorf("S3 provider %q is not a provider of the cluster", providerName)
	}
	endpoint, region, accessKey, secretKey := cluster.resolveProviderEffectiveValues(&p)
	if bucket == "" {
		bucket = strings.Trim(p.Bucket, "/")
	}
	if bucket == "" && p.Name == ConstCloud18Provider {
		bucket = cluster.Conf.BackupStreamingBucket
	}
	if bucket == "" {
		return wire.S3Stream{}, nil, fmt.Errorf("no bucket: set the link's bucket, provider %s has none of its own", p.Name)
	}
	st := wire.S3Stream{Endpoint: endpoint, Region: region, Bucket: bucket, Prefix: prefix}
	if !p.Cloud18SSO {
		// a provider with its own keys: the bucket is made when missing; the keys do not change
		st.EnsureBucket = true
		return st, func() (wire.S3Credentials, error) {
			return wire.S3Credentials{AccessKey: accessKey, SecretKey: secretKey}, nil
		}, nil
	}
	// the Cloud18 SSO: the storage delivers its bucket, the account's folder is the token's sub
	identity, err := cluster.replStreamIdentity(publish)
	if err != nil {
		return wire.S3Stream{}, nil, err
	}
	creds, src, err := cluster.newCloud18SSOCredentialsFor(endpoint, region, p.RoleArn, identity)
	if err != nil {
		return wire.S3Stream{}, nil, err
	}
	sub := src.User()
	if sub == "" {
		return wire.S3Stream{}, nil, errors.New("Cloud18 SSO: the identity has no sub, no folder to use")
	}
	if prefix != sub && !strings.HasPrefix(prefix, sub+"/") {
		st.Prefix = sub + "/" + prefix
	}
	return st, func() (wire.S3Credentials, error) {
		v, err := creds.Get()
		if err != nil {
			return wire.S3Credentials{}, err
		}
		if u := src.User(); u != sub {
			return wire.S3Credentials{}, fmt.Errorf("Cloud18 SSO: the keys are now of another folder (%s, the stream is in %s's): refused", u, sub)
		}
		return wire.S3Credentials{AccessKey: v.AccessKeyID, SecretKey: v.SecretAccessKey, SessionToken: v.SessionToken}, nil
	}, nil
}

// replStreamTables expands schema.* on the master's table dictionary: one table-mode index
// per table (a table added later is one more index and its own init, the others keep theirs),
// slave_schema its own schema: on the other instance it keeps its name.
func replStreamIndexes(patterns string, tables []string) []wire.Index {
	known := map[string]bool{}
	var out []wire.Index
	add := func(schema, table string) {
		k := strings.ToLower(schema + "." + table)
		if known[k] {
			return
		}
		known[k] = true
		out = append(out, wire.Index{Name: schema + "." + table, Mode: "table", Schema: schema, Tables: []string{schema + "." + table}, Init: "select"})
	}
	for _, p := range strings.Split(patterns, ",") {
		s, t, ok := strings.Cut(strings.TrimSpace(p), ".")
		if !ok || s == "" || t == "" {
			continue
		}
		if t != "*" {
			add(s, t)
			continue
		}
		var names []string
		for _, full := range tables {
			if ts, tt, ok := strings.Cut(full, "."); ok && ts == s { // a schema name is case-sensitive on the server
				names = append(names, tt)
			}
		}
		sort.Strings(names)
		for _, n := range names {
			add(s, n)
		}
	}
	return out
}

// replStreamDenormalized refuses the denormalize mode on an end of an S3 stream: its unpack
// queries the source at the apply, which the other instance can not reach; "" when none.
func (cluster *Cluster) replStreamDenormalized() string {
	for _, idx := range cluster.Conf.ReplicationPluginIndexes {
		if !strings.EqualFold(idx.Mode, "table") {
			return "index " + idx.Name + " is in the denormalize mode: its unpack queries the source at the apply, it does not travel through S3 (table mode only); remove it, or denormalize on a CDC child of the destination"
		}
	}
	return ""
}

// replPublishConfig is the publish TOML from the settings; ok false when there is none or it
// can not run now (the state says why).
func (cluster *Cluster) replPublishConfig() (wire.Config, replStreamKeys, bool) {
	if strings.TrimSpace(cluster.Conf.ReplicationPluginPublishS3Provider) == "" {
		return wire.Config{}, nil, false
	}
	refuse := func(why string) (wire.Config, replStreamKeys, bool) {
		cluster.SetState("ERR00132", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00132"], "publish", cluster.Name, why), ErrFrom: "REPL"})
		return wire.Config{}, nil, false
	}
	if cluster.isPostgresCluster() {
		return refuse("the S3 stream publishes a MariaDB binlog")
	}
	if why := cluster.replStreamDenormalized(); why != "" {
		return refuse(why)
	}
	m := cluster.GetMaster()
	if m == nil {
		return wire.Config{}, nil, false
	}
	var tables []string
	for _, t := range m.GetDictTables() {
		if t != nil {
			tables = append(tables, t.TableSchema+"."+t.TableName)
		}
	}
	idx := replStreamIndexes(cluster.Conf.ReplicationPluginPublishTables, tables)
	if len(idx) == 0 {
		return refuse("replication-plugin-publish-tables gives no table (a schema.* is read from the master's tables: wait for the schema monitor, or name the tables)")
	}
	st, keys, err := cluster.replStream(true)
	if err != nil {
		return refuse(err.Error())
	}
	return wire.Config{
		Plugin:         replStreamPlugin,
		Enabled:        true,
		Role:           wire.RoleCapture,
		Transport:      wire.TransportS3,
		S3:             st,
		SourceCluster:  "", // the master as the tick reads it: rewritten when it changes
		Source:         wire.Endpoint{Host: m.Host, Port: atoiPort(m.Port), User: cluster.GetDbUser()},
		BatchTimeoutMs: cluster.replPluginCheckpointMs(),
		Threads:        cluster.Conf.ReplicationPluginThreads,
		Indexes:        idx,
	}, keys, true
}

// replFeedS3Config is the S3 feed's TOML: the apply end on this cluster's master.
func (cluster *Cluster) replFeedS3Config() (wire.Config, replStreamKeys, bool) {
	refuse := func(why string) (wire.Config, replStreamKeys, bool) {
		cluster.SetState("ERR00132", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00132"], "feed", cluster.Name, why), ErrFrom: "REPL"})
		return wire.Config{}, nil, false
	}
	if strings.TrimSpace(cluster.Conf.ReplicationPluginFeedSourceCluster) != "" {
		return refuse("replication-plugin-feed-source-cluster and replication-plugin-feed-s3-provider are both set: one feed source")
	}
	if why := cluster.replStreamDenormalized(); why != "" {
		return refuse(why)
	}
	tm := cluster.GetMaster()
	if tm == nil {
		return wire.Config{}, nil, false
	}
	st, keys, err := cluster.replStream(false)
	if err != nil {
		return refuse(err.Error())
	}
	return wire.Config{
		Plugin:          replStreamPlugin,
		Enabled:         true,
		Role:            wire.RoleApply,
		Transport:       wire.TransportS3,
		S3:              st,
		Target:          wire.Endpoint{Host: tm.Host, Port: atoiPort(tm.Port), User: cluster.GetDbUser()},
		BatchTimeoutMs:  cluster.replPluginCheckpointMs(),
		MergeIntervalMs: cluster.Conf.ReplicationPluginMergeInterval * 1000,
		Threads:         cluster.Conf.ReplicationPluginThreads,
	}, keys, true
}

// syncReplicationPublish keeps publish.toml on the settings, every tick, as syncReplicationFeed
// the feed's: rewritten when a setting, the master or a table changed, disabled when stopped
// (replication-plugin-publish-enabled off) or without a provider (its State and the bucket stay:
// started again it resumes). The only writer of the TOML's enabled.
func (cluster *Cluster) syncReplicationPublish() {
	path := cluster.replPublishPath()
	off := strings.TrimSpace(cluster.Conf.ReplicationPluginPublishS3Provider) == "" || !cluster.Conf.ReplicationPluginPublishEnabled
	want, keys, ok := wire.Config{}, replStreamKeys(nil), false
	if !off {
		want, keys, ok = cluster.replPublishConfig()
	}
	cluster.syncReplStreamTOML(path, want, keys, ok, off, "publish", "# replication-manager: the S3 stream published by the replication-plugin-publish-* settings (#2473), rewritten from them\n")
}

// syncReplStreamTOML writes the TOML of one end of a stream (the publish, or the S3 feed) and
// keeps its keys for the supervisor; a first start gets a State whose restore is done (the
// stream's init is the plugin's own, by select).
func (cluster *Cluster) syncReplStreamTOML(path string, want wire.Config, keys replStreamKeys, ok, off bool, what, header string) {
	var cur wire.Config
	_, statErr := os.Stat(path)
	exists := statErr == nil
	if exists {
		if _, err := toml.DecodeFile(path, &cur); err != nil {
			return // the supervisor says it (WARN0242)
		}
	}
	if keys != nil {
		cluster.replStreamKeys.Store(path, keys)
	}
	if !ok || off {
		if exists && cur.Enabled && off {
			cur.Enabled = false
			if err := writeReplPluginTOML(path, cur, header); err == nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "S3 CDC %s of %s stopped: the plugin stops, its position and the bucket are kept", what, cluster.Name)
			}
		}
		return
	}
	if !exists {
		sp := wire.StatePath(path)
		if _, err := os.Stat(sp); os.IsNotExist(err) {
			if err := os.MkdirAll(filepath.Dir(sp), 0755); err == nil {
				wire.WriteState(sp, wire.State{RestoreDone: true})
			}
		}
	}
	if exists && sameReplPluginConfig(cur, want) {
		return
	}
	if err := writeReplPluginTOML(path, want, header); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "S3 CDC %s of %s: %s not written: %s", what, cluster.Name, path, err)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "S3 CDC %s of %s: bucket %s, prefix %s, written to %s", what, cluster.Name, want.S3.Bucket, want.S3.Prefix, path)
}

// replStreamEnv is the environment's keys of a stream plugin; an error stops it with the reason.
func (cluster *Cluster) replStreamEnv(path string, c wire.Config) ([]string, replStreamKeys, error) {
	if c.Transport != wire.TransportS3 {
		return nil, nil, nil
	}
	v, ok := cluster.replStreamKeys.Load(path)
	if !ok {
		return nil, nil, errors.New("the S3 stream's keys are not resolved yet")
	}
	keys := v.(replStreamKeys)
	k, err := keys()
	if err != nil {
		return nil, nil, err
	}
	return []string{wire.EnvS3AccessKey + "=" + k.AccessKey, wire.EnvS3SecretKey + "=" + k.SecretKey, wire.EnvS3SessionToken + "=" + k.SessionToken}, keys, nil
}

// renewReplStreamKeys writes the stream's keys to the plugin's stdin every replStreamKeysRenew
// until done: the SSO keys live an hour, the plugin is never restarted for them.
func renewReplStreamKeys(stdin io.Writer, lock func() func(), keys replStreamKeys, done <-chan struct{}, logErr func(error)) {
	t := time.NewTicker(replStreamKeysRenew)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			k, err := keys()
			if err != nil {
				logErr(err)
				continue
			}
			b, _ := json.Marshal(k)
			unlock := lock()
			err = wire.WriteInput(stdin, wire.Input{Type: wire.InputS3Credentials}, b)
			unlock()
			if err != nil {
				logErr(err)
			}
		}
	}
}
