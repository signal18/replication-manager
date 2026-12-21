// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"reflect"
	"testing"
)

var scopeDefaults = map[string]interface{}{"prov-orchestrator": "opensvc", "prov-orchestrator-cluster": "local",
	"prov-net-cni-cluster": "default", "opensvc-host": "", "onpremise-ssh-port": 22, "prov-orchestrator-script-timeout": 600}

// #2681: the type-scoped keys are the OpenSVC cluster and network names, nothing else.
func TestOrchestratorInstanceKeys(t *testing.T) {
	if got, want := OrchestratorInstanceKeys(), []string{"prov-orchestrator-cluster", "prov-net-cni-cluster"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("type-scoped keys %v, want %v", got, want)
	}
	if IsOrchestratorInstanceKey("opensvc-host") || IsOrchestratorInstanceKey("prov-db-host-template") || IsOrchestratorInstanceKey("not-a-key") {
		t.Fatal("only the tagged keys are type-scoped")
	}
}

// #2681: the instance's type is its prov-orchestrator from the configuration file, else the
// setting's default; never the runtime value. Its type-scoped values reach its own type only.
func TestInstanceOrchestratorKeyApplies(t *testing.T) {
	inst := &Config{ProvOrchestrator: "proxmox", DefaultFlagMap: scopeDefaults,
		ImmuableFlagMap: map[string]interface{}{"prov-orchestrator-cluster": "cloud18"}}
	if got := inst.InstanceOrchestratorType(); got != ConstOrchestratorOpenSVC {
		t.Fatalf("no prov-orchestrator in /etc: the instance's type is the default opensvc, got %q (the runtime default never counts)", got)
	}
	if !inst.InstanceOrchestratorKeyApplies("prov-orchestrator-cluster", ConstOrchestratorOpenSVC) {
		t.Fatal("an OpenSVC cluster inherits the instance's OpenSVC cluster name")
	}
	for _, typ := range []string{ConstOrchestratorOpenStack, ConstOrchestratorProxmox, ConstOrchestratorScript, ConstOrchestratorKubernetes} {
		if inst.InstanceOrchestratorKeyApplies("prov-orchestrator-cluster", typ) || inst.InstanceOrchestratorKeyApplies("prov-net-cni-cluster", typ) {
			t.Fatalf("a %s cluster must not inherit the OpenSVC-only values", typ)
		}
		if !inst.InstanceOrchestratorKeyApplies("onpremise-ssh-port", typ) {
			t.Fatalf("a key that is not type-scoped applies to %s", typ)
		}
	}
	// an instance whose configuration file names proxmox owns no OpenSVC/Kubernetes cluster: its
	// zone stays the default of every cluster, as before (F8)
	pve := &Config{DefaultFlagMap: scopeDefaults, ImmuableFlagMap: map[string]interface{}{"prov-orchestrator": "proxmox", "prov-orchestrator-cluster": "lab.example"}}
	if pve.InstanceOrchestratorType() != ConstOrchestratorProxmox || !pve.InstanceOrchestratorKeyApplies("prov-orchestrator-cluster", ConstOrchestratorProxmox) || !pve.InstanceOrchestratorKeyApplies("prov-orchestrator-cluster", ConstOrchestratorOpenStack) {
		t.Fatal("a proxmox instance gives its zone to its clusters as before")
	}
	// a Kubernetes instance: its cluster domain is its own type's
	k8s := &Config{DefaultFlagMap: scopeDefaults, ImmuableFlagMap: map[string]interface{}{"prov-orchestrator": "kube", "prov-orchestrator-cluster": "cluster.local"}}
	if !k8s.InstanceOrchestratorKeyApplies("prov-orchestrator-cluster", ConstOrchestratorKubernetes) || k8s.InstanceOrchestratorKeyApplies("prov-orchestrator-cluster", ConstOrchestratorOpenStack) {
		t.Fatal("a Kubernetes instance's domain reaches its Kubernetes clusters only")
	}
	// an onpremise instance (the default outside the pro build) has no OpenSVC cluster: its value
	// stays the default of every cluster, its Proxmox clusters' zone included (F8)
	onp := &Config{DefaultFlagMap: map[string]interface{}{"prov-orchestrator": "onpremise"}, ImmuableFlagMap: map[string]interface{}{"prov-orchestrator-cluster": "lab.example"}}
	if !onp.InstanceOrchestratorKeyApplies("prov-orchestrator-cluster", ConstOrchestratorProxmox) || !onp.InstanceOrchestratorKeyApplies("prov-orchestrator-cluster", ConstOrchestratorOpenStack) {
		t.Fatal("an onpremise instance's zone reaches its host clusters as before")
	}
	o, oimm := &Config{ProvOrchestratorCluster: "lab.example", DefaultFlagMap: onp.DefaultFlagMap}, map[string]interface{}{"prov-orchestrator-cluster": "lab.example"}
	o.ScopeInstanceOrchestratorKeysAtLoad("onpremise", "proxmox", oimm, map[string]interface{}{}, nil)
	if o.ProvOrchestratorCluster != "lab.example" || oimm["prov-orchestrator-cluster"] != "lab.example" {
		t.Fatal("an onpremise instance: nothing scoped at load")
	}
	// a block name resolves to its type
	pve.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"pve-lab": {Name: "pve-lab", Type: ConstOrchestratorProxmox}})
	inst.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"os-bis": {Name: "os-bis", Type: ConstOrchestratorOpenSVC}})
	if !inst.InstanceOrchestratorKeyApplies("prov-orchestrator-cluster", "os-bis") {
		t.Fatal("a block of the instance's type is of the instance's type")
	}
}

// #2681: at load, a cluster of another type loses the instance's values (maps and field), a
// cluster of the instance's type keeps them, a value of the cluster's own section is never scoped.
func TestScopeInstanceOrchestratorKeysAtLoad(t *testing.T) {
	newCluster := func() (*Config, map[string]interface{}, map[string]interface{}) {
		c := &Config{ProvOrchestratorCluster: "cloud18", ProvNetCNICluster: "s18", OnPremiseSSHPort: 2222, DefaultFlagMap: scopeDefaults}
		imm := map[string]interface{}{"prov-orchestrator-cluster": "cloud18", "prov-net-cni-cluster": "s18", "onpremise-ssh-port": 2222}
		dyn := map[string]interface{}{}
		return c, imm, dyn
	}

	os, imm, dyn := newCluster()
	os.ScopeInstanceOrchestratorKeysAtLoad("opensvc", "opensvc", imm, dyn, nil)
	if os.ProvOrchestratorCluster != "cloud18" || imm["prov-orchestrator-cluster"] != "cloud18" {
		t.Fatal("an OpenSVC cluster keeps the instance's value, immutable")
	}

	stack, imm, dyn := newCluster()
	stack.ScopeInstanceOrchestratorKeysAtLoad("opensvc", "openstack", imm, dyn, nil)
	if stack.ProvOrchestratorCluster != "local" || stack.ProvNetCNICluster != "default" {
		t.Fatalf("an OpenStack cluster gets the settings' defaults, got %q %q", stack.ProvOrchestratorCluster, stack.ProvNetCNICluster)
	}
	if _, ok := imm["prov-orchestrator-cluster"]; ok {
		t.Fatal("the instance's value is no longer immutable for an OpenStack cluster")
	}
	if stack.OnPremiseSSHPort != 2222 || imm["onpremise-ssh-port"] != 2222 {
		t.Fatal("a key that is not type-scoped is inherited as before")
	}

	own, imm, dyn := newCluster()
	own.ScopeInstanceOrchestratorKeysAtLoad("opensvc", "openstack", imm, dyn, func(k string) bool { return k == "prov-orchestrator-cluster" })
	if own.ProvOrchestratorCluster != "cloud18" || imm["prov-orchestrator-cluster"] != "cloud18" {
		t.Fatal("a value the cluster's own section sets stays the cluster's")
	}

	// a value of the instance's global settings (dynamic) is scoped too
	d := &Config{ProvOrchestratorCluster: "runtime", DefaultFlagMap: scopeDefaults}
	dimm, ddyn := map[string]interface{}{}, map[string]interface{}{"prov-orchestrator-cluster": "runtime"}
	d.ScopeInstanceOrchestratorKeysAtLoad("opensvc", "proxmox", dimm, ddyn, nil)
	if d.ProvOrchestratorCluster != "local" || len(ddyn) != 0 {
		t.Fatal("a dynamic instance value does not reach a Proxmox cluster")
	}
}

// #2681: at runtime, a cluster changing type gains or loses the instance's values; a block's
// value wins; a value the cluster set at runtime stays.
func TestScopeInstanceOrchestratorKeysRuntime(t *testing.T) {
	c := &Config{ProvOrchestrator: "opensvc", ProvOrchestratorCluster: "cloud18", ProvNetCNICluster: "s18", DefaultFlagMap: scopeDefaults,
		ImmuableFlagMap: map[string]interface{}{"prov-orchestrator-cluster": "cloud18", "prov-net-cni-cluster": "s18"},
		DynamicFlagMap:  map[string]interface{}{}}
	c.ScopeInstanceOrchestratorKeysAtLoad("opensvc", "opensvc", c.ImmuableFlagMap, c.DynamicFlagMap, nil)

	if err := c.ResolveOrchestrator("openstack"); err != nil {
		t.Fatal(err)
	}
	c.ScopeInstanceOrchestratorKeys()
	if c.ProvOrchestratorCluster != "local" || c.ProvNetCNICluster != "default" {
		t.Fatalf("switched to openstack: defaults, got %q %q", c.ProvOrchestratorCluster, c.ProvNetCNICluster)
	}
	if _, ok := c.GetImmuableFlag("prov-orchestrator-cluster"); ok {
		t.Fatal("switched to openstack: no longer locked by the instance")
	}

	// the cluster sets the instance's own value on itself at runtime: it is its own, kept
	c.ProvOrchestratorCluster = "cloud18"
	c.SetDynamicFlag("prov-orchestrator-cluster", "cloud18")
	c.ScopeInstanceOrchestratorKeys()
	if c.ProvOrchestratorCluster != "cloud18" {
		t.Fatal("a value the cluster set itself is kept, even equal to the instance's")
	}
	// the cluster clears it at runtime (an empty zone): kept while of another type
	c.ProvOrchestratorCluster = ""
	c.SetDynamicFlag("prov-orchestrator-cluster", "")
	c.ScopeInstanceOrchestratorKeys()
	if c.ProvOrchestratorCluster != "" {
		t.Fatalf("an empty value the cluster set stays empty, got %q", c.ProvOrchestratorCluster)
	}
	if c.InstanceOrchestratorValueDiffers("prov-orchestrator-cluster", "") {
		t.Fatal("another type: the instance gives nothing, nothing to compare")
	}

	// back to OpenSVC: the instance's values, locked again
	c.DeleteDynamicFlag("prov-orchestrator-cluster")
	if err := c.ResolveOrchestrator("opensvc"); err != nil {
		t.Fatal(err)
	}
	c.ScopeInstanceOrchestratorKeys()
	if c.ProvOrchestratorCluster != "cloud18" || c.ProvNetCNICluster != "s18" {
		t.Fatalf("back to opensvc: the instance's values, got %q %q", c.ProvOrchestratorCluster, c.ProvNetCNICluster)
	}
	if v, ok := c.GetImmuableFlag("prov-orchestrator-cluster"); !ok || v != "cloud18" {
		t.Fatal("back to opensvc: locked again by the instance's /etc")
	}

	// a block of another type that sets the network keeps its value
	c.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"os-lab": {Name: "os-lab", Type: ConstOrchestratorOpenStack, ProvNetCNICluster: "dbnet"}})
	if err := c.ResolveOrchestrator("os-lab"); err != nil {
		t.Fatal(err)
	}
	c.ScopeInstanceOrchestratorKeys()
	if c.ProvNetCNICluster != "dbnet" || c.ProvOrchestratorCluster != "local" {
		t.Fatalf("on an OpenStack block: its network, the default zone; got %q %q", c.ProvNetCNICluster, c.ProvOrchestratorCluster)
	}
}

// #2681 (b): a cluster of the instance's type whose instance value comes from the global
// settings: a value at the setting's default is written by the save, never replaced by the
// instance's at the next load.
func TestInstanceOrchestratorValueDiffers(t *testing.T) {
	c := &Config{ProvOrchestrator: "opensvc", DefaultFlagMap: scopeDefaults}
	c.ScopeInstanceOrchestratorKeysAtLoad("opensvc", "opensvc", map[string]interface{}{}, map[string]interface{}{"prov-orchestrator-cluster": "cloud18"}, nil)
	if !c.InstanceOrchestratorValueDiffers("prov-orchestrator-cluster", "local") {
		t.Fatal("the default differs from the instance's value: the save must write it")
	}
	if c.InstanceOrchestratorValueDiffers("prov-orchestrator-cluster", "cloud18") || c.InstanceOrchestratorValueDiffers("opensvc-host", "") {
		t.Fatal("the instance's own value, or a key the instance does not give, is left out as before")
	}
}

// #2681: the upgrade's type entries: an OpenStack entry never gets the OpenSVC cluster name.
func TestOrchestratorTypeEntryValuesScoped(t *testing.T) {
	inst := &Config{ProvOrchestratorCluster: "cloud18", ProvNetCNICluster: "s18", DefaultFlagMap: scopeDefaults,
		ImmuableFlagMap: map[string]interface{}{"prov-orchestrator-cluster": "cloud18"}}
	if v := orchestratorTypeEntryValues(inst, ConstOrchestratorOpenSVC); v["prov-orchestrator-cluster"] != "cloud18" {
		t.Fatalf("the OpenSVC entry takes the instance's value, got %q", v["prov-orchestrator-cluster"])
	}
	v := orchestratorTypeEntryValues(inst, ConstOrchestratorOpenStack)
	if v["prov-orchestrator-cluster"] != "local" || v["prov-net-cni-cluster"] != "default" {
		t.Fatalf("the OpenStack entry starts at the defaults, got %q %q", v["prov-orchestrator-cluster"], v["prov-net-cni-cluster"])
	}
}
