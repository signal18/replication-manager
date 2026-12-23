// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package elasticsearch

import (
	"fmt"
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
)

// Elasticsearch: the health colour is the app's state, the hidden indices left out, the indices kept bounded
func TestElasticsearchStatusFrom(t *testing.T) {
	var idx []esCatIndex
	for i := 0; i < 20; i++ {
		idx = append(idx, esCatIndex{Index: fmt.Sprintf("i%02d", i), Health: "green", Docs: fmt.Sprint(i * 10), Store: "100"})
	}
	idx = append(idx, esCatIndex{Index: ".security-7", Docs: "999999", Store: "5"})
	root := esRoot{ClusterName: "c"}
	root.Version.Number = "8.17.4"
	st := statusFrom(root, esHealth{Status: "green", NumberOfNodes: 1}, idx)
	if st.Values["documents"] != "1900" || st.Values["indices"] != "20" || st.Values["store_bytes"] != "2000" || st.Version != "8.17.4" {
		t.Fatalf("values %v", st.Values)
	}
	if _, ok := st.Values["index_i19_documents"]; !ok {
		t.Fatal("the largest index is not kept")
	}
	if _, ok := st.Values["index_i00_documents"]; ok {
		t.Fatal("more than the bound kept")
	}
	if len(st.Findings) != 0 {
		t.Fatalf("green has a finding: %v", st.Findings)
	}
	if st := statusFrom(root, esHealth{Status: "yellow", UnassignedShards: 2}, nil); len(st.Findings) != 1 || st.Findings[0].Severity != "WARN" || st.Findings[0].Key != monitors.ErrHealth {
		t.Fatalf("yellow %v", st.Findings)
	}
	if st := statusFrom(root, esHealth{Status: "red"}, nil); len(st.Findings) != 1 || st.Findings[0].Severity != "ERROR" {
		t.Fatalf("red %v", st.Findings)
	}
}
