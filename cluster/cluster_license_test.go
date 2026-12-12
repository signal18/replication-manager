package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/cluster/logplugin"
	"github.com/signal18/replication-manager/utils/licence"
)

// TestLicencePluginVerdict: the licence plugin's findings become the cluster's licence plugin
// verdict, the worst finding wins, no finding is a valid licence, and a new plugin clears it (#2525).
func TestLicencePluginVerdict(t *testing.T) {
	cl := &Cluster{}
	if _, ok := cl.LicencePluginVerdict(); ok {
		t.Fatal("a verdict before any run")
	}
	cl.setLicencePluginVerdict([]logplugin.Finding{{ErrKey: "WARN0316", Description: "grace"}, {ErrKey: "ERR00122", Description: "over"}})
	if v, ok := cl.LicencePluginVerdict(); !ok || v.Status != licence.Expired || v.Key != "ERR00122" || v.Desc != "over" {
		t.Fatalf("verdict %+v %v, want ERR00122", v, ok)
	}
	cl.setLicencePluginVerdict(nil)
	if v, ok := cl.LicencePluginVerdict(); !ok || v.Status != licence.Valid {
		t.Fatalf("no finding: %+v %v, want valid", v, ok)
	}
	cl.ClearLicencePluginVerdict()
	if _, ok := cl.LicencePluginVerdict(); ok {
		t.Fatal("verdict kept after a new plugin")
	}
}
