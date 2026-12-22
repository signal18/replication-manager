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
	// review of #2658: the migration never changes what a cluster runs with
	otherHost.ProvOrchestratorName = ""
	// a name taken by another block (another type): the next free suffix
	taken := map[string]*OrchestratorConfig{"opensvc-other_host": {Name: "opensvc-other_host", Type: ConstOrchestratorOnPremise}}
	if p2 := inst.PlanOrchestratorMigration(map[string]*Config{"other_host": otherHost}, taken); p2.Attach["other_host"] != "opensvc-other_host-2" || p2.Entries["opensvc"] == nil {
		t.Fatalf("a taken extra name: %v", p2.Lines())
	}
	// a stopped migration: the cluster's instance exists with its values: reused, not skipped
	mine := inst.NewOrchestratorConfig("opensvc-other_host", ConstOrchestratorOpenSVC)
	if err := ApplyOrchestratorSettings(mine, orchestratorTypeEntryValues(otherHost, ConstOrchestratorOpenSVC)); err != nil {
		t.Fatal(err)
	}
	p3 := inst.PlanOrchestratorMigration(map[string]*Config{"other_host": otherHost}, map[string]*OrchestratorConfig{"opensvc-other_host": mine})
	if p3.Attach["other_host"] != "opensvc-other_host" || len(p3.Extras) != 0 || p3.Entries["opensvc"] == nil {
		t.Fatalf("resume after a stop: %v", p3.Lines())
	}
	// two clusters whose names give the same extra name: two instances, each with its values
	a := migrationConf("a.example:1215", "", "")
	a.ProvOrchestrator = ConstOrchestratorOpenSVC
	b := migrationConf("b.example:1215", "", "")
	b.ProvOrchestrator = ConstOrchestratorOpenSVC
	p4 := inst.PlanOrchestratorMigration(map[string]*Config{"Prod.A": a, "prod-a": b}, map[string]*OrchestratorConfig{})
	if p4.Attach["Prod.A"] == p4.Attach["prod-a"] || len(p4.Extras) != 2 {
		t.Fatalf("two clusters collapsed into one instance: %v", p4.Lines())
	}
	for n, e := range p4.Extras {
		want := map[string]string{"Prod.A": "a.example:1215", "prod-a": "b.example:1215"}[e.Cluster]
		if e.Values["opensvc-host"] != want || p4.Attach[e.Cluster] != n {
			t.Fatalf("%s carries %q for %s", n, e.Values["opensvc-host"], e.Cluster)
		}
	}
	// two clusters with equal values and a leftover instance: one resumes it, the other gets its own
	left := inst.NewOrchestratorConfig("opensvc-prod-a", ConstOrchestratorOpenSVC)
	if err := ApplyOrchestratorSettings(left, orchestratorTypeEntryValues(a, ConstOrchestratorOpenSVC)); err != nil {
		t.Fatal(err)
	}
	a2 := migrationConf("a.example:1215", "", "")
	a2.ProvOrchestrator = ConstOrchestratorOpenSVC
	p6 := inst.PlanOrchestratorMigration(map[string]*Config{"Prod.A": a, "prod-a": a2}, map[string]*OrchestratorConfig{"opensvc-prod-a": left})
	if p6.Attach["Prod.A"] == p6.Attach["prod-a"] {
		t.Fatalf("two clusters resumed onto one instance: %v", p6.Lines())
	}
	// no valid name for a cluster with values of its own: the type entry is held (a flat cluster
	// resolves to it by name and would run with its values), the equal clusters stay flat
	long := migrationConf("long.example:1215", "", "")
	long.ProvOrchestrator = ConstOrchestratorOpenSVC
	eq := migrationConf("collector.example:1215", "p12-secret-of-the-instance", "")
	eq.ProvOrchestrator = ConstOrchestratorOpenSVC
	p5 := inst.PlanOrchestratorMigration(map[string]*Config{strings.Repeat("x", 80): long, "eq": eq}, map[string]*OrchestratorConfig{})
	if p5.Entries["opensvc"] != nil || p5.Held["opensvc"] == "" || p5.Attach["eq"] != "" {
		t.Fatalf("a type with an unplaceable cluster must be held: %v", p5.Lines())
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
