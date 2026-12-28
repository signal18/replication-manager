package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/releases"
	"github.com/signal18/replication-manager/utils/version"
)

func TestDeployImageRule(t *testing.T) {
	cl := &Cluster{Name: "t", Conf: &config.Config{ProvDbImg: "mariadb:latest", ProvOrchestrator: config.ConstOrchestratorOpenSVC}}
	if cl.deployImage() != "mariadb:latest" {
		t.Fatalf("unresolved pointer renders as declared: %s", cl.deployImage())
	}
	cl.Conf.ProvDbImgResolved = "mariadb:latest=mariadb:13.0.2"
	if cl.deployImage() != "mariadb:13.0.2" {
		t.Fatalf("resolved pointer renders the release: %s", cl.deployImage())
	}
	cl.Conf.ProvDbImgResolved = "mariadb:11.8=mariadb:11.8.9" // a record of another declaration is ignored
	if cl.deployImage() != "mariadb:latest" {
		t.Fatalf("stale record must be ignored: %s", cl.deployImage())
	}
	if err := cl.SetProvDBImage("mariadb:11.4.5"); err != nil || cl.Conf.ProvDbImgResolved != "" {
		t.Fatalf("a new declaration drops the record: err=%v record=%q", err, cl.Conf.ProvDbImgResolved)
	}
}

func TestResolveDatabaseImage(t *testing.T) {
	calls := 0
	loadImageCatalog = func(c *Cluster) (*releases.Catalog, error) {
		calls++
		return &releases.Catalog{Table: releases.Table{LTS: map[string][]string{"mariadb": {"11.8"}}},
			Tags: map[string][]releases.Tag{"mariadb": {{Name: "13.0.2"}, {Name: "11.8.9"}, {Name: "11.8.8"}}}, Source: "test"}, nil
	}
	defer func() { loadImageCatalog = defaultLoadImageCatalog }()
	cl := &Cluster{Name: "t", Conf: &config.Config{ProvDbImg: "mariadb:latest", ProvOrchestrator: config.ConstOrchestratorOpenSVC}}
	if err := cl.ResolveDatabaseImage(false); err != nil || cl.Conf.ProvDbImgResolved != "mariadb:latest=mariadb:13.0.2" {
		t.Fatalf("first resolution: err=%v record=%q", err, cl.Conf.ProvDbImgResolved)
	}
	cl.ResolveDatabaseImage(false)
	if calls != 1 {
		t.Fatalf("a valid record is kept without force, calls=%d", calls)
	}
	cl.ResolveDatabaseImage(true)
	if calls != 2 {
		t.Fatalf("force resolves again, calls=%d", calls)
	}
	cl.Conf.ProvDbImg = "mariadb:11.8"
	if err := cl.ResolveDatabaseImage(true); err != nil || cl.deployImage() != "mariadb:11.8.9" {
		t.Fatalf("a line resolves to its newest release: err=%v image=%s", err, cl.deployImage())
	}
	cl.Conf.ProvDbImg = "mariadb:11.8.9"
	if err := cl.ResolveDatabaseImage(true); err != nil || cl.Conf.ProvDbImgResolved != "" {
		t.Fatalf("an explicit declaration needs no record: err=%v record=%q", err, cl.Conf.ProvDbImgResolved)
	}
	cl.Conf.ProvDbImg = "mariadb:12.9"
	if err := cl.ResolveDatabaseImage(true); err != nil || cl.deployImage() != "mariadb:12.9" || cl.Conf.ProvDbImgResolved != "" {
		t.Fatalf("a line absent from the list comes back unchanged, no error, no record: err=%v image=%s record=%q", err, cl.deployImage(), cl.Conf.ProvDbImgResolved)
	}
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOnPremise
	n := calls
	if err := cl.ResolveDatabaseImage(true); err != nil || calls != n {
		t.Fatalf("on-premise never resolves: err=%v", err)
	}
}

func TestPlanRollingUpgradeFromEmbeddedList(t *testing.T) {
	loadImageCatalog = func(c *Cluster) (*releases.Catalog, error) {
		return &releases.Catalog{Table: releases.Table{LTS: map[string][]string{"mariadb": {"11.4", "11.8", "12.3"}}},
			Tags: map[string][]releases.Tag{"mariadb": {{Name: "12.3.2"}, {Name: "12.0.2"}, {Name: "11.8.8"}, {Name: "11.5.2"}, {Name: "11.4.9"}, {Name: "11.4.8"}}}, Source: "test"}, nil
	}
	defer func() { loadImageCatalog = defaultLoadImageCatalog }()
	cl := &Cluster{Name: "t", Conf: &config.Config{ProvDbImg: "mariadb:11.4", ProvOrchestrator: config.ConstOrchestratorOpenSVC}}
	for target, want := range map[string][2]string{"patch": {"mariadb:11.4.9", "mariadb:11.4"}, "next-minor": {"mariadb:11.5.2", "mariadb:11.5"}, "next-lts": {"mariadb:11.8.8", "mariadb:11.8"}, "next-major": {"mariadb:12.0.2", "mariadb:12.0"}, "last-lts": {"mariadb:12.3.2", "mariadb:12.3"}} {
		p, err := cl.PlanRollingUpgrade(target, "")
		if err != nil || p.TargetImage != want[0] || p.DeclaredAfter != want[1] {
			t.Fatalf("%s: err=%v target=%v declaredAfter=%v", target, err, p, want)
		}
	}
	p, err := cl.PlanRollingUpgrade("version", "11.8.8")
	if err != nil || p.TargetImage != "mariadb:11.8.8" || p.DeclaredAfter != "mariadb:11.8.8" {
		t.Fatalf("version 11.8.8: err=%v plan=%+v", err, p)
	}
	if p, err := cl.PlanRollingUpgrade("version", "11.0"); err != nil || p.TargetImage != "mariadb:11.0" || p.Mechanic != "upgrade" || !strings.Contains(strings.Join(p.Warnings, " "), "downgrade") {
		t.Fatalf("a downgrade on the same major is announced, upgrade mechanic: err=%v plan=%+v", err, p)
	}
	// Across a major the reprov mechanic is gated by the reseed readiness (no primary
	// here, so refused); the mechanic selection itself is covered in
	// cluster_reseed_readiness_test.go with a primary and a fresh backup.
	if _, err := cl.PlanRollingUpgrade("version", "10.11"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("a downgrade across a major is a reprov, refused without a usable backup: %v", err)
	}
	if p, _ := cl.PlanRollingUpgrade("next-major", ""); p.Mechanic != "upgrade" {
		t.Fatalf("major upgrade restarts in place by default: %+v", p)
	}
	cl.Conf.ProvDbUpgradeMajorReprov = true
	if _, err := cl.PlanRollingUpgrade("next-major", ""); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("major upgrade with the option is a reprov, refused without a usable backup: %v", err)
	}
	cl.Conf.ProvDbUpgradeMajorReprov = false
	cl.Conf.ProvDbImg = "mariadb:12.3"
	cl.Servers = nil
	cl.Conf.ProvDbImgResolved = "mariadb:12.3=mariadb:12.3.2"
	if _, err := cl.PlanRollingUpgrade("version", "11.8"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("a downgrade across a major is refused without a usable backup: %v", err)
	}
	cl.Conf.ProvDbImgResolved = ""
	cl.Conf.ProvDbImg = "mariadb:11.4"
	p, err = cl.PlanRollingUpgrade("version", "11.8.7")
	if err != nil || p.TargetImage != "mariadb:11.8.7" || !strings.Contains(strings.Join(p.Warnings, " "), "not in the") {
		t.Fatalf("a given release absent from the list is taken as is with a warning: err=%v plan=%+v", err, p)
	}
	cl.Conf.ProvDbImg = "mariadb:12.9"
	cl.Servers = nil
	p, err = cl.PlanRollingUpgrade("patch", "")
	if err != nil || p.TargetImage != "mariadb:12.9" {
		t.Fatalf("patch on a line absent from the list keeps the declared tag: err=%v plan=%+v", err, p)
	}
	cl.Conf.ProvDbImg = "mariadb:12.3" // declared one major higher: the default upgrade follows the declaration
	p, err = cl.PlanRollingUpgrade("", "")
	if err != nil || p.TargetImage != "mariadb:12.3.2" || p.DeclaredAfter != "mariadb:12.3" {
		t.Fatalf("default upgrade follows the declared line: err=%v plan=%+v", err, p)
	}
	cl.Conf.ProvDbImg = "mariadb:11.4"
	if _, err := cl.PlanRollingUpgrade("sideways", ""); err == nil {
		t.Fatal("unknown target must fail")
	}
	cl.Conf.ImmuableFlagMap = map[string]interface{}{"prov-db-docker-img": "mariadb:11.4"}
	p, _ = cl.PlanRollingUpgrade("next-lts", "")
	if !strings.Contains(strings.Join(p.Warnings, " "), "pinned") {
		t.Fatalf("pinned image not reported: %v", p.Warnings)
	}
	if _, err := cl.PrepareRollingUpgrade("next-lts", ""); err == nil {
		t.Fatal("prepare must refuse to move a pinned image")
	}
}

// A running cluster without a record is pinned on the release its primary runs, never on
// today's pointer (preprod belair: latest -> 13.0.2 under 11.8.6); only an upgrade resolves
// the pointer again. A running release the list does not know keeps the declared name.
func TestResolveDatabaseImageRunningCluster(t *testing.T) {
	loadImageCatalog = func(c *Cluster) (*releases.Catalog, error) {
		return &releases.Catalog{Table: releases.Table{LTS: map[string][]string{"mariadb": {"11.8"}}},
			Tags: map[string][]releases.Tag{"mariadb": {{Name: "13.0.2"}, {Name: "11.8.9"}, {Name: "11.8.8"}}}, Source: "test"}, nil
	}
	defer func() { loadImageCatalog = defaultLoadImageCatalog }()
	running := func(maj, min, rel int) *Cluster {
		v, _ := version.NewVersion("MariaDB", maj, min, rel)
		cl := &Cluster{Name: "t", Conf: &config.Config{ProvDbImg: "mariadb:latest", ProvOrchestrator: config.ConstOrchestratorOpenSVC}}
		cl.master = &ServerMonitor{Observation: rdbms.Observation{DBVersion: v}}
		return cl
	}

	cl := running(11, 8, 8)
	if err := cl.ResolveDatabaseImage(false); err != nil || cl.Conf.ProvDbImgResolved != "mariadb:latest=mariadb:11.8.8" {
		t.Fatalf("a running cluster is pinned on its running release: err=%v record=%q", err, cl.Conf.ProvDbImgResolved)
	}
	if err := cl.ResolveDatabaseImage(true); err != nil || cl.deployImage() != "mariadb:13.0.2" {
		t.Fatalf("an upgrade (force) resolves the pointer: err=%v image=%s", err, cl.deployImage())
	}

	cl = running(11, 8, 6)
	if err := cl.ResolveDatabaseImage(false); err != nil || cl.Conf.ProvDbImgResolved != "" || cl.deployImage() != "mariadb:latest" {
		t.Fatalf("a running release absent from the list keeps the declared name, never today's pointer: err=%v record=%q image=%s",
			err, cl.Conf.ProvDbImgResolved, cl.deployImage())
	}
}

// The review's cases (#2095): a provision resolves the list; a provisioned cluster with no
// known version resolves nothing; a replica's version stands in for an unknown primary;
// another flavor is not pinned; a valid record is left untouched.
func TestResolveDatabaseImageProvisionedCases(t *testing.T) {
	loadImageCatalog = func(c *Cluster) (*releases.Catalog, error) {
		return &releases.Catalog{Table: releases.Table{LTS: map[string][]string{"mariadb": {"11.8"}}},
			Tags: map[string][]releases.Tag{"mariadb": {{Name: "13.0.2"}, {Name: "11.8.9"}, {Name: "11.8.8"}}}, Source: "test"}, nil
	}
	defer func() { loadImageCatalog = defaultLoadImageCatalog }()
	newCluster := func() *Cluster {
		return &Cluster{Name: "t", Conf: &config.Config{ProvDbImg: "mariadb:latest", ProvOrchestrator: config.ConstOrchestratorOpenSVC}}
	}
	provisioned := func(t *testing.T) *ServerMonitor {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "@cookie_prov"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		return &ServerMonitor{Datadir: dir}
	}

	cl := newCluster()
	cl.Servers = []*ServerMonitor{{Datadir: t.TempDir()}}
	if err := cl.ResolveDatabaseImage(false); err != nil || cl.Conf.ProvDbImgResolved != "mariadb:latest=mariadb:13.0.2" {
		t.Fatalf("a provision (no cookie, no version) resolves the list: err=%v record=%q", err, cl.Conf.ProvDbImgResolved)
	}

	cl = newCluster()
	cl.Servers = []*ServerMonitor{provisioned(t)}
	if err := cl.ResolveDatabaseImage(false); err != nil || cl.Conf.ProvDbImgResolved != "" || cl.deployImage() != "mariadb:latest" {
		t.Fatalf("provisioned, no version known: nothing resolved: err=%v record=%q", err, cl.Conf.ProvDbImgResolved)
	}

	cl = newCluster()
	replica := provisioned(t)
	replica.DBVersion, _ = version.NewVersion("MariaDB", 11, 8, 9)
	cl.Servers = []*ServerMonitor{replica}
	if err := cl.ResolveDatabaseImage(false); err != nil || cl.Conf.ProvDbImgResolved != "mariadb:latest=mariadb:11.8.9" {
		t.Fatalf("a replica's version stands in for an unknown primary: err=%v record=%q", err, cl.Conf.ProvDbImgResolved)
	}

	cl = newCluster()
	other := provisioned(t)
	other.DBVersion, _ = version.NewVersion("MySQL", 8, 0, 36)
	cl.Servers = []*ServerMonitor{other}
	if err := cl.ResolveDatabaseImage(false); err != nil || cl.Conf.ProvDbImgResolved != "" {
		t.Fatalf("another flavor is not pinned, and a provisioned cluster is not resolved: err=%v record=%q", err, cl.Conf.ProvDbImgResolved)
	}

	cl = newCluster()
	cl.Conf.ProvDbImgResolved = "mariadb:latest=mariadb:11.8.8"
	running := provisioned(t)
	running.DBVersion, _ = version.NewVersion("MariaDB", 11, 8, 9)
	cl.Servers = []*ServerMonitor{running}
	if err := cl.ResolveDatabaseImage(false); err != nil || cl.Conf.ProvDbImgResolved != "mariadb:latest=mariadb:11.8.8" {
		t.Fatalf("a valid record is left untouched without force: err=%v record=%q", err, cl.Conf.ProvDbImgResolved)
	}
}
