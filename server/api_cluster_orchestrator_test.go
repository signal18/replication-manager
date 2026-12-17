// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"

	"github.com/signal18/replication-manager/cluster"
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
		"pve-lab": {Name: "pve-lab", Type: config.ConstOrchestratorProxmox, ProxmoxAPIURL: "https://pve.example:8006",
			ProvDbHostTemplate: "pve1/9000", ProvNetCNICluster: "vmbr1", ProvOrchestratorCluster: "lab.example", ProvDbHostRebootTimeout: 900},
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
	// the block's: its access, and the infrastructure under the servers (#2657)
	for _, k := range []string{"proxmox-api-url", "proxmox-api-token", "onpremise-ssh-port",
		"prov-db-host-template", "prov-net-cni-cluster", "prov-orchestrator-cluster", "prov-db-host-reboot-timeout"} {
		if !slices.Contains(keys, k) {
			t.Errorf("%s is the block's, missing from %v", k, keys)
		}
	}
	// the cluster's own: its servers' VMs, its rolling-upgrade switch, which block it attaches,
	// its SSH identity, and an infrastructure key the block leaves unset (the cluster's value stays)
	for _, k := range []string{"prov-db-host-vmids", "prov-db-rolling-upgrade-host", "prov-orchestrator", "prov-proxy-host-template", "prov-db-host-upgrade-script",
		"onpremise-ssh", "onpremise-ssh-private-key", "onpremise-ssh-credential"} {
		if slices.Contains(keys, k) {
			t.Errorf("%s is the cluster's own, listed as the block's", k)
		}
	}
}

// A setting the cluster's block sets is refused by the cluster settings API with its own error
// (409, "change it in Global settings, Orchestrators"), not the immutable configuration's; the
// cluster's own host settings are still set. The GUI's lock reads the same list
// (orchestratorBlockSettings), so the lock and the refusal never differ.
func TestClusterSettingRefusedByOrchestratorBlock(t *testing.T) {
	cl := newOnPremiseSSHTestCluster(t)
	cl.Conf.ProvOrchestrator = "pve-lab"
	if err := cl.SetOrchestratorBlocks(map[string]*config.OrchestratorConfig{
		"pve-lab": {Name: "pve-lab", Type: config.ConstOrchestratorProxmox, ProvDbHostTemplate: "pve1/9000"},
	}); err != nil {
		t.Fatal(err)
	}
	repman := &ReplicationManager{}
	for _, k := range cl.Conf.OrchestratorBlockKeys() {
		err := repman.setClusterSetting(cl, k, b64("x"))
		if !errors.Is(err, errOrchestratorBlockSetting) || errors.Is(err, errImmutableGlobalSetting) || setSettingErrorCode(err) != http.StatusConflict {
			t.Errorf("%s: %v (code %d), want the block's 409", k, err, setSettingErrorCode(err))
		}
	}
	if err := repman.setClusterSetting(cl, "prov-db-host-template", b64("pve2/9100")); err == nil || cl.Conf.ProvDbHostTemplate != "pve1/9000" {
		t.Fatalf("the block's template changed per cluster: %v %q", err, cl.Conf.ProvDbHostTemplate)
	}
	if err := repman.switchClusterSettings(cl, "prov-db-rolling-upgrade-host"); err != nil {
		t.Fatalf("the rolling-upgrade switch is the cluster's: %v", err)
	}
	// an infrastructure key the block leaves unset stays the cluster's: set per cluster (F8: a
	// cluster that set it on itself before keeps working)
	if err := repman.setClusterSetting(cl, "prov-db-host-upgrade-script", b64("/own/upgrade.sh")); err != nil || cl.Conf.ProvDbHostUpgradeScript != "/own/upgrade.sh" {
		t.Fatalf("an unset block key refused per cluster: %v %q", err, cl.Conf.ProvDbHostUpgradeScript)
	}
}

// #2657: a block is created, changed and removed by the instance administrator only: another
// local account, a Cloud18 (SSO) login or no login is refused (403) before anything else, and the
// API refuses a value for the SSH identity, which is the cluster's.
func TestOrchestratorBlockWriteAdminOnly(t *testing.T) {
	repman := &ReplicationManager{Clusters: map[string]*cluster.Cluster{}, Conf: &config.Config{TokenTimeout: 1}, Logrus: log.New()}
	repman.initKeys()
	for name, c := range map[string]struct {
		token string
		want  int
	}{
		"local admin":  {issueGlobalSettingsTestJWT(t, repman, "admin"), http.StatusInternalServerError}, // past the gate: no cluster
		"local viewer": {issueGlobalSettingsTestJWT(t, repman, "viewer"), http.StatusForbidden},
		"no login":     {"", http.StatusForbidden},
	} {
		for _, h := range []struct {
			method  string
			handler func(http.ResponseWriter, *http.Request)
		}{
			{http.MethodPost, repman.handlerMuxOrchestratorPut},
			{http.MethodDelete, repman.handlerMuxOrchestratorDelete},
		} {
			req := httptest.NewRequest(h.method, "/api/orchestrators/pve-lab", strings.NewReader(`{"type":"proxmox"}`))
			req = setMuxVars(req, map[string]string{"orchestratorName": "pve-lab"})
			if c.token != "" {
				req.Header.Set("Authorization", "Bearer "+c.token)
			}
			rr := httptest.NewRecorder()
			h.handler(rr, req)
			if rr.Code != c.want {
				t.Errorf("%s, %s: got %d, want %d (%s)", name, h.method, rr.Code, c.want, rr.Body.String())
			}
		}
	}
	for _, k := range []string{"onpremise-ssh", "onpremise-ssh-private-key", "onpremise-ssh-credential"} {
		if orchestratorSpecRefusal(OrchestratorSpec{Type: "proxmox", Keys: map[string]string{k: "x"}}) == nil {
			t.Errorf("%s set on a block: it is the cluster's", k)
		}
	}
	if orchestratorSpecRefusal(OrchestratorSpec{Type: "proxmox", Keys: map[string]string{"onpremise-ssh-port": "2222", "prov-db-host-template": "pve1/9000"}}) != nil {
		t.Error("the port and the template are the block's")
	}
}
