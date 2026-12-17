// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/pluginsig"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The orchestrator contract is wire 2 (the proxies' VMs). A delivered executable of a wire-1 build
// is refused, even where no public key is configured to verify signatures, and is asked nothing:
// the provisioning that needs it stops with the reason, its unprovisioning keeps the VM and its
// entry, and ERR00149 names it (refused) for each action. This build's executable passes the wire
// check. A missing executable opens no state.
func TestDeliveredOrchestratorWire(t *testing.T) {
	cl, server := hostContractCluster(t, config.ConstOrchestratorProxmox)
	cl.Conf.WorkingDir = t.TempDir()
	cl.Conf.PluginSigningPublicKey = ""
	dir := filepath.Join(cl.Conf.WorkingDir, "plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(t.TempDir(), "ran")
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := pluginsig.Sign(priv, []byte("#!/bin/sh\necho ran >> "+ran+"\nexit 3\n"), "orchestrator-proxmox", "v4.0.6")
	if err != nil {
		t.Fatal(err)
	}
	// what a wire-1 build delivered: the same trailer saying wire 1 (rewritten: no key verifies it here)
	old := bytes.Replace(signed, []byte(`"wire":2`), []byte(`"wire":1`), 1)
	if bytes.Equal(old, signed) {
		t.Fatal("the trailer holds no wire 2")
	}
	exe := filepath.Join(dir, "orchestrator-proxmox")
	if err := os.WriteFile(exe, old, 0o755); err != nil {
		t.Fatal(err)
	}
	failure := func(action string) string {
		v, ok := cl.orchestratorFailures.Load(server.URL + "@" + action)
		if !ok {
			return ""
		}
		return v.(state.State).ErrDesc
	}
	o := cl.Orchestrator().(*proxmoxOrchestrator)
	err = o.ProvisionHost(DatabaseHost(server))
	if err == nil || !errors.Is(err, pluginsig.ErrWrongWire) || !strings.Contains(err.Error(), "orchestrator wire 1") || !strings.Contains(err.Error(), "orchestrator wire 2") {
		t.Fatalf("a wire-1 executable: %v", err)
	}
	if d := failure(scriptActionProvisionHost); !strings.Contains(d, "refused") || !strings.Contains(d, "wrong wire version") {
		t.Fatalf("ERR00149 of the provisioning: %q", d)
	}
	cl.Conf.ProvDbHostVmids = server.URL + "=pve1/101"
	if err := o.UnprovisionHost(DatabaseHost(server)); err != nil || cl.Conf.ProvDbHostVmids != server.URL+"=pve1/101" {
		t.Fatalf("the VM and its entry are kept: %v %q", err, cl.Conf.ProvDbHostVmids)
	}
	if d := failure(scriptActionUnprovisionHost); !strings.Contains(d, "wrong wire version") {
		t.Fatalf("ERR00149 of the unprovisioning: %q", d)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the wire-1 executable was run")
	}
	// this build's executable: no wire refusal (the instance's licence decides after)
	if err := os.WriteFile(exe, signed, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.deliveredOrchestratorExecutable("proxmox"); err != nil && errors.Is(err, pluginsig.ErrWrongWire) {
		t.Fatalf("this build's executable refused for its wire: %v", err)
	}
	// none installed: the provisioning stops and says why, no state
	cl.orchestratorFailures.Delete(server.URL + "@" + scriptActionProvisionHost)
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if err := o.ProvisionHost(DatabaseHost(server)); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("no executable: %v", err)
	}
	if d := failure(scriptActionProvisionHost); d != "" {
		t.Fatalf("a missing executable opened %q", d)
	}
}
