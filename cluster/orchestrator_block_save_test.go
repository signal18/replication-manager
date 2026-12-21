package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/manager"
	"github.com/signal18/replication-manager/utils/state"
)

// A cluster on an [orchestrator.<name>] block: in memory prov-orchestrator is the block's type,
// the block's keys and secret reach the configuration and the credential chain; the cluster's
// save writes the block's NAME as prov-orchestrator and a copy of the block's values (#2657: the
// block is the source of truth, the copy is for the BO's per-cluster reload), a secret never in
// clear; switching back to a type gives the keys their own value.
func TestClusterOnOrchestratorBlockSave(t *testing.T) {
	const token = "root@pam!repman=plain-token-value"
	cl, _ := newTestClusterServer(t)
	cl.ConfigManager = &manager.ConfigManager{}
	cl.Conf.ConfRewrite = true
	cl.Conf.SecretKey = []byte("0123456789abcdef")
	cl.Conf.DefaultFlagMap = map[string]interface{}{"prov-orchestrator": "onpremise", "proxmox-api-url": "", "onpremise-ssh-port": 22}
	cl.Conf.DynamicFlagMap = map[string]interface{}{}
	cl.Conf.ImmuableFlagMap = map[string]interface{}{}
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOnPremise

	b := cl.Conf.NewOrchestratorConfig("pve1", config.ConstOrchestratorProxmox)
	if err := config.ApplyOrchestratorSettings(b, map[string]string{"proxmox-api-url": "https://pve.example:8006", "proxmox-api-token": token, "onpremise-ssh-port": "2222"}); err != nil {
		t.Fatal(err)
	}
	cl.Conf.EncryptOrchestratorBlockSecrets(b)
	cl.CredentialChain() // the cache exists before the switch, as on a running cluster
	if err := cl.SetOrchestratorBlocks(map[string]*config.OrchestratorConfig{"pve1": b}); err != nil {
		t.Fatal(err)
	}
	if err := cl.SetProvOrchestrator("pve1"); err != nil {
		t.Fatal(err)
	}
	if cl.Conf.ProvOrchestrator != config.ConstOrchestratorProxmox || cl.Conf.ProvOrchestratorName != "pve1" {
		t.Fatalf("type %q name %q", cl.Conf.ProvOrchestrator, cl.Conf.ProvOrchestratorName)
	}
	if cl.Conf.ProxmoxAPIURL != "https://pve.example:8006" || cl.Conf.OnPremiseSSHPort != 2222 {
		t.Fatalf("keys not on the config: %q %d", cl.Conf.ProxmoxAPIURL, cl.Conf.OnPremiseSSHPort)
	}
	cl.CredentialChain().Refresh()
	if got := cl.Conf.GetDecryptedValue("proxmox-api-token"); got != token {
		t.Fatalf("token in the cache %q", got)
	}
	if o := cl.Orchestrator(); o.Name() != "pve1" || o.Type() != config.ConstOrchestratorProxmox {
		t.Fatalf("orchestrator %s/%s", o.Name(), o.Type())
	}

	if err := os.MkdirAll(filepath.Join(cl.Conf.WorkingDir, cl.Name), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.SaveConfigFile(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(cl.Conf.WorkingDir, cl.Name, cl.Name+".toml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, `prov-orchestrator = "pve1"`) {
		t.Fatalf("the block name is not saved:\n%s", text)
	}
	for _, line := range []string{`proxmox-api-url = "https://pve.example:8006"`, `onpremise-ssh-port = 2222`} {
		if !strings.Contains(text, line) {
			t.Fatalf("the copy of the block's values is not in the cluster file (%s):\n%s", line, text)
		}
	}
	if strings.Contains(text, "plain-token") {
		t.Fatalf("a block secret in clear in the cluster file (F9):\n%s", text)
	}
	// the configuration file sets proxmox-api-url (in [Default] for every cluster): the block's
	// value overrides it, and that is no change of the cluster to merge (no overwrite line)
	cl.Conf.ImmuableFlagMap["proxmox-api-url"] = "https://etc.example:8006"
	if _, err := cl.Overwrite(); err != nil {
		t.Fatal(err)
	}
	if ow, err := os.ReadFile(filepath.Join(cl.Conf.WorkingDir, cl.Name, "overwrite.toml")); err == nil && strings.Contains(string(ow), "proxmox-api-url") {
		t.Fatalf("a key of the block written as an overwrite of the configuration file (WARN0102):\n%s", ow)
	}
	delete(cl.Conf.ImmuableFlagMap, "proxmox-api-url")

	// back to a type: the keys take the cluster's own value again
	if err := cl.SetProvOrchestrator(config.ConstOrchestratorOnPremise); err != nil {
		t.Fatal(err)
	}
	if cl.Conf.ProvOrchestratorName != "" || cl.Conf.ProxmoxAPIURL != "" || cl.Conf.OnPremiseSSHPort != 22 {
		t.Fatalf("not given back: name %q url %q port %d", cl.Conf.ProvOrchestratorName, cl.Conf.ProxmoxAPIURL, cl.Conf.OnPremiseSSHPort)
	}
	if cl.Conf.GetDecryptedValue("proxmox-api-token") == token {
		t.Fatal("the block's token stayed in the cache")
	}
	if err := cl.SetProvOrchestrator("nowhere"); err == nil {
		t.Fatal("an unknown orchestrator must be refused")
	}
}

// ERR00148 (config, cluster level) is open while prov-orchestrator names neither a block nor a
// type, and not otherwise.
func TestOrchestratorUnresolvedState(t *testing.T) {
	cl, _ := newTestClusterServer(t)
	if cl.ConfigStateMachine == nil {
		cl.ConfigStateMachine = new(state.StateMachine)
		cl.ConfigStateMachine.Init()
	}
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOnPremise
	cl.CheckOrchestratorResolved()
	if cl.ConfigStateMachine.IsInState("ERR00148") {
		t.Fatal("a type is resolved")
	}
	cl.Conf.ProvOrchestrator = "gone"
	cl.CheckOrchestratorResolved()
	if !cl.ConfigStateMachine.IsInState("ERR00148") {
		t.Fatal("an unknown orchestrator must open ERR00148")
	}
}
