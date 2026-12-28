// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package elasticsearch

import (
	"fmt"
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

func statusFrom(root esRoot, h esHealth, indices []esCatIndex) *monitors.Status {
	return mt.WithChecks(Monitor{}, elasticsearchStatusFrom(root, h, indices), nil)
}

// TestStatusGolden: what the check returns, per scenario (the golden recorded on develop before the move, #2702).
func TestStatusGolden(t *testing.T) {
	out := map[string]*monitors.Status{}
	// green with more indices than kept, yellow, red, and a whole check
	var idx []esCatIndex
	for i := 0; i < 20; i++ {
		idx = append(idx, esCatIndex{Index: fmt.Sprintf("i%02d", i), Health: "green", Docs: fmt.Sprint(i * 10), Store: "100"})
	}
	idx = append(idx, esCatIndex{Index: ".security-7", Docs: "999999", Store: "5"})
	root := esRoot{ClusterName: "c"}
	root.Version.Number = "8.17.4"
	out["green"] = statusFrom(root, esHealth{Status: "green", NumberOfNodes: 1, NumberOfDataNodes: 1, ActiveShards: 20, ActiveShardsPercent: 100}, idx)
	out["yellow"] = statusFrom(root, esHealth{Status: "yellow", UnassignedShards: 2}, nil)
	out["red"] = statusFrom(root, esHealth{Status: "red"}, nil)
	esHost, esPort := mt.HTTP(t, map[string]string{
		"/":                `{"cluster_name":"c","version":{"number":"8.17.4"}}`,
		"/_cluster/health": `{"status":"yellow","number_of_nodes":1,"number_of_data_nodes":1,"active_shards":3,"unassigned_shards":1,"active_shards_percent_as_number":75.0}`,
		"/_cat/indices":    `[{"index":"orders","health":"yellow","docs.count":"12","store.size":"2048"},{"index":".kibana","health":"green","docs.count":"3","store.size":"10"}]`,
	})
	out["check"] = mt.Check(t, Monitor{}, monitors.Target{Host: esHost, Port: esPort})
	out["graphs_full"] = statusFrom(esRoot{}, esHealth{Status: "green", NumberOfNodes: 1, NumberOfDataNodes: 1, ActiveShards: 1},
		[]esCatIndex{{Index: "i", Health: "green", Docs: "10", Store: "100"}})
	mt.CompareStatuses(t, out)
}
