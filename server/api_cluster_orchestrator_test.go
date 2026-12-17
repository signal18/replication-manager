// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"slices"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/tidwall/gjson"
)

// The cluster API tells the GUI what its orchestrator is: the resolved type and the block's name
// in the configuration, the traits that gate the actions on the server (hasHost: the host
// actions), and the cluster settings the block sets (refused by the cluster settings API, shown
// locked). A cluster on a named block of type proxmox is a proxmox cluster for the GUI.
func TestClusterAPIPayloadOrchestrator(t *testing.T) {
	cl := newOnPremiseSSHTestCluster(t)

	payload, err := buildClusterAPIPayload(cl)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(payload, "orchestratorTraits.hasHost").Bool() {
		t.Fatalf("a cluster without an orchestrator drives no host: %s", gjson.GetBytes(payload, "orchestratorTraits").Raw)
	}
	if raw := gjson.GetBytes(payload, "orchestratorBlockSettings").Raw; raw != "[]" {
		t.Fatalf("the flat form: no block setting, got %s", raw)
	}

	// prov-orchestrator = "pve-lab", a block of type proxmox (resolved as at load)
	cl.Conf.ProvOrchestrator = "pve-lab"
	if err := cl.SetOrchestratorBlocks(map[string]*config.OrchestratorConfig{
		"pve-lab": {Name: "pve-lab", Type: config.ConstOrchestratorProxmox, ProxmoxAPIURL: "https://pve.example:8006"},
	}); err != nil {
		t.Fatal(err)
	}

	payload, err = buildClusterAPIPayload(cl)
	if err != nil {
		t.Fatal(err)
	}
	if typ, name := gjson.GetBytes(payload, "config.provOrchestrator").String(), gjson.GetBytes(payload, "config.provOrchestratorName").String(); typ != config.ConstOrchestratorProxmox || name != "pve-lab" {
		t.Fatalf("type %q name %q, want proxmox and pve-lab", typ, name)
	}
	if !gjson.GetBytes(payload, "orchestratorTraits.hasHost").Bool() || !gjson.GetBytes(payload, "orchestratorTraits.hostBySsh").Bool() {
		t.Fatalf("a proxmox block drives the hosts, over SSH for the services: %s", gjson.GetBytes(payload, "orchestratorTraits").Raw)
	}
	var keys []string
	for _, k := range gjson.GetBytes(payload, "orchestratorBlockSettings").Array() {
		keys = append(keys, k.String())
	}
	for _, k := range []string{"proxmox-api-url", "proxmox-api-token", "onpremise-ssh-credential"} {
		if !slices.Contains(keys, k) {
			t.Errorf("%s is the block's, missing from %v", k, keys)
		}
	}
	for _, k := range []string{"prov-db-host-template", "prov-net-cni-cluster", "prov-orchestrator-cluster"} {
		if slices.Contains(keys, k) {
			t.Errorf("%s is the cluster's own, listed as the block's", k)
		}
	}
}
