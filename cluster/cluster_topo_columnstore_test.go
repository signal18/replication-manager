package cluster

import (
	"errors"
	"github.com/signal18/replication-manager/cluster/configurator"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/manager"
	"github.com/sirupsen/logrus"
)

// newColumnstoreTestCluster: a cluster whose saves are no-ops, as AddDBTagConfig saves
func newColumnstoreTestCluster() *Cluster {
	c := &Cluster{Conf: &config.Config{}}
	cm := manager.NewConfigManager(config.NewLogrusWrapper(c.Conf, logrus.New()))
	cm.Stop()
	c.ConfigManager = cm
	return c
}

// The columnstore topology is a master-slave of ColumnStore servers with the mcs tag
// (#2021): its target is not active-passive, it is discovered as columnstore and handled
// as a master-slave, never fails over on its own, and the bootstrap adds the mcs tag once.
func TestColumnstoreTopology(t *testing.T) {
	cl := newColumnstoreTestCluster()
	if err := cl.BootstrapTopology(config.TopoColumnstore); err != nil {
		t.Fatalf("bootstrap columnstore: %v", err)
	}
	if cl.HasConfigTopoActivePassive() || cl.Conf.ActivePassive || !cl.HasConfigTopoColumnstore() {
		t.Fatal("columnstore target must be a master-slave, not active-passive")
	}
	if !cl.IsTopologyTargetMasterSlave(cl.Conf.TopologyTarget) {
		t.Fatal("columnstore target must count as a master-slave target")
	}
	if got := cl.GetTopologyFromConf(); got != config.TopoColumnstore {
		t.Fatalf("topology from conf %q, want %q", got, config.TopoColumnstore)
	}
	if !cl.Configurator.HaveTag(configurator.TypeDB, "mcs") || !cl.Configurator.HaveTag(configurator.TypeDB, "localinfile") || cl.Conf.ProvTags != "mcs,localinfile" {
		t.Fatalf("mcs and localinfile tags not added: tags %q", cl.Conf.ProvTags)
	}
	cl.addColumnstoreTag()
	if cl.Conf.ProvTags != "mcs,localinfile" {
		t.Fatalf("mcs tag added twice: %q", cl.Conf.ProvTags)
	}
	if dirs := cl.openSVCGetVolumeDataSection("")["directories"]; !strings.Contains(dirs, columnstoreVolumeDir) || !strings.Contains(dirs, columnstoreEtcVolumeDir) {
		t.Fatalf("ColumnStore's storage moves with the data volume: directories %q", dirs)
	}
	if shm := cl.openSVCGetColumnstoreShmSection(); shm["type"] != "shm" || shm["size"] != columnstoreShmSize || shm["dirperm"] != "777" {
		t.Fatalf("ColumnStore's BRM needs a /dev/shm larger than Docker's 64 MB (#2007): %v", shm)
	}
	if cl.activePassiveTopology() != config.TopoColumnstore {
		t.Fatal("a lone columnstore server must be discovered as columnstore")
	}
	cl.Topology = config.TopoColumnstore
	if cl.IsTopologyActivePassive() || !cl.IsTopologyMasterSlave() {
		t.Fatal("discovered columnstore must behave as a master-slave")
	}
	// a lone ColumnStore server's master is designated, as active-passive's (belair-mcs
	// stayed Suspect); several are discovered from the replication
	cl.Servers = []*ServerMonitor{{URL: "db1:3306", ClusterGroup: cl}}
	if !cl.hasDesignatedMaster() {
		t.Fatal("a lone ColumnStore server is the designated master")
	}
	cl.Servers = append(cl.Servers, &ServerMonitor{URL: "db2:3306", ClusterGroup: cl})
	if cl.hasDesignatedMaster() {
		t.Fatal("ColumnStore servers: the master is discovered from the replication")
	}
	cl.Servers = nil
	if _, floor, _, err := cl.planUnitSpec(PlanUnitDBU); err != nil || floor != ColumnstoreMinDBU {
		t.Fatalf("a ColumnStore server runs a UM and a PM: DBU floor %d (%v), want %d", floor, err, ColumnstoreMinDBU)
	}
	if cl.isAutomaticFailover() {
		t.Fatal("a columnstore cluster never fails over on its own: the orchestrator moves the master's service")
	}
	if cl.HasDiscoverTopologyMismatchTarget() {
		t.Fatal("columnstore discovered under a columnstore target is no mismatch")
	}

	// #2021: the topology chosen before provisioning raises prov-db-dbu to 2, never lowers
	// it, and leaves a provisioned cluster's contract alone
	for _, c := range []struct {
		dbu, want   int
		provisioned bool
	}{{1, 2, false}, {4, 4, false}, {1, 1, true}} {
		cs := newColumnstoreTestCluster()
		cs.Conf.ProvDbDbu, cs.IsProvision = c.dbu, c.provisioned
		if err := cs.BootstrapTopology(config.TopoColumnstore); err != nil {
			t.Fatal(err)
		}
		if cs.Conf.ProvDbDbu != c.want {
			t.Errorf("prov-db-dbu %d (provisioned %v): got %d, want %d", c.dbu, c.provisioned, cs.Conf.ProvDbDbu, c.want)
		}
	}

	// plain active-passive: no mcs tag, discovered as active-passive
	ap := newColumnstoreTestCluster()
	if err := ap.BootstrapTopology(config.TopoActivePassive); err != nil {
		t.Fatalf("bootstrap active-passive: %v", err)
	}
	if ap.Configurator.HaveTag(configurator.TypeDB, "mcs") || ap.HasConfigTopoColumnstore() {
		t.Fatal("active-passive must not get the mcs tag")
	}
	if dirs := ap.openSVCGetVolumeDataSection("")["directories"]; strings.Contains(dirs, columnstoreVolumeDir) {
		t.Fatalf("no ColumnStore directory outside the columnstore topology: %q", dirs)
	}
	if ap.activePassiveTopology() != config.TopoActivePassive {
		t.Fatal("a lone active-passive server must be discovered as active-passive")
	}
}

// A rebalance's own copies are never planned (#2008): t__rebalance being filled, t__old
// swapped out; a table merely ending in "old" is a table.
func TestColumnstoreRebalanceCopyNames(t *testing.T) {
	for name, want := range map[string]bool{
		"facts__rebalance": true, "facts__old": true,
		"facts": false, "facts_old": false, "__old": false, "gold": false,
	} {
		if got := isColumnstoreRebalanceCopy(name); got != want {
			t.Errorf("isColumnstoreRebalanceCopy(%q) = %v, want %v", name, got, want)
		}
	}
	cl := newColumnstoreTestCluster()
	if _, err := cl.PlanColumnstoreRebalance("", ""); err == nil {
		t.Fatal("a rebalance outside the columnstore topology must be refused")
	}
}

// #2015: a ColumnStore child's channel ignores the tables of its plugin's TOML, rendered
// into the UM's bundle; nothing outside the columnstore topology or without a TOML.
func TestColumnstoreReplicateIgnore(t *testing.T) {
	cl := newColumnstoreTestCluster()
	cl.Name = "belair-mcs"
	cl.Conf.WorkingDir = t.TempDir()
	um1 := &ServerMonitor{Id: "db1", ClusterGroup: cl}
	if err := cl.BootstrapTopology(config.TopoColumnstore); err != nil {
		t.Fatal(err)
	}
	if got := um1.columnstoreReplicateIgnore(); got != "" {
		t.Fatalf("no TOML: %q", got)
	}
	cfg := wire.Config{Plugin: "columnstore", Enabled: true, SourceChannel: "belair",
		Rules: []wire.Rule{{Schema: "repl_test", Tables: []string{"pk_enum", "pk_int"}}, {Schema: "shop", Tables: []string{"orders"}}}}
	if err := writeReplPluginConfig(cl.columnstorePluginPath(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := um1.columnstoreReplicateIgnore(); got != "belair.replicate_ignore_table=repl_test.pk_enum,repl_test.pk_int,shop.orders" {
		t.Fatalf("ignore line %q", got)
	}
	if columnstorePluginServerID("belair-mcs") != columnstorePluginServerID("belair-mcs") || columnstorePluginServerID("belair-mcs") < 3000000000 {
		t.Fatal("the plugin's server id must be stable and far from the servers'")
	}
	ap := newColumnstoreTestCluster()
	ap.Conf.WorkingDir = cl.Conf.WorkingDir
	ap.Name = "belair-mcs"
	if got := (&ServerMonitor{ClusterGroup: ap}).columnstoreReplicateIgnore(); got != "" {
		t.Fatalf("not columnstore: %q", got)
	}
}

// The columnstore topology has no dynamic resource nor dynamic configuration: both are
// turned off when it is chosen, and turning either on is refused.
func TestColumnstoreNoDynamic(t *testing.T) {
	cl := newColumnstoreTestCluster()
	cl.Conf.ProvDBDynamicResource, cl.Conf.ProvDBApplyDynamicConfig = true, true
	if err := cl.BootstrapTopology(config.TopoColumnstore); err != nil {
		t.Fatalf("bootstrap columnstore: %v", err)
	}
	if cl.Conf.ProvDBDynamicResource || cl.Conf.ProvDBApplyDynamicConfig {
		t.Fatal("columnstore topology kept the dynamic resource or configuration on")
	}
	if err := cl.SetProvDBDynamicResource(true); !errors.Is(err, ErrColumnstoreNoDynamic) || cl.Conf.ProvDBDynamicResource {
		t.Fatalf("prov-db-dynamic-resource on: %v", err)
	}
	if err := cl.SwitchDBApplyDynamicConfig(); !errors.Is(err, ErrColumnstoreNoDynamic) || cl.Conf.ProvDBApplyDynamicConfig {
		t.Fatalf("prov-db-apply-dynamic-config on: %v", err)
	}
	if err := cl.SetProvDBDynamicResource(false); err != nil {
		t.Fatalf("off must stay allowed: %v", err)
	}
}
