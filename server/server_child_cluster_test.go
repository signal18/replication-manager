// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// #1988: the parent's logical backup is the first check. A parent without one is
// refused before any other check, with what is missing, and nothing is planned.
func TestPlanStagingClusterNeedsParentBackupFirst(t *testing.T) {
	sm := new(state.StateMachine)
	sm.Init()
	parent := &cluster.Cluster{
		StateMachine: sm,
		Name:         "prod",
		Conf: &config.Config{
			WorkingDir:       t.TempDir(),
			ProvOrchestrator: config.ConstOrchestratorOnPremise, // would be refused too, later
			TopologyStaging:  true,                              // would be refused too, later
		},
		WorkingDir: t.TempDir(),
	}
	repman := &ReplicationManager{Clusters: map[string]*cluster.Cluster{"prod": parent}, ClusterList: []string{"prod"}, Conf: &config.Config{}}

	plan, err := repman.PlanChildCluster(parent, ChildRequest{}, childModeStaging)
	if err == nil {
		t.Fatalf("a parent without backup server was planned: %+v", plan)
	}
	// a staging parent is refused before the missing backup now: the backup refusal comes last,
	// once the rest of the form is planned (the New Child Cluster shows its options while refused)
	if !strings.Contains(err.Error(), "itself a staging cluster") {
		t.Fatalf("refusal %q", err)
	}
	if plan.Backup != "" {
		t.Fatalf("no backup planned, got %+v", plan)
	}
}

func TestChildProxyTypeWithoutProxy(t *testing.T) {
	if got := childProxyType(&cluster.Cluster{Name: "prod", Conf: &config.Config{}}); got != "" {
		t.Fatalf("a parent without proxy gives a staging cluster without proxy, got %q", got)
	}
}

// A child on the parent's image takes its dump and restore clients, as settings, only those that
// differ; on another image it keeps the default.
func TestChildDumpClients(t *testing.T) {
	parent := &config.Config{ProvDbImg: "mysql:8.4.11",
		BackupMysqldumpPath:   "/usr/share/replication-manager/mysql/8.4/mysqldump",
		BackupMysqlclientPath: "/usr/share/replication-manager/mysql/8.4/mysql",
		BackupMysqlbinlogPath: "/usr/share/replication-manager/mysql/8.4/mysqlbinlog"}
	got := childDumpClients(&config.Config{}, parent, "mysql:8.4.11")
	want := [][2]string{
		{"backup-mysqldump-path", parent.BackupMysqldumpPath},
		{"backup-mysqlclient-path", parent.BackupMysqlclientPath},
		{"backup-mysqlbinlog-path", parent.BackupMysqlbinlogPath},
	}
	if len(got) != len(want) {
		t.Fatalf("same image, default child: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("same image, default child: got %v, want %v", got, want)
		}
	}
	same := &config.Config{BackupMysqldumpPath: parent.BackupMysqldumpPath, BackupMysqlclientPath: parent.BackupMysqlclientPath, BackupMysqlbinlogPath: "/x/mysqlbinlog"}
	if got := childDumpClients(same, parent, "mysql:8.4.11"); len(got) != 1 || got[0] != [2]string{"backup-mysqlbinlog-path", parent.BackupMysqlbinlogPath} {
		t.Fatalf("only the differing path: got %v", got)
	}
	if got := childDumpClients(&config.Config{}, parent, "mysql:9.3.0"); got != nil {
		t.Fatalf("another image keeps the default: got %v", got)
	}
}

// TestChildXtrabackupImage: the parent's XtraBackup image on the parent's database image, empty
// on another image or when the parent has none.
func TestChildXtrabackupImage(t *testing.T) {
	parent := &config.Config{ProvDbImg: "mysql:8.4", ProvDbDockerXtrabackupImg: "auto"}
	if got := childXtrabackupImage(parent, "mysql:8.4"); got != "auto" {
		t.Fatalf("same image: got %q, want auto", got)
	}
	if got := childXtrabackupImage(parent, "mysql:9.1"); got != "" {
		t.Fatalf("another image: got %q, want empty", got)
	}
	if got := childXtrabackupImage(&config.Config{ProvDbImg: "mysql:8.4"}, "mysql:8.4"); got != "" {
		t.Fatalf("parent without image: got %q, want empty", got)
	}
}

// s3Provider: a provider of the parent, refused unknown (with the names) or without a bucket, on
// a staging cluster, and required by a destination that needs the s3 tag.
func TestChildS3Provider(t *testing.T) {
	parent := &cluster.Cluster{Name: "prod", Conf: &config.Config{WorkingDir: t.TempDir()}, WorkingDir: t.TempDir()}
	for _, p := range []config.S3Provider{
		{Name: "store", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.example.com", Bucket: "cdc", SecretKey: "x"},
		{Name: "nobucket", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.example.com"},
	} {
		if err := parent.AddS3Provider(p); err != nil {
			t.Fatal(err)
		}
	}
	s3 := wire.PluginManifest{Tags: []string{"s3"}}
	if got, err := childS3Provider(parent, "store", childModeChild, "s3", s3); err != nil || got != "store" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := childS3Provider(parent, "missing", childModeChild, "", wire.PluginManifest{}); err == nil || !strings.Contains(err.Error(), "store, nobucket") {
		t.Fatalf("an unknown name is refused with the names, got %v", err)
	}
	if _, err := childS3Provider(parent, "nobucket", childModeChild, "", wire.PluginManifest{}); err == nil {
		t.Fatal("a provider without a bucket cannot back the S3 engine")
	}
	if _, err := childS3Provider(parent, "store", childModeStaging, "", wire.PluginManifest{}); err == nil {
		t.Fatal("s3Provider is for a child")
	}
	if _, err := childS3Provider(parent, "", childModeChild, "s3", s3); err == nil || !strings.Contains(err.Error(), "store") {
		t.Fatalf("an S3 destination needs s3Provider, got %v", err)
	}
	if got, err := childS3Provider(parent, "", childModeChild, "duckdb", wire.PluginManifest{Tags: []string{"duckdb"}}); err != nil || got != "" {
		t.Fatalf("another destination needs none, got %q, %v", got, err)
	}
}

// An exhausted plan pot refuses the create-child plan and the creation with one message, and the
// creation creates nothing; a pot with room lets the plan through.
func TestChildCapacityCheckPlanAndCreation(t *testing.T) {
	m := cluster.NewResourceManager()
	m.SetQuotaPct(10)
	m.SetInfraCapacity(&cluster.AgentCapacity{Cores: 640, MemMB: 5760 * 1024, DiskGB: 40500, Iops: 10000})
	repman := &ReplicationManager{resourceManager: m, Conf: &config.Config{ProvProxyApu: 1}, Clusters: map[string]*cluster.Cluster{}}
	plan := ChildPlan{Kind: "Child", Name: "prod-child", DBCount: 1, DBUPerNode: 1}
	if err := repman.childCapacityCheck(plan); err != nil {
		t.Fatalf("1000 iops sellable, 1 DBU fits: %v", err)
	}
	dbu := m.Ratios(cluster.ProfileDatabase)
	r := m.ComputeUsedDBU(time.Now(), time.Now(), int64(dbu.MemMBPerUnit)*1024*1024, dbu.CoresPerUnit, 1000, int64(dbu.DiskGBPerUnit)*1024*1024*1024)
	m.SetPlan(cluster.ResourceKey{Cluster: "prod", Server: "db1"}, &r) // the io pot is now exhausted
	planErr := repman.childCapacityCheck(plan)
	if planErr == nil || !strings.Contains(planErr.Error(), "no room in the plan pot for 1 more DBU") || !strings.Contains(planErr.Error(), "io:") {
		t.Fatalf("exhausted pot: the plan must be refused on io, got %v", planErr)
	}
	parent := &cluster.Cluster{Name: "prod", Conf: &config.Config{}}
	cl, err := repman.CreateChildCluster(parent, plan, childModeChild, "admin", false, false, "")
	if err == nil || cl != nil {
		t.Fatalf("exhausted pot: the creation must be refused before anything is created, got %v, %v", cl, err)
	}
	if err.Error() != planErr.Error() {
		t.Fatalf("plan and creation must refuse with the same message: %q vs %q", planErr, err)
	}
	if len(repman.Clusters) != 0 {
		t.Fatalf("a refused creation created %v", repman.Clusters)
	}
}

// A child cluster's reservation is what its DBU reserve by the one DBU definition
// (ResourceManager.DBUReservation): on an infrastructure exactly 2 DBU large (a ratio no code can
// hard-code), a 1-node 2-DBU child fits, and it is refused once one iops is missing.
func TestChildCapacityCheckUsesDBUReservation(t *testing.T) {
	for _, short := range []bool{false, true} {
		m := cluster.NewResourceManager()
		m.SetProfileRatios(cluster.ProfileDatabase, cluster.UnitRatios{CoresPerUnit: 2, MemMBPerUnit: 3072, DiskGBPerUnit: 7, IopsPerUnit: 500})
		d := m.DBUReservation(time.Now(), 2)
		p := d.Physical()
		if short {
			p.IoIops--
		}
		m.SetQuotaPct(100)
		m.SetInfraCapacity(&cluster.AgentCapacity{Cores: p.CpuCores, MemMB: float64(p.MemBytes) / (1024 * 1024),
			DiskGB: float64(p.DiskBytes) / (1024 * 1024 * 1024), Iops: p.IoIops})
		repman := &ReplicationManager{resourceManager: m, Conf: &config.Config{}, Clusters: map[string]*cluster.Cluster{}}
		err := repman.childCapacityCheck(ChildPlan{Kind: "Child", Name: "c", DBCount: 1, DBUPerNode: 2})
		if (err != nil) != short {
			t.Fatalf("short of 1 iops=%v: childCapacityCheck = %v", short, err)
		}
		if short && !strings.Contains(err.Error(), "io:") {
			t.Fatalf("refused on io expected, got %v", err)
		}
	}
}

// The dbu of a child: the request's, else the parent's; an analytic child at least 4 (#2473).
func TestChildDBU(t *testing.T) {
	for _, tc := range []struct {
		parent, req           int
		analytic, columnstore bool
		want                  int
		err                   bool
	}{
		{1, 0, false, false, 1, false},
		{1, 3, false, false, 3, false},
		{1, 0, true, false, AnalyticChildMinDBU, false},
		{1, 2, true, false, AnalyticChildMinDBU, false},
		{1, 8, true, false, 8, false},
		{1, 0, false, true, 2, false},
		{1, -1, false, false, 0, true},
		{1, maxChildDBU + 1, false, false, 0, true},
	} {
		got, _, err := childDBU(tc.parent, tc.req, tc.analytic, tc.columnstore)
		if (err != nil) != tc.err || (!tc.err && got != tc.want) {
			t.Errorf("%+v: %d %v", tc, got, err)
		}
	}
}
