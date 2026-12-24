// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
)

// A cluster with prov-orchestrator = proxmox runs on the script contract, as openstack: the
// backend is the script one of type proxmox, its services the on-premise ones, and its host
// actions the delivered orchestrator-proxmox's. The executable gets the Proxmox API URL and the
// token (from the cluster's secrets, decrypted) in its environment, never on its command line.
func TestProxmoxIsTheScriptContract(t *testing.T) {
	cl, server := hostContractCluster(t, config.ConstOrchestratorProxmox)
	cl.Conf.ProxmoxAPIURL = "https://pve.example:8006"
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.Conf.Secrets.Set("proxmox-api-token", config.Secret{Value: fakeProxmoxToken})
	cl.Conf.ProvDbHostVmids = server.URL + "=pve1/101"

	o, ok := cl.rawOrchestrator().(*scriptOrchestrator)
	if !ok {
		t.Fatalf("proxmox built %T, want the script contract", cl.rawOrchestrator())
	}
	if o.Type() != config.ConstOrchestratorProxmox || !o.Traits().HasHost || cl.GetOrchestrator() != config.ConstOrchestratorOnPremise {
		t.Fatalf("type %q traits %+v service type %q", o.Type(), o.Traits(), cl.GetOrchestrator())
	}
	if _, ok := o.serviceBase().(*onPremiseOrchestrator); !ok {
		t.Fatalf("the services of a proxmox cluster run on %T, want the on-premise backend", o.serviceBase())
	}

	dir := t.TempDir()
	exe := fakeOrchestratorScript(t, dir, `echo '{"node":"pve1","vmid":"101","state":"running","uptime":120}'`)
	var typ string
	deliveredOrchestratorExecutableHook = func(_ *Cluster, ty string) (string, error) { typ = ty; return exe, nil }
	defer func() { deliveredOrchestratorExecutableHook = nil }()

	st, err := cl.Orchestrator().HostStatus(cl.DescribeDatabaseHost(server))
	if err != nil || st.State != "running" || st.Node != "pve1" || st.VMID != "101" || st.Uptime != 120*time.Second {
		t.Fatalf("host status: %+v %v", st, err)
	}
	if typ != config.ConstOrchestratorProxmox {
		t.Fatalf("the delivered executable looked up for %q, want proxmox (orchestrator-proxmox)", typ)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	env, _ := os.ReadFile(filepath.Join(dir, "env"))
	if !strings.HasPrefix(string(argv), "host-status database ") || strings.Contains(string(argv), fakeProxmoxToken) {
		t.Fatalf("argv %q", argv)
	}
	for _, want := range []string{
		"REPLICATION_MANAGER_PROXMOX_API_URL=https://pve.example:8006",
		"REPLICATION_MANAGER_PROXMOX_API_TOKEN=" + fakeProxmoxToken,
		"REPLICATION_MANAGER_HOST_NODE=pve1",
		"REPLICATION_MANAGER_HOST_VMID=101",
	} {
		if !strings.Contains(string(env), want) {
			t.Errorf("%s missing from the executable's environment", want)
		}
	}
}

// Without the delivered executable (not installed, or no licence), a proxmox cluster keeps its
// service operations (the on-premise ones) and its host actions answer not supported.
func TestProxmoxWithoutExecutable(t *testing.T) {
	cl, server := hostContractCluster(t, config.ConstOrchestratorProxmox)
	cl.Conf.ProvDbHostVmids = server.URL + "=pve1/101"
	_, err := cl.Orchestrator().HostStatus(cl.DescribeDatabaseHost(server))
	if err == nil || !strings.Contains(err.Error(), "orchestrator-proxmox") {
		t.Fatalf("host status without the executable: %v", err)
	}
}

// The contract's exit 4 is a failure the infrastructure gives for good (ErrOrchestratorRefused,
// a wait stops at once); exit 1 is a failure that may pass (retried); both open ERR00149.
func TestScriptExitRefused(t *testing.T) {
	cl, server, o, _ := newScriptTestCluster(t, `case "$1" in
host-status) echo "permission check failed" >&2; exit 4 ;;
host-start) echo "busy" >&2; exit 1 ;;
esac
exit 3`)
	_, err := o.hostAction(scriptActionHostStatus, server, false)
	if !errors.Is(err, ErrOrchestratorRefused) || errors.Is(err, ErrOrchestratorNotSupported) || !strings.Contains(err.Error(), "permission check failed") {
		t.Fatalf("exit 4: %v", err)
	}
	_, err = o.hostAction(scriptActionHostStart, server, false)
	if err == nil || errors.Is(err, ErrOrchestratorRefused) || errors.Is(err, ErrOrchestratorNotSupported) {
		t.Fatalf("exit 1: %v", err)
	}
	for _, action := range []string{scriptActionHostStatus, scriptActionHostStart} {
		if _, ok := cl.orchestratorFailures.Load(server.URL + "@" + action); !ok {
			t.Errorf("%s: no ERR00149", action)
		}
	}
}
