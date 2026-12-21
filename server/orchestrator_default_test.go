// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/spf13/viper"
)

func newDefaultOrchestratorTestRepman(t *testing.T) *ReplicationManager {
	t.Helper()
	repman := &ReplicationManager{Conf: &config.Config{WorkingDir: t.TempDir()}, ConfigManager: newConfigManagerForTest()}
	repman.SetDefaultFlags(viper.New())
	// the flag is registered per build (server.go): the tests give it the default it has there
	if v, _ := repman.Conf.DefaultFlagMap["prov-orchestrator"].(string); v == "" {
		if repman.Conf.DefaultFlagMap == nil {
			repman.Conf.DefaultFlagMap = map[string]interface{}{}
		}
		if repman.DefaultFlagMap == nil {
			repman.DefaultFlagMap = map[string]interface{}{}
		}
		repman.Conf.DefaultFlagMap["prov-orchestrator"] = config.ConstOrchestratorOpenSVC
		repman.DefaultFlagMap["prov-orchestrator"] = config.ConstOrchestratorOpenSVC
	}
	repman.Conf.ProvOrchestrator, _ = repman.Conf.DefaultFlagMap["prov-orchestrator"].(string)
	repman.Conf.ProvOrchestratorEnable = "opensvc,onpremise,proxmox"
	return repman
}

// #2657: a cluster created without a choice deploys on the default orchestrator, the instance's
// prov-orchestrator (no new key); a single block is the default while the admin set none; a
// chosen orchestrator wins; the default block cannot be removed; a change of default is never
// fanned out to the clusters.
func TestDefaultOrchestrator(t *testing.T) {
	repman := newDefaultOrchestratorTestRepman(t)
	flagDefault := repman.Conf.ProvOrchestrator

	// no block: the instance's value
	if got := repman.newClusterOrchestrator(""); got != flagDefault {
		t.Fatalf("no block: %q, want %q", got, flagDefault)
	}
	// a single block, the admin set no default: that block
	if _, err := repman.putOrchestrator("pve-lab", OrchestratorSpec{Type: config.ConstOrchestratorProxmox}); err != nil {
		t.Fatal(err)
	}
	if got := repman.newClusterOrchestrator(""); got != "pve-lab" {
		t.Fatalf("a single block is the default: got %q", got)
	}
	if got := repman.newClusterOrchestrator("onpremise"); got != "onpremise" {
		t.Fatalf("the creator's choice wins: got %q", got)
	}
	// the single block is not marked: it may be removed (the default goes back to the type)
	if repman.isDefaultOrchestratorBlock("pve-lab") {
		t.Fatal("an implicit default is not a marked one")
	}

	// two blocks: the admin marks one (the global setting), it is the default
	if _, err := repman.putOrchestrator("op-lab", OrchestratorSpec{Type: config.ConstOrchestratorOnPremise}); err != nil {
		t.Fatal(err)
	}
	if err := repman.setRepmanSetting("prov-orchestrator", "op-lab"); err != nil {
		t.Fatal(err)
	}
	if got := repman.newClusterOrchestrator(""); got != "op-lab" || repman.DefaultOrchestrator != "op-lab" {
		t.Fatalf("the marked default: %q (%q)", got, repman.DefaultOrchestrator)
	}
	if repman.defaultOrchestratorType() != config.ConstOrchestratorOnPremise {
		t.Fatalf("the default's type: %q", repman.defaultOrchestratorType())
	}
	if err := repman.setRepmanSetting("prov-orchestrator", "nowhere"); err == nil || repman.Conf.ProvOrchestrator != "op-lab" {
		t.Fatalf("an unknown default accepted: %v", err)
	}
	if err := repman.setRepmanSetting("prov-orchestrator", config.ConstOrchestratorKubernetes); err == nil {
		t.Fatal("a type not enabled on the instance accepted as the default")
	}

	// the marked default cannot be removed; another one can
	if err := repman.deleteOrchestrator("op-lab"); !errors.Is(err, errDefaultOrchestratorRemoved) {
		t.Fatalf("removing the default: %v", err)
	}
	if err := repman.deleteOrchestrator("pve-lab"); err != nil {
		t.Fatalf("removing another block: %v", err)
	}
	// once another default is marked, the old one can go
	if err := repman.setRepmanSetting("prov-orchestrator", config.ConstOrchestratorOnPremise); err != nil {
		t.Fatal(err)
	}
	if err := repman.deleteOrchestrator("op-lab"); err != nil {
		t.Fatalf("removing a block no longer the default: %v", err)
	}
}

// #2657: the global settings API takes prov-orchestrator (a cluster key) as the default of the
// new clusters, and never fans it out: setServerSetting leaves every cluster where it is.
func TestDefaultOrchestratorNotFannedOut(t *testing.T) {
	if !isNewClusterDefaultSetting("prov-orchestrator") || !isNewClusterDefaultSetting("prov-app-template-repo") {
		t.Fatal("prov-orchestrator and the app template repository are new-cluster defaults")
	}
	if isNewClusterDefaultSetting("prov-orchestrator-cluster") {
		t.Fatal("only prov-orchestrator itself")
	}
	repman := newDefaultOrchestratorTestRepman(t)
	if _, err := repman.putOrchestrator("pve-lab", OrchestratorSpec{Type: config.ConstOrchestratorProxmox}); err != nil {
		t.Fatal(err)
	}
	cl := newOnPremiseSSHTestCluster(t)
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOnPremise
	// the caller passes the cluster's ACL: a fan-out would reach it
	cl.APIUsers = map[string]cluster.APIUser{"admin": {User: "admin", Grants: map[string]bool{config.GrantClusterSettings: true, config.GrantGlobalSettings: true}}}
	if !cl.IsURLPassACL("admin", "/api/clusters/settings/actions/set", false) {
		t.Fatal("the test cluster must pass the ACL, else a fan-out would go unseen")
	}
	repman.Clusters = map[string]*cluster.Cluster{cl.Name: cl}
	if err := repman.setServerSetting("admin", "/api/clusters/settings/actions/set", "prov-orchestrator", "pve-lab"); err != nil {
		t.Fatal(err)
	}
	if repman.Conf.ProvOrchestrator != "pve-lab" || cl.Conf.ProvOrchestrator != config.ConstOrchestratorOnPremise || cl.Conf.ProvOrchestratorName != "" {
		t.Fatalf("default %q, the cluster moved to %q %q", repman.Conf.ProvOrchestrator, cl.Conf.ProvOrchestrator, cl.Conf.ProvOrchestratorName)
	}
}

// #2657 review: with a single block, the admin marking the type that is the setting's default
// is a real choice: recorded (the single block is no longer the default, nor protected from
// removal) and saved in default.toml although it equals the setting's default.
func TestDefaultOrchestratorMarkedAtFlagDefault(t *testing.T) {
	repman := newDefaultOrchestratorTestRepman(t)
	repman.Conf.SecretKey = []byte("0123456789abcdef")
	flagDefault := repman.Conf.ProvOrchestrator
	repman.Conf.ProvOrchestratorEnable += "," + flagDefault
	if _, err := repman.putOrchestrator("pve-lab", OrchestratorSpec{Type: config.ConstOrchestratorProxmox}); err != nil {
		t.Fatal(err)
	}
	if repman.newClusterOrchestrator("") != "pve-lab" {
		t.Fatal("unmarked, the single block is the default")
	}
	if err := repman.setRepmanSetting("prov-orchestrator", flagDefault); err != nil {
		t.Fatal(err)
	}
	if got := repman.newClusterOrchestrator(""); got != flagDefault || repman.DefaultOrchestrator != flagDefault {
		t.Fatalf("the marked type at the setting's default is ignored: %q (%q)", got, repman.DefaultOrchestrator)
	}
	if repman.isDefaultOrchestratorBlock("pve-lab") {
		t.Fatal("the single block is no longer the default once another is marked")
	}
	if _, err := repman.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(repman.Conf.WorkingDir, "default.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `prov-orchestrator = "`+flagDefault+`"`) {
		t.Fatalf("the mark is lost at the restart: not in default.toml\n%s", raw)
	}
}

// #2657: the [Default] prov-orchestrator of a configuration file is the default of new clusters,
// never a pin of each cluster's own choice. At load, a cluster's saved prov-orchestrator wins over
// it (it used to be replaced by the immutable [Default] value, so a block chosen through the API
// or the GUI was lost at every restart); a cluster's own section of the configuration file still
// pins it; a cluster with no value of its own takes the default.
func TestClusterOrchestratorSurvivesDefaultAtLoad(t *testing.T) {
	repman := newServerLevelTestManager(t, "admin:first")
	repman.Conf.ConfRewrite = true
	if repman.ImmuableFlagMaps == nil {
		repman.ImmuableFlagMaps = map[string]map[string]interface{}{}
	}
	if repman.DynamicFlagMaps == nil {
		repman.DynamicFlagMaps = map[string]map[string]interface{}{}
	}
	if repman.VersionConfs == nil {
		repman.VersionConfs = map[string]*config.ConfVersion{}
	}
	v := viper.New()
	v.SetConfigType("toml")
	if err := v.ReadConfig(strings.NewReader(`
[Default]
prov-orchestrator = "opensvc"

[pinned]
title = "pinned"
prov-orchestrator = "onpremise"

[saved-gtos]
prov-orchestrator = "gt-os"

[saved-pinned]
prov-orchestrator = "gt-os"

[saved-plain]
title = "plain"
`)); err != nil {
		t.Fatal(err)
	}
	defaultImmutable := map[string]interface{}{"prov-orchestrator": "opensvc"}
	base := *repman.Conf
	base.ProvOrchestrator = "opensvc"
	base.ConfRewrite = true

	got := repman.GetClusterConfig(v, defaultImmutable, map[string]interface{}{}, "gtos", base)
	if got.ProvOrchestrator != "gt-os" {
		t.Fatalf("the cluster's saved orchestrator replaced by the [Default] value: %q", got.ProvOrchestrator)
	}
	if _, pinned := repman.ImmuableFlagMaps["gtos"]["prov-orchestrator"]; pinned {
		t.Fatal("the [Default] prov-orchestrator pins a cluster: it is the default of new clusters only")
	}
	if got := repman.GetClusterConfig(v, defaultImmutable, map[string]interface{}{}, "pinned", base); got.ProvOrchestrator != "onpremise" {
		t.Fatalf("a cluster's own section of the configuration file pins it: got %q", got.ProvOrchestrator)
	}
	if got := repman.GetClusterConfig(v, defaultImmutable, map[string]interface{}{}, "plain", base); got.ProvOrchestrator != "opensvc" {
		t.Fatalf("a cluster with no value of its own takes the default: got %q", got.ProvOrchestrator)
	}
	// the instance default itself stays immutable: marking a default through the API is refused
	if !config.IsInstanceDefaultKey("prov-orchestrator") || config.IsInstanceDefaultKey("prov-orchestrator-cluster") {
		t.Fatal("prov-orchestrator only")
	}
	if m := config.ClusterImmutableFromDefault(map[string]interface{}{"prov-orchestrator": "x", "failover-mode": "manual"}); len(m) != 1 || m["failover-mode"] != "manual" {
		t.Fatalf("only the instance-default keys are left out: %v", m)
	}
}

// #2657: the upgrade at start. The instance's onpremise settings become the entry onpremise; a
// cluster with the instance's values runs on it, one with its own SSH port gets onpremise-<name>
// with its port; nothing a cluster runs with changes; a second start does nothing.
func TestRunOrchestratorMigration(t *testing.T) {
	repman := newDefaultOrchestratorTestRepman(t)
	repman.Conf.SecretKey = []byte("0123456789abcdef")
	repman.Conf.ConfRewrite = true
	repman.Conf.ProvOrchestratorEnable = "onpremise"
	repman.Conf.OnPremiseSSHPort = 22
	same := newOnPremiseSSHTestCluster(t)
	same.Name = "c1"
	same.Conf.ProvOrchestrator = config.ConstOrchestratorOnPremise
	same.Conf.OnPremiseSSHPort = 22
	own := newOnPremiseSSHTestCluster(t)
	own.Name = "c2"
	own.Conf.ProvOrchestrator = config.ConstOrchestratorOnPremise
	own.Conf.OnPremiseSSHPort = 2222
	repman.Clusters = map[string]*cluster.Cluster{"c1": same, "c2": own}

	repman.runOrchestratorMigration()
	blocks := repman.Conf.OrchestratorBlocks()
	if blocks["onpremise"] == nil || blocks["onpremise-c2"] == nil || len(blocks) != 2 {
		t.Fatalf("blocks %v", sortedBlockNames(blocks))
	}
	if same.Conf.ProvOrchestratorName != "onpremise" || same.Conf.OnPremiseSSHPort != 22 {
		t.Fatalf("c1 on %q port %d", same.Conf.ProvOrchestratorName, same.Conf.OnPremiseSSHPort)
	}
	if own.Conf.ProvOrchestratorName != "onpremise-c2" || own.Conf.OnPremiseSSHPort != 2222 {
		t.Fatalf("c2 kept its own port on its own instance: %q port %d", own.Conf.ProvOrchestratorName, own.Conf.OnPremiseSSHPort)
	}
	// an edit of the type entry reaches c1, never c2
	if _, err := repman.putOrchestrator("onpremise", OrchestratorSpec{Keys: map[string]string{"onpremise-ssh-port": "2200"}}); err != nil {
		t.Fatal(err)
	}
	if same.Conf.OnPremiseSSHPort != 2200 || own.Conf.OnPremiseSSHPort != 2222 {
		t.Fatalf("edit: c1 %d (want 2200), c2 %d (want 2222)", same.Conf.OnPremiseSSHPort, own.Conf.OnPremiseSSHPort)
	}
	// idempotent
	before := sortedBlockNames(repman.Conf.OrchestratorBlocks())
	repman.runOrchestratorMigration()
	if after := sortedBlockNames(repman.Conf.OrchestratorBlocks()); strings.Join(after, ",") != strings.Join(before, ",") {
		t.Fatalf("a second start changed the blocks: %v -> %v", before, after)
	}
	// a type's entry is never removed
	if err := repman.deleteOrchestrator("onpremise"); !errors.Is(err, errOrchestratorTypeEntryRemoved) {
		t.Fatalf("removing a type's entry: %v", err)
	}
}

func sortedBlockNames(m map[string]*config.OrchestratorConfig) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// review of #2658: a cluster with values of its own whose extra instance cannot be created (here:
// a secret and no local key to encrypt it, F9) holds its type's entry: no entry is created, the
// cluster with the instance's values stays flat, nothing a cluster runs with changes; the next
// start, the key present, completes the migration.
func TestRunOrchestratorMigrationHoldsType(t *testing.T) {
	repman := newDefaultOrchestratorTestRepman(t)
	repman.Conf.ConfRewrite = true
	repman.Conf.ProvOrchestratorEnable = "proxmox"
	repman.Conf.ProvOrchestrator = config.ConstOrchestratorProxmox
	same := newOnPremiseSSHTestCluster(t)
	same.Name = "p1"
	same.Conf.ProvOrchestrator = config.ConstOrchestratorProxmox
	own := newOnPremiseSSHTestCluster(t)
	own.Name = "p2"
	own.Conf.ProvOrchestrator = config.ConstOrchestratorProxmox
	own.Conf.ProxmoxAPIURL = "https://other-pve.example:8006"
	own.Conf.Secrets = config.NewSecrets(nil)
	own.Conf.Secrets.Set("proxmox-api-token", config.Secret{Value: "root@pam!x=its-own-token"})
	repman.Clusters = map[string]*cluster.Cluster{"p1": same, "p2": own}

	repman.runOrchestratorMigration() // no local key: the extra instance of p2 is refused
	if b := repman.Conf.OrchestratorBlocks(); len(b) != 0 {
		t.Fatalf("a held type created blocks: %v", sortedBlockNames(b))
	}
	if same.Conf.ProvOrchestratorName != "" || own.Conf.ProvOrchestratorName != "" || own.Conf.ProxmoxAPIURL != "https://other-pve.example:8006" {
		t.Fatalf("a cluster changed under a held type: %q %q %q", same.Conf.ProvOrchestratorName, own.Conf.ProvOrchestratorName, own.Conf.ProxmoxAPIURL)
	}

	repman.Conf.SecretKey = []byte("0123456789abcdef") // the next start
	repman.runOrchestratorMigration()
	if same.Conf.ProvOrchestratorName != "proxmox" || own.Conf.ProvOrchestratorName != "proxmox-p2" || own.Conf.ProxmoxAPIURL != "https://other-pve.example:8006" {
		t.Fatalf("the next start: p1 on %q, p2 on %q with %q", same.Conf.ProvOrchestratorName, own.Conf.ProvOrchestratorName, own.Conf.ProxmoxAPIURL)
	}
}

// #2681: the instance's OpenSVC-only values ([Default] prov-orchestrator-cluster and
// prov-net-cni-cluster, immutable) reach its OpenSVC clusters only. An OpenStack cluster (saved
// on an OpenStack block) neither inherits them nor is locked by them: an empty value it saved is
// empty; its block's network applies. An OpenSVC cluster keeps them, locked (T16).
func TestInstanceOrchestratorKeysScopedAtLoad(t *testing.T) {
	repman := newServerLevelTestManager(t, "admin:first")
	repman.Conf.ConfRewrite = true
	if repman.ImmuableFlagMaps == nil {
		repman.ImmuableFlagMaps = map[string]map[string]interface{}{}
	}
	if repman.DynamicFlagMaps == nil {
		repman.DynamicFlagMaps = map[string]map[string]interface{}{}
	}
	if repman.VersionConfs == nil {
		repman.VersionConfs = map[string]*config.ConfVersion{}
	}
	v := viper.New()
	v.SetConfigType("toml")
	if err := v.ReadConfig(strings.NewReader(`
[Default]
prov-orchestrator = "opensvc"
prov-orchestrator-cluster = "cloud18"
prov-net-cni-cluster = "s18"

[saved-stack]
prov-orchestrator = "os-lab"
prov-orchestrator-cluster = ""

[saved-plain]
title = "plain"
`)); err != nil {
		t.Fatal(err)
	}
	defaultImmutable := map[string]interface{}{"prov-orchestrator": "opensvc", "prov-orchestrator-cluster": "cloud18", "prov-net-cni-cluster": "s18"}
	base := *repman.Conf
	base.ProvOrchestrator = "opensvc"
	base.ProvOrchestratorCluster = "cloud18"
	base.ProvNetCNICluster = "s18"
	base.ConfRewrite = true
	base.SetOrchestratorBlocks(map[string]*config.OrchestratorConfig{"os-lab": {Name: "os-lab", Type: config.ConstOrchestratorOpenStack, ProvNetCNICluster: "dbnet"}})

	stack := repman.GetClusterConfig(v, defaultImmutable, map[string]interface{}{}, "stack", base)
	if stack.ProvOrchestrator != config.ConstOrchestratorOpenStack {
		t.Fatalf("the cluster resolves its OpenStack block: %q", stack.ProvOrchestrator)
	}
	if stack.ProvOrchestratorCluster != "" {
		t.Fatalf("an OpenStack cluster inherited the OpenSVC cluster name: %q (its saved value is empty)", stack.ProvOrchestratorCluster)
	}
	if stack.ProvNetCNICluster != "dbnet" {
		t.Fatalf("an OpenStack cluster gets its block's network, got %q", stack.ProvNetCNICluster)
	}
	for _, k := range []string{"prov-orchestrator-cluster", "prov-net-cni-cluster"} {
		if _, locked := repman.ImmuableFlagMaps["stack"][k]; locked {
			t.Fatalf("%s: the instance's OpenSVC value locks an OpenStack cluster", k)
		}
	}

	plain := repman.GetClusterConfig(v, defaultImmutable, map[string]interface{}{}, "plain", base)
	if plain.ProvOrchestratorCluster != "cloud18" || plain.ProvNetCNICluster != "s18" {
		t.Fatalf("an OpenSVC cluster inherits the instance's values: %q %q", plain.ProvOrchestratorCluster, plain.ProvNetCNICluster)
	}
	if v, locked := repman.ImmuableFlagMaps["plain"]["prov-orchestrator-cluster"]; !locked || v != "cloud18" {
		t.Fatal("an OpenSVC cluster stays locked by the instance's /etc value (T16)")
	}
}
