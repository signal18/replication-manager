// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// monitor_elasticsearch: the product monitor plugin of Elasticsearch (app-monitor-mode =
// elasticsearch), over its HTTP API on the app's port (9200): GET / (version), _cluster/health (the
// health colour, nodes, shards) and _cat/indices (documents and store size per index), each under
// the check's deadline, authenticated as elastic with the app's ELASTIC_PASSWORD (never logged).
// The health colour is a state of the app (APPERR021, HA view): yellow a WARNING (a replica shard
// not allocated), red an ERROR (a primary shard not allocated: some documents unreadable).

func init() { registerAppProductMonitor(elasticsearchProductMonitor{}) }

type elasticsearchProductMonitor struct{}

func (elasticsearchProductMonitor) Product() string          { return "elasticsearch" }
func (elasticsearchProductMonitor) ConfiguratorType() string { return configurator.TypeElasticsearch }

// Graphs: what the Graphs page draws of a elasticsearch app (monitor_graphs.go).
func (elasticsearchProductMonitor) Graphs() []MonitorGraph {
	return []MonitorGraph{
		{Key: "documents", Label: "Documents", Chart: "Documents", Unit: "documents"},
		{Key: "store_bytes", Label: "Store", Chart: "Store size", Unit: GraphUnitBytes},
		{Key: "active_shards", Label: "Active", Chart: "Shards", Unit: "shards"},
		{Key: "unassigned_shards", Label: "Unassigned", Chart: "Shards", Unit: "shards"},
		{Key: "indices", Label: "Indices", Chart: "Indices", Unit: "indices"},
		{Key: "nodes", Label: "Nodes", Chart: "Nodes", Unit: "nodes"},
		{Key: "data_nodes", Label: "Data nodes", Chart: "Nodes", Unit: "nodes"},
	}
}

// The bounds of one check (F4): the indices whose values are kept, the bytes read of one answer.
const (
	maxElasticsearchIndices = 16
	maxElasticsearchBody    = 4 << 20
)

func (elasticsearchProductMonitor) Check(ctx context.Context, t AppProductTarget) (*AppProductStatus, error) {
	base := "http://" + net.JoinHostPort(t.Host, t.Port)
	get := func(path string, v interface{}) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return err
		}
		if t.Password != "" {
			req.SetBasicAuth("elastic", t.Password)
		}
		resp, err := appProductHTTP.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxElasticsearchBody))
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("authentication refused (check the app's ELASTIC_PASSWORD)")
		}
		if resp.StatusCode/100 != 2 {
			return fmt.Errorf("GET %s: %d", strings.SplitN(path, "?", 2)[0], resp.StatusCode)
		}
		return json.Unmarshal(b, v)
	}
	var root esRoot
	if err := get("/", &root); err != nil {
		return nil, err
	}
	var health esHealth
	if err := get("/_cluster/health", &health); err != nil {
		return nil, err
	}
	var indices []esCatIndex
	if err := get("/_cat/indices?format=json&bytes=b&h=index,health,docs.count,store.size", &indices); err != nil {
		return nil, err
	}
	return elasticsearchStatusFrom(root, health, indices), nil
}

type esRoot struct {
	ClusterName string `json:"cluster_name"`
	Version     struct {
		Number string `json:"number"`
	} `json:"version"`
}

type esHealth struct {
	Status              string  `json:"status"`
	NumberOfNodes       int64   `json:"number_of_nodes"`
	NumberOfDataNodes   int64   `json:"number_of_data_nodes"`
	ActiveShards        int64   `json:"active_shards"`
	UnassignedShards    int64   `json:"unassigned_shards"`
	RelocatingShards    int64   `json:"relocating_shards"`
	InitializingShards  int64   `json:"initializing_shards"`
	ActiveShardsPercent float64 `json:"active_shards_percent_as_number"`
}

type esCatIndex struct {
	Index  string `json:"index"`
	Health string `json:"health"`
	Docs   string `json:"docs.count"`
	Store  string `json:"store.size"`
}

// elasticsearchStatusFrom builds the status: the version, the health and its shards, the totals of
// the indices (hidden ones, starting with '.', left out), and per index (the largest
// maxElasticsearchIndices by documents) its documents, store bytes and health. Pure, for tests.
func elasticsearchStatusFrom(root esRoot, h esHealth, indices []esCatIndex) *AppProductStatus {
	st := &AppProductStatus{Flavor: "elasticsearch", Version: root.Version.Number, Role: MonitorRoleStandalone, Values: map[string]string{}, Counters: map[string]int64{}}
	put := func(k, v string) {
		if v != "" {
			st.Values[k] = v
		}
	}
	put("version", st.Version)
	put("flavor", st.Flavor)
	put("cluster_name", root.ClusterName)
	put("health", h.Status)
	put("nodes", strconv.FormatInt(h.NumberOfNodes, 10))
	put("data_nodes", strconv.FormatInt(h.NumberOfDataNodes, 10))
	put("active_shards", strconv.FormatInt(h.ActiveShards, 10))
	put("unassigned_shards", strconv.FormatInt(h.UnassignedShards, 10))
	if h.NumberOfNodes > 1 {
		st.Role = MonitorRolePrimary
	}
	var visible []esCatIndex
	var docs, store int64
	for _, i := range indices {
		if strings.HasPrefix(i.Index, ".") {
			continue
		}
		visible = append(visible, i)
		d, _ := strconv.ParseInt(i.Docs, 10, 64)
		s, _ := strconv.ParseInt(i.Store, 10, 64)
		docs += d
		store += s
	}
	sort.Slice(visible, func(a, b int) bool {
		da, _ := strconv.ParseInt(visible[a].Docs, 10, 64)
		db, _ := strconv.ParseInt(visible[b].Docs, 10, 64)
		if da != db {
			return da > db
		}
		return visible[a].Index < visible[b].Index
	})
	put("indices", strconv.Itoa(len(visible)))
	put("documents", strconv.FormatInt(docs, 10))
	put("store_bytes", strconv.FormatInt(store, 10))
	for n, i := range visible {
		if n >= maxElasticsearchIndices {
			break
		}
		put("index_"+i.Index+"_documents", i.Docs)
		put("index_"+i.Index+"_store_bytes", i.Store)
		put("index_"+i.Index+"_health", i.Health)
	}
	st.Counters["documents"] = docs
	switch h.Status {
	case "red":
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductHealth, Severity: "ERROR",
			Text: fmt.Sprintf("cluster red: %d shard(s) unassigned, a primary among them (some documents cannot be read or written)", h.UnassignedShards)})
	case "yellow":
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductHealth, Severity: "WARN",
			Text: fmt.Sprintf("cluster yellow: %d replica shard(s) unassigned (no copy if this node is lost)", h.UnassignedShards)})
	}
	// its one-word status: the cluster health (GREEN, YELLOW, RED), its level from the findings
	st.Status = strings.ToUpper(h.Status)
	return st
}
