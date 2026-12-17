// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/spf13/viper"
)

// TestOrchestratorBlockSavedEncrypted: the global save writes a block set at runtime into
// default.toml as a top-level [orchestrator.<name>] table with its secret encrypted with the
// local key, never in clear (F9: default.toml goes to the config repo); the file reads back
// to the same block; a block of a configuration file is not written.
func TestOrchestratorBlockSavedEncrypted(t *testing.T) {
	const token = "root@pam!repman=plain-token-value"
	repman := &ReplicationManager{Conf: &config.Config{WorkingDir: t.TempDir()}}
	repman.SetDefaultFlags(viper.New())
	repman.Conf.SecretKey = []byte("0123456789abcdef")

	spec := OrchestratorSpec{Type: config.ConstOrchestratorProxmox, Keys: map[string]string{
		"proxmox-api-url": "https://pve.example:8006", "proxmox-api-token": token}}
	if _, err := repman.putOrchestrator("pve", spec); err != nil {
		t.Fatal(err)
	}
	etc := repman.orchestratorDefaults().NewOrchestratorConfig("frometc", config.ConstOrchestratorOnPremise)
	etc.Immutable = true
	blocks := repman.Conf.OrchestratorBlocks()
	next := map[string]*config.OrchestratorConfig{"pve": blocks["pve"], "frometc": etc}
	repman.Conf.SetOrchestratorBlocks(next)

	if _, err := repman.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(repman.Conf.WorkingDir, "default.toml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "plain-token-value") {
		t.Fatalf("the token in clear in default.toml:\n%s", text)
	}
	if !strings.Contains(text, "[orchestrator.pve]") || !strings.Contains(text, `proxmox-api-token = "hash_`) {
		t.Fatalf("block not saved encrypted:\n%s", text)
	}
	if strings.Contains(text, "frometc") {
		t.Fatalf("a block of a configuration file was written:\n%s", text)
	}

	v := viper.New()
	v.SetConfigType("toml")
	if err := v.ReadConfig(strings.NewReader(text)); err != nil {
		t.Fatalf("default.toml does not parse: %v\n%s", err, text)
	}
	back, errs := repman.orchestratorDefaults().ReadOrchestratorBlocks(v, false)
	if len(errs) != 0 || back["pve"] == nil {
		t.Fatalf("read back %v %v", back, errs)
	}
	if got := repman.Conf.OrchestratorBlockValue(back["pve"], "proxmox-api-token"); got != token {
		t.Fatalf("token read back %q", got)
	}

	// the API view never carries the secret
	view := repman.orchestratorView(blocks["pve"])
	if view.Keys["proxmox-api-token"] != "*****" || len(view.SecretsSet) != 1 {
		t.Fatalf("view %+v", view)
	}
	// a block of a configuration file is not changed nor removed through the API
	repman.Conf.SetOrchestratorBlocks(next)
	if _, err := repman.putOrchestrator("frometc", OrchestratorSpec{Keys: map[string]string{"onpremise-ssh-port": "2222"}}); err == nil {
		t.Fatal("an immutable block changed")
	}
	if err := repman.deleteOrchestrator("frometc"); err == nil {
		t.Fatal("an immutable block removed")
	}
	if err := repman.deleteOrchestrator("pve"); err != nil {
		t.Fatal(err)
	}
}

// TestOrchestratorBlockNoKeyRefused: without the local key a block carrying a secret is refused
// through the API path (putOrchestrator, also the peer replay) and nothing reaches default.toml
// in clear; a ciphertext from a peer is accepted without the key (it is stored as it came).
func TestOrchestratorBlockNoKeyRefused(t *testing.T) {
	const token = "root@pam!repman=nokey-plain-token-value"
	repman := &ReplicationManager{Conf: &config.Config{WorkingDir: t.TempDir()}} // no key, no key file
	repman.SetDefaultFlags(viper.New())

	spec := OrchestratorSpec{Type: config.ConstOrchestratorProxmox, Keys: map[string]string{
		"proxmox-api-url": "https://pve.example:8006", "proxmox-api-token": token}}
	_, err := repman.putOrchestrator("pve", spec)
	if !errors.Is(err, config.ErrOrchestratorSecretNoKey) {
		t.Fatalf("a secret without a key must be refused, got %v", err)
	}
	if strings.Contains(err.Error(), "plain-token") {
		t.Fatalf("the refusal carries the value: %v", err)
	}
	if len(repman.Conf.OrchestratorBlocks()) != 0 {
		t.Fatal("a refused block was installed")
	}
	// a block without a secret is accepted
	if _, err := repman.putOrchestrator("pve", OrchestratorSpec{Type: config.ConstOrchestratorProxmox,
		Keys: map[string]string{"proxmox-api-url": "https://pve.example:8006"}}); err != nil {
		t.Fatal(err)
	}
	// a ciphertext (a peer's event) is kept as it came
	if _, err := repman.putOrchestrator("pve", OrchestratorSpec{Keys: map[string]string{"proxmox-api-token": "hash_00ff"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := repman.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(repman.Conf.WorkingDir, "default.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "plain-token") || !strings.Contains(string(raw), `proxmox-api-token = "hash_00ff"`) {
		t.Fatalf("default.toml:\n%s", raw)
	}
}
