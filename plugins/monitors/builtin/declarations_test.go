// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package builtin

import (
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

// goldenMonitorDeclaration is what a product monitor declares.
type goldenMonitorDeclaration struct {
	Product          string           `json:"product"`
	ConfiguratorType string           `json:"configuratorType"`
	Graphs           []monitors.Graph `json:"graphs"`
	ConfiguratorTags []string         `json:"configuratorTags"`
	IsApplication    bool             `json:"isApplication"`
}

// TestDeclarationsGolden: the registered products and what each declares (the golden recorded on
// develop before the move, #2702).
func TestDeclarationsGolden(t *testing.T) {
	out := map[string]interface{}{"names": monitors.Names()}
	decl := map[string]goldenMonitorDeclaration{}
	for _, n := range monitors.Names() {
		m, _ := monitors.ByName(n)
		d := goldenMonitorDeclaration{Product: m.Product(), ConfiguratorType: m.ConfiguratorType(), Graphs: m.Graphs()}
		if tg, ok := m.(monitors.Tags); ok {
			d.ConfiguratorTags = tg.ConfiguratorTags()
		}
		if a, ok := m.(monitors.Application); ok {
			d.IsApplication = a.IsApplication()
		}
		decl[n] = d
	}
	out["monitors"] = decl
	mt.Compare(t, filepath.Join("..", "testdata", "declarations.golden.json"), out)
}
