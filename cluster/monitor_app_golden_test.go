// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/config"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
	"github.com/signal18/replication-manager/utils/state"
)

// The states the cluster opens from each product status, recorded on develop before the product
// monitors moved to plugins/monitors/<product> (#2702): each status golden is its product's
// (plugins/monitors/<product>/testdata, TestStatusGolden there), the declarations golden the
// builtin package's. -update-monitor-golden rewrites it (only when recording).

// monitorGoldenProducts: the products whose status goldens are recorded, in file order.
var monitorGoldenProducts = []string{"clickhouse", "elasticsearch", "kafka", "manticore", "memcached", "php", "rabbitmq", "redis", "rustfs"}

// monitorStatusGoldenPath: the status golden of a product, in its package's testdata.
func monitorStatusGoldenPath(product string) string {
	return filepath.Join("..", "plugins", "monitors", product, "testdata", "status.golden.json")
}

// goldenAppStates is what the cluster makes of one product status: its one-word status, its
// summary, and the states its findings open (debounce of one check), with their domain.
type goldenAppStates struct {
	Status      string                    `json:"status"`
	StatusLevel string                    `json:"statusLevel"`
	ValueStatus string                    `json:"valueStatus"`
	HA          bool                      `json:"ha"`
	States      map[string]goldenAppState `json:"states"`
}

type goldenAppState struct {
	ErrType string `json:"errType"`
	ErrFrom string `json:"errFrom"`
	ErrDesc string `json:"errDesc"`
	Domain  string `json:"domain"`
}

// TestAppProductMonitorStatesGolden: the states the cluster opens from each recorded status (read
// back from the status goldens, so this test does not depend on the products' code).
func TestAppProductMonitorStatesGolden(t *testing.T) {
	out := map[string]map[string]goldenAppStates{}
	for _, p := range monitorGoldenProducts {
		b, err := os.ReadFile(monitorStatusGoldenPath(p))
		if err != nil {
			t.Fatal(err)
		}
		var scenarios map[string]mt.GoldenStatus
		if err := json.Unmarshal(b, &scenarios); err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(scenarios))
		for n := range scenarios {
			names = append(names, n)
		}
		sort.Strings(names)
		out[p] = map[string]goldenAppStates{}
		for _, n := range names {
			st := scenarios[n].ToStatus()
			st.CheckedAt = mt.PrevAt
			appStatusWord(st)
			cl := &Cluster{Conf: &config.Config{MonitorAppProduct: true, AppErrorDebounceThreshold: 1}}
			app := &App{Id: "ap1", Name: "app1", Host: "app1.host", Port: "1", ClusterGroup: cl, Mutex: &sync.Mutex{},
				AppErrConsecutiveMap: map[string]int{}, ErrState: map[string]state.State{},
				AppConfig: &config.AppConfig{AppMonitorMode: p, Deployment: &config.Deployment{}}}
			app.MonitorStatus = st
			g := goldenAppStates{Status: st.Status, StatusLevel: st.StatusLevel, ValueStatus: st.Values["status"], States: map[string]goldenAppState{}}
			g.HA = app.recordProductFindings(st)
			for k, s := range app.ErrState {
				g.States[k] = goldenAppState{ErrType: s.ErrType, ErrFrom: s.ErrFrom, ErrDesc: s.ErrDesc, Domain: appProductStateDomain(k)}
			}
			if w, l := app.StatusSummary(); w != g.Status || l != g.StatusLevel {
				t.Fatalf("%s/%s: summary %q %q, status %q %q", p, n, w, l, g.Status, g.StatusLevel)
			}
			out[p][n] = g
		}
	}
	mt.Compare(t, filepath.Join("testdata", "monitor_app_states.golden.json"), out)
}
