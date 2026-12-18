// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"reflect"
	"strings"
	"testing"
)

func migrationConf(host, p12, template string) *Config {
	c := &Config{ProvHost: host, ProvDbHostTemplate: template, OnPremiseSSHPort: 22, DefaultFlagMap: testDefaults}
	c.Secrets = NewSecrets(nil)
	c.Secrets.Set("opensvc-p12-secret", Secret{Value: p12})
	return c
}

// #2657: the upgrade to the orchestrator entries. A cluster whose values are the instance's is
// attached to its type's entry; one with values of its own (another collector, another p12
// secret) gets its own extra instance <type>-<cluster>; a fallback key the entry leaves unset
// never makes a difference; a cluster already on a block is left alone; a type in use but not
// enabled still gets its entry; the plan never prints a value; applied, it is empty (idempotent).
func TestPlanOrchestratorMigration(t *testing.T) {
	inst := migrationConf("collector.example:1215", "p12-secret-of-the-instance", "")
	inst.ProvOrchestratorEnable = "opensvc,onpremise,proxmox"

	same := migrationConf("collector.example:1215", "p12-secret-of-the-instance", "")
	same.ProvOrchestrator = ConstOrchestratorOpenSVC
	otherHost := migrationConf("collector2.example:1215", "p12-secret-of-the-instance", "")
	otherHost.ProvOrchestrator = ConstOrchestratorOpenSVC
	otherSecret := migrationConf("collector.example:1215", "another-p12", "")
	otherSecret.ProvOrchestrator = ConstOrchestratorOpenSVC
	ownTemplate := migrationConf("", "", "pve2/9100") // the entry leaves the template unset
	ownTemplate.ProvOrchestrator = ConstOrchestratorProxmox
	onBlock := migrationConf("elsewhere:1215", "", "")
	onBlock.ProvOrchestrator, onBlock.ProvOrchestratorName = ConstOrchestratorOpenSVC, "site2"
	kube := migrationConf("", "", "")
	kube.ProvOrchestrator = ConstOrchestratorKubernetes

	clusters := map[string]*Config{"same": same, "other_host": otherHost, "secret": otherSecret,
		"tpl": ownTemplate, "onblock": onBlock, "k8s": kube}
	existing := map[string]*OrchestratorConfig{"site2": {Name: "site2", Type: ConstOrchestratorOpenSVC}}
	plan := inst.PlanOrchestratorMigration(clusters, existing)

	for _, typ := range []string{"opensvc", "onpremise", "proxmox", "kube"} {
		if _, ok := plan.Entries[typ]; !ok {
			t.Errorf("no entry for %s (enabled or in use)", typ)
		}
	}
	if _, ok := plan.Entries["slapos"]; ok {
		t.Error("an entry for a type neither enabled nor in use")
	}
	if plan.Entries["opensvc"]["opensvc-host"] != "collector.example:1215" {
		t.Fatalf("the type entry is built from the instance's values: %q", plan.Entries["opensvc"]["opensvc-host"])
	}
	wantAttach := map[string]string{"same": "opensvc", "other_host": "opensvc-other_host", "secret": "opensvc-secret", "tpl": "proxmox", "k8s": "kube"}
	if !reflect.DeepEqual(plan.Attach, wantAttach) {
		t.Fatalf("attach %v, want %v", plan.Attach, wantAttach)
	}
	if e := plan.Extras["opensvc-other_host"]; e.Cluster != "other_host" || !reflect.DeepEqual(e.Differ, []string{"opensvc-host"}) || e.Values["opensvc-host"] != "collector2.example:1215" {
		t.Fatalf("extra instance from the cluster's values: %+v", e)
	}
	if e := plan.Extras["opensvc-secret"]; !reflect.DeepEqual(e.Differ, []string{"opensvc-p12-secret"}) {
		t.Fatalf("a different secret (compared decrypted) makes an extra instance: %+v", e.Differ)
	}
	for _, line := range plan.Lines() {
		for _, secret := range []string{"p12-secret-of-the-instance", "another-p12"} {
			if strings.Contains(line, secret) {
				t.Fatalf("a secret in the plan's lines (F10): %s", line)
			}
		}
	}

	// applied: the entries and extras exist, the clusters on them: nothing more to do
	applied := map[string]*OrchestratorConfig{"site2": existing["site2"]}
	for name := range plan.Entries {
		applied[name] = &OrchestratorConfig{Name: name, Type: name}
	}
	for name, e := range plan.Extras {
		applied[name] = &OrchestratorConfig{Name: name, Type: e.Type}
	}
	for c, target := range plan.Attach {
		clusters[c].ProvOrchestratorName = target
	}
	if again := inst.PlanOrchestratorMigration(clusters, applied); !again.Empty() {
		t.Fatalf("the migration runs again: %v", again.Lines())
	}
	// a type migrated before is never migrated again, even with a flat cluster on it (a cluster
	// created afterwards attaches by name)
	late := migrationConf("collector9.example:1215", "", "")
	late.ProvOrchestrator = ConstOrchestratorOpenSVC
	if again := inst.PlanOrchestratorMigration(map[string]*Config{"late": late}, applied); !again.Empty() {
		t.Fatalf("a type migrated before is migrated again: %v", again.Lines())
	}
	// an extra name already taken: the cluster is left as it is, said so
	taken := map[string]*OrchestratorConfig{"opensvc-other_host": {Name: "opensvc-other_host", Type: ConstOrchestratorOpenSVC}}
	otherHost.ProvOrchestratorName = ""
	p2 := inst.PlanOrchestratorMigration(map[string]*Config{"other_host": otherHost}, taken)
	if _, ok := p2.Attach["other_host"]; ok || p2.Skipped["other_host"] == "" {
		t.Fatalf("a taken extra name: %+v", p2)
	}
}

// #2657: a cluster inherits its orchestrator's values. A flat cluster on a type resolves to the
// type's entry once it exists (no change of its prov-orchestrator), takes the entry's values, and
// takes an edit of the entry at the next resolution; a type's entry is named after its type,
// another type's name stays refused; the choice list shows each type once.
func TestOrchestratorTypeEntryInheritance(t *testing.T) {
	if err := ValidateOrchestratorIdentity(&OrchestratorConfig{Name: "opensvc", Type: "opensvc"}); err != nil {
		t.Fatalf("a type's own entry: %v", err)
	}
	if err := ValidateOrchestratorIdentity(&OrchestratorConfig{Name: "kube", Type: "opensvc"}); err == nil {
		t.Fatal("another type's name accepted")
	}
	entry := &OrchestratorConfig{Name: "opensvc", Type: ConstOrchestratorOpenSVC, ProvHost: "collector.example:1215"}
	if !IsOrchestratorTypeEntry(entry) || IsOrchestratorTypeEntry(&OrchestratorConfig{Name: "opensvc-bis", Type: "opensvc"}) {
		t.Fatal("IsOrchestratorTypeEntry")
	}
	cl := &Config{ProvOrchestrator: ConstOrchestratorOpenSVC, ProvHost: "", DefaultFlagMap: testDefaults, ProvOrchestratorEnable: "opensvc"}
	cl.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"opensvc": entry})
	if err := cl.ResolveOrchestrator(cl.ConfiguredOrchestrator()); err != nil {
		t.Fatal(err)
	}
	if cl.ProvOrchestratorName != "opensvc" || cl.ProvHost != "collector.example:1215" || !cl.OrchestratorBlockOwns("opensvc-host") {
		t.Fatalf("the cluster inherits its type's entry: %q %q", cl.ProvOrchestratorName, cl.ProvHost)
	}
	edited := entry.Clone()
	edited.ProvHost = "collector-new.example:1215"
	cl.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"opensvc": edited})
	if err := cl.ResolveOrchestrator(cl.ConfiguredOrchestrator()); err != nil {
		t.Fatal(err)
	}
	if cl.ProvHost != "collector-new.example:1215" {
		t.Fatalf("an edit of the entry is inherited: %q", cl.ProvHost)
	}
	n := 0
	for _, o := range cl.GetOrchestratorsProv() {
		if o.Name == "opensvc" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the type listed %d times in the choices", n)
	}
}
