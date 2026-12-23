// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/signature"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The orchestrator contract is wire 2 (the proxies' VMs). A delivered executable of a wire-1 build
// is refused, even where no public key is configured to verify signatures, and is asked nothing:
// the provisioning that needs it stops with the reason, its unprovisioning keeps the VM and its
// entry, and ERR00149 names it (refused) for each host action. This build's executable passes the
// wire check. A missing executable opens no state, and closes the refusals.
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
	o := cl.rawOrchestrator().(*proxmoxOrchestrator)
	failure := func(action string) string {
		v, ok := cl.orchestratorFailures.Load(orchestratorRefusalKey + o.contract.name + ":" + server.URL + "@" + action)
		if !ok {
			return ""
		}
		return v.(state.State).ErrDesc
	}
	err = o.Provision(o.cluster.describeHostIdentity(DatabaseHost(server)))
	if err == nil || !errors.Is(err, pluginsig.ErrWrongWire) || !strings.Contains(err.Error(), "orchestrator wire 1") || !strings.Contains(err.Error(), "orchestrator wire 2") {
		t.Fatalf("a wire-1 executable: %v", err)
	}
	if d := failure(scriptActionProvisionHost); !strings.Contains(d, "refused") || !strings.Contains(d, "wrong wire version") {
		t.Fatalf("ERR00149 of the provisioning: %q", d)
	}
	cl.Conf.ProvDbHostVmids = server.URL + "=pve1/101"
	if err := o.Unprovision(o.cluster.describeHostIdentity(DatabaseHost(server))); err != nil || cl.Conf.ProvDbHostVmids != server.URL+"=pve1/101" {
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
	// none installed: the provisioning stops and says why; the refusals close, no state opens
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if err := o.Provision(o.cluster.describeHostIdentity(DatabaseHost(server))); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("no executable: %v", err)
	}
	for _, action := range []string{scriptActionProvisionHost, scriptActionUnprovisionHost} {
		if d := failure(action); d != "" {
			t.Fatalf("%s: still open without the refused executable: %q", action, d)
		}
	}
}

// A refused executable opens ERR00149 for a host action only: a service action takes
// replication-manager's own path, as the delivered executables' exit 3 to every service action,
// and nothing failed. The refusals close at the first call that finds the executable accepted,
// whatever its action, even one answered 3 (which never closes a failure): never a state left
// open by a refusal whose cause is gone.
func TestOrchestratorRefusalStates(t *testing.T) {
	cl, server := hostContractCluster(t, config.ConstOrchestratorOpenStack)
	exe := fakeOrchestratorScript(t, t.TempDir(), `exit 3`)
	refusal := fmt.Errorf("orchestrator-openstack: %w: built for orchestrator wire 1", pluginsig.ErrWrongWire)
	deliveredOrchestratorExecutableHook = func(*Cluster, string) (string, error) { return "", refusal }
	defer func() { deliveredOrchestratorExecutableHook = nil }()
	o := cl.rawOrchestrator().(*scriptOrchestrator)
	open := func() []string {
		var keys []string
		cl.orchestratorFailures.Range(func(k, _ interface{}) bool {
			keys = append(keys, k.(string))
			return true
		})
		return keys
	}
	if _, err := o.run(o.dbCall("start", server)); !errors.Is(err, ErrOrchestratorNotSupported) {
		t.Fatalf("a service action with a refused executable: %v", err)
	}
	if keys := open(); len(keys) != 0 {
		t.Fatalf("a service action opened %v", keys)
	}
	if _, err := o.hostAction(scriptActionHostStatus, server, false); !errors.Is(err, ErrOrchestratorNotSupported) {
		t.Fatalf("a host action with a refused executable: %v", err)
	}
	want := orchestratorRefusalKey + o.name + ":" + server.URL + "@" + scriptActionHostStatus
	if keys := open(); len(keys) != 1 || keys[0] != want {
		t.Fatalf("the host action's refusal: %v", keys)
	}
	cl.CheckOrchestratorFailures()
	if !cl.StateMachine.IsInState("ERR00149@" + want) {
		t.Fatal("no ERR00149 for the refusal")
	}
	// a build this replication-manager runs: a service action answered 3 closes the refusal, and
	// the next tick resolves ERR00149
	deliveredOrchestratorExecutableHook = func(*Cluster, string) (string, error) { return exe, nil }
	if _, err := o.run(o.dbCall("start", server)); !errors.Is(err, ErrOrchestratorNotSupported) {
		t.Fatalf("the accepted executable's exit 3: %v", err)
	}
	if keys := open(); len(keys) != 0 {
		t.Fatalf("still open with the executable accepted: %v", keys)
	}
	cl.StateMachine.ClearState() // the tick: the last one's states become the old ones
	cl.CheckOrchestratorFailures()
	resolved := false
	for _, s := range cl.StateMachine.GetResolvedStates() {
		resolved = resolved || s.ErrKey == "ERR00149@"+want
	}
	if !resolved {
		t.Fatalf("ERR00149 not resolved at the next tick: %v", cl.StateMachine.GetResolvedStates())
	}
	cl.StateMachine.ClearState()
	if cl.StateMachine.IsInState("ERR00149@" + want) {
		t.Fatal("ERR00149 still in the states of the tick after")
	}
}

// hostActions is the const block of the contract's host actions, value for value: a refused
// executable opens ERR00149 for the actions of that list only, so a host action added to the
// contract and not to the list would be refused without a state.
func TestHostActionsListed(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "orchestrator_script.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		var values []string
		block := false
		for _, spec := range g.Specs {
			v := spec.(*ast.ValueSpec)
			for i, name := range v.Names {
				block = block || name.Name == "scriptActionProvisionHost"
				if i < len(v.Values) {
					if lit, ok := v.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						value, _ := strconv.Unquote(lit.Value)
						values = append(values, value)
					}
				}
			}
		}
		if block {
			declared = values
		}
	}
	listed := slices.Clone(hostActions)
	slices.Sort(declared)
	slices.Sort(listed)
	if len(declared) == 0 || !slices.Equal(declared, listed) {
		t.Fatalf("host actions declared %v, hostActions %v", declared, listed)
	}
}
