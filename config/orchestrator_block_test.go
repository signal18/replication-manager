// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

var testDefaults = map[string]interface{}{"opensvc-host": "", "opensvc-v3-provision-delay": 30,
	"opensvc-use-collector-api": false, "onpremise-ssh-port": 22, "prov-orchestrator-script-timeout": 600}

func readBlocksFrom(t *testing.T, text string) (map[string]*OrchestratorConfig, []error) {
	t.Helper()
	v := viper.New()
	v.SetConfigType("toml")
	if err := v.ReadConfig(strings.NewReader(text)); err != nil {
		t.Fatalf("toml: %v", err)
	}
	return (&Config{DefaultFlagMap: testDefaults}).ReadOrchestratorBlocks(v, false)
}

// TestOrchestratorConfigTwins: every setting of OrchestratorConfig with a flat twin in Config
// has its name, its kind and the same tags, secret:"true" included: a secret is declared once
// and handled from the tag (secret_tags.go), never from a hand list.
func TestOrchestratorConfigTwins(t *testing.T) {
	ct := reflect.TypeOf(Config{})
	ot := reflect.TypeOf(OrchestratorConfig{})
	twins := 0
	for _, f := range orchestratorFields {
		of := ot.Field(f.index)
		if f.twin < 0 {
			if !strings.HasPrefix(f.key, "openstack-") {
				t.Errorf("%s has no flat twin in Config", f.key)
			}
			continue
		}
		twins++
		cf := ct.Field(f.twin)
		if cf.Name != of.Name || cf.Type != of.Type {
			t.Errorf("%s: %s %s, twin %s %s", f.key, of.Name, of.Type, cf.Name, cf.Type)
		}
		for _, tag := range []string{"mapstructure", "toml", "json", "secret"} {
			if cf.Tag.Get(tag) != of.Tag.Get(tag) {
				t.Errorf("%s: tag %s %q, twin %q", f.key, tag, of.Tag.Get(tag), cf.Tag.Get(tag))
			}
		}
		for _, typ := range f.types {
			if !IsOrchestratorType(typ) {
				t.Errorf("%s: unknown type %s in its orchestrator tag", f.key, typ)
			}
		}
	}
	if twins < 40 {
		t.Fatalf("only %d twins", twins)
	}
	// the secrets come from the tags
	want := map[string]bool{"opensvc-p12-secret": true, "onpremise-ssh-credential": true, "proxmox-api-token": true,
		"openstack-application-credential": true, "openstack-credential": true}
	for _, k := range SecretFieldKeys(ot) {
		if !want[k] {
			t.Errorf("unexpected secret %s", k)
		}
		delete(want, k)
	}
	if len(want) != 0 {
		t.Errorf("secrets not tagged: %v", want)
	}
}

// TestOrchestratorNamedResolution: a block name, a type, an unknown value, a name equal to a
// type (design 3.2 and 3.4).
func TestOrchestratorNamedResolution(t *testing.T) {
	blocks, errs := readBlocksFrom(t, `
[orchestrator.infra1]
type = "opensvc"
opensvc-host = "collector.example:1215"
opensvc-v3-provision-delay = 7
opensvc-use-collector-api = true

[orchestrator.opensvc]
type = "opensvc"

[orchestrator.bad]
type = "nope"

[orchestrator.wrongkey]
type = "kube"
opensvc-host = "x"
`)
	if len(blocks) != 1 || blocks["infra1"] == nil {
		t.Fatalf("only infra1 is valid, got %v", blocks)
	}
	if len(errs) != 3 {
		t.Fatalf("three blocks refused (type name, unknown type, foreign key), got %v", errs)
	}

	conf := &Config{ProvOrchestrator: "infra1", ProvHost: "own:1215", ProvOpensvcV3ProvisionDelay: 30, DefaultFlagMap: testDefaults}
	conf.SetOrchestratorBlocks(blocks)
	if err := conf.ResolveOrchestrator(conf.ProvOrchestrator); err != nil {
		t.Fatal(err)
	}
	if conf.ProvOrchestrator != ConstOrchestratorOpenSVC || conf.ProvOrchestratorName != "infra1" {
		t.Fatalf("type %q name %q", conf.ProvOrchestrator, conf.ProvOrchestratorName)
	}
	if conf.ProvHost != "collector.example:1215" || conf.ProvOpensvcV3ProvisionDelay != 7 || !conf.ProvOpensvcUseCollectorAPI {
		t.Fatalf("block keys not copied: %q %d %v", conf.ProvHost, conf.ProvOpensvcV3ProvisionDelay, conf.ProvOpensvcUseCollectorAPI)
	}
	if !conf.OrchestratorBlockOwns("opensvc-host") || !conf.OrchestratorBlockOwns("opensvc-user") || conf.OrchestratorBlockOwns("kube-config") {
		t.Fatal("the block owns the keys of its type, and only those")
	}
	if conf.ConfiguredOrchestrator() != "infra1" {
		t.Fatalf("configured %q", conf.ConfiguredOrchestrator())
	}

	// unknown: refused, nothing changes
	if err := conf.ResolveOrchestrator("nowhere"); err == nil {
		t.Fatal("an unknown orchestrator must be refused")
	}
	if conf.ProvOrchestratorName != "infra1" {
		t.Fatal("a refused value changes nothing")
	}

	// back to a type: the block's keys take their own value again (default here)
	if err := conf.ResolveOrchestrator(ConstOrchestratorOnPremise); err != nil {
		t.Fatal(err)
	}
	if conf.ProvOrchestrator != ConstOrchestratorOnPremise || conf.ProvOrchestratorName != "" {
		t.Fatalf("type %q name %q", conf.ProvOrchestrator, conf.ProvOrchestratorName)
	}
	if conf.ProvHost != "" || conf.ProvOpensvcV3ProvisionDelay != 30 || conf.ProvOpensvcUseCollectorAPI {
		t.Fatalf("keys not given back: %q %d %v", conf.ProvHost, conf.ProvOpensvcV3ProvisionDelay, conf.ProvOpensvcUseCollectorAPI)
	}
	if conf.OrchestratorBlockOwns("opensvc-host") {
		t.Fatal("no block, no owned key")
	}
}

// TestOrchestratorBlockSecretsEncrypted: a block's secret is held, rendered and saved only
// encrypted with the local key (F9), never returned by the API view (F10), and reaches the
// cluster's secret cache decrypted.
func TestOrchestratorBlockSecretsEncrypted(t *testing.T) {
	const token = "root@pam!repman=0f1e2d3c-plain-token"
	const appCred = "appcred-id:appcred-plain-secret"
	conf := &Config{}
	conf.SecretKey = []byte("0123456789abcdef")
	conf.DefaultFlagMap = testDefaults
	b := conf.NewOrchestratorConfig("pve", ConstOrchestratorProxmox)
	if err := ApplyOrchestratorSettings(b, map[string]string{"proxmox-api-url": "https://pve.example:8006", "proxmox-api-token": token}); err != nil {
		t.Fatal(err)
	}
	os := conf.NewOrchestratorConfig("osk", ConstOrchestratorOpenStack)
	if err := ApplyOrchestratorSettings(os, map[string]string{"openstack-auth-url": "https://keystone.example/v3", "openstack-application-credential": appCred}); err != nil {
		t.Fatal(err)
	}
	for _, x := range []*OrchestratorConfig{b, os} {
		if err := ValidateOrchestratorBlock(x); err != nil {
			t.Fatal(err)
		}
		if err := conf.EncryptOrchestratorBlockSecrets(x); err != nil {
			t.Fatal(err)
		}
	}
	// a user:password value keeps its user readable, its password encrypted (the flat form)
	if !strings.HasPrefix(b.ProxmoxAPIToken, "hash_") || !strings.HasPrefix(os.OpenStackApplicationCredential, "appcred-id:hash_") {
		t.Fatal("secrets must be held encrypted")
	}
	// a masked value from a view keeps the secret
	if err := ApplyOrchestratorSettings(b, map[string]string{"proxmox-api-token": secretMask}); err != nil || !strings.HasPrefix(b.ProxmoxAPIToken, "hash_") {
		t.Fatal("a masked secret must keep the one held")
	}
	conf.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"pve": b, "osk": os})

	text, withheld, err := conf.OrchestratorBlocksToml()
	if err != nil || len(withheld) != 0 {
		t.Fatal(err, withheld)
	}
	if strings.Contains(text, "plain-token") || strings.Contains(text, "plain-secret") {
		t.Fatalf("a secret in clear in the saved text:\n%s", text)
	}
	if !strings.Contains(text, "[orchestrator.pve]") || !strings.Contains(text, "proxmox-api-token = \"hash_") {
		t.Fatalf("unexpected text:\n%s", text)
	}

	// read back: the same blocks, the secrets decrypted only on demand
	back, errs := readBlocksFrom(t, "[saved-default]\ntitle = \"default\"\n"+text)
	if len(errs) != 0 || len(back) != 2 {
		t.Fatalf("read back %v %v", back, errs)
	}
	if got := conf.OrchestratorBlockValue(back["pve"], "proxmox-api-token"); got != token {
		t.Fatalf("decrypted token %q", got)
	}
	if got := conf.OrchestratorBlockValue(back["osk"], "openstack-application-credential"); got != appCred {
		t.Fatalf("decrypted credential %q", got)
	}
	if got := conf.OrchestratorBlockValue(back["osk"], "openstack-security-groups"); got != "none" {
		t.Fatalf("default security groups %q", got)
	}

	// the API view: no secret, only its name
	view, set := RedactedOrchestratorBlock(back["pve"])
	if view.ProxmoxAPIToken != secretMask || len(set) != 1 || set[0] != "proxmox-api-token" || strings.Contains(view.Values()["proxmox-api-token"], "hash_") {
		t.Fatalf("view %v set %v", view.Values(), set)
	}

	// a cluster on the block: the token in its secret cache, decrypted
	cl := &Config{ProvOrchestrator: "pve"}
	cl.SecretKey = conf.SecretKey
	cl.SetOrchestratorBlocks(conf.OrchestratorBlocks())
	if err := cl.ResolveOrchestrator(cl.ProvOrchestrator); err != nil {
		t.Fatal(err)
	}
	cl.RebuildSecrets(func(string) (interface{}, bool) { return nil, false })
	if got := cl.GetDecryptedValue("proxmox-api-token"); got != token {
		t.Fatalf("cluster secret %q", got)
	}
	if cl.ProvOrchestrator != ConstOrchestratorProxmox || cl.ProxmoxAPIURL != "https://pve.example:8006" {
		t.Fatalf("type %q url %q", cl.ProvOrchestrator, cl.ProxmoxAPIURL)
	}

	// an immutable block (a configuration file) is never written
	b2 := b.Clone()
	b2.Immutable = true
	conf.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"pve": b2})
	if text, _, _ := conf.OrchestratorBlocksToml(); text != "" {
		t.Fatalf("an immutable block written:\n%s", text)
	}
}

// TestOrchestratorBlockSecretsNoKey: without the local key a block's secret is never written in
// clear (F9): the change is refused (ErrOrchestratorSecretNoKey), and a secret held in clear in
// memory (a file written before) is left out of the saved text, named in withheld.
func TestOrchestratorBlockSecretsNoKey(t *testing.T) {
	const token = "root@pam!repman=nokey-plain-token"
	conf := &Config{DefaultFlagMap: testDefaults} // no SecretKey, no key file (monitoring-key-path empty)
	b := conf.NewOrchestratorConfig("pve", ConstOrchestratorProxmox)
	if err := ApplyOrchestratorSettings(b, map[string]string{"proxmox-api-url": "https://pve.example:8006", "proxmox-api-token": token}); err != nil {
		t.Fatal(err)
	}
	err := conf.EncryptOrchestratorBlockSecrets(b)
	if !errors.Is(err, ErrOrchestratorSecretNoKey) {
		t.Fatalf("no key must refuse, got %v", err)
	}
	if strings.Contains(err.Error(), "plain-token") || !strings.Contains(err.Error(), "proxmox-api-token") {
		t.Fatalf("the error names the key, never the value: %v", err)
	}
	conf.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"pve": b})
	text, withheld, err := conf.OrchestratorBlocksToml()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "plain-token") {
		t.Fatalf("a secret in clear in the saved text:\n%s", text)
	}
	if len(withheld) != 1 || withheld[0] != "pve.proxmox-api-token" {
		t.Fatalf("withheld %v", withheld)
	}
	if !strings.Contains(text, "[orchestrator.pve]") || !strings.Contains(text, `proxmox-api-token = ""`) || !strings.Contains(text, "pve.example") {
		t.Fatalf("the block is saved without its secret:\n%s", text)
	}
	if b.ProxmoxAPIToken != token {
		t.Fatal("the block in memory keeps its secret for the backend")
	}
	// a user name with an empty password holds no secret: never refused
	op := conf.NewOrchestratorConfig("op", ConstOrchestratorOnPremise)
	if err := ApplyOrchestratorSettings(op, map[string]string{"onpremise-ssh-credential": "root:"}); err != nil {
		t.Fatal(err)
	}
	if err := conf.EncryptOrchestratorBlockSecrets(op); err != nil {
		t.Fatalf("an empty password refused: %v", err)
	}
	// a ciphertext (from a peer, or saved before) is kept as it is without a key
	op.OnPremiseSSHCredential = "root:hash_00ff"
	if err := conf.EncryptOrchestratorBlockSecrets(op); err != nil || op.OnPremiseSSHCredential != "root:hash_00ff" {
		t.Fatalf("a ciphertext changed or refused: %v %q", err, op.OnPremiseSSHCredential)
	}
}

// TestIsEncryptedSecretValue: the forms a stored secret takes, and those still holding a clear part.
func TestIsEncryptedSecretValue(t *testing.T) {
	for v, want := range map[string]bool{
		"": true, "hash_ab": true, "root:hash_ab": true, "root:": true, "a:hash_1,b:hash_2": true,
		"plain": false, "root:plain": false, "a:hash_1,b:plain": false, "xhash_ab": false, "root:xhash_": false,
		"a,b": false, "user:pa:ss": false, "user:hash_1:x": true,
	} {
		if got := IsEncryptedSecretValue(v); got != want {
			t.Errorf("IsEncryptedSecretValue(%q) = %v, want %v", v, got, want)
		}
	}
	// with a key, what EncryptSecretValue writes is recognised and reads back the same, a
	// password holding a colon or a list included
	conf := &Config{}
	conf.SecretKey = []byte("0123456789abcdef")
	for _, v := range []string{"user:pa:ss", "a:x,b:y", "root@pam!t=v", "id:sec,ret"} {
		enc := conf.EncryptSecretValue(v)
		if !IsEncryptedSecretValue(enc) || strings.Contains(enc, "pa:ss") || strings.Contains(enc, "=v") {
			t.Errorf("%q encrypted as %q", v, enc)
		}
		if got := conf.DecryptSecretValue("k", enc); got != v {
			t.Errorf("%q read back as %q", v, got)
		}
	}
}

func TestValidateOrchestratorBlock(t *testing.T) {
	_, errs := readBlocksFrom(t, `
[orchestrator.lab]
type = "script"
prov-orchestrator-script = "/usr/local/bin/x"
prov-orchestrator-script-timeout = 60

[orchestrator.noscript]
type = "script"

[orchestrator.badint]
type = "script"
prov-orchestrator-script = "/x"
prov-orchestrator-script-timeout = "abc"

[orchestrator.default]
type = "onpremise"

[orchestrator.kube]
type = "kube"

[orchestrator.pvescript]
type = "proxmox"
prov-orchestrator-script = "/x"

[orchestrator.osk]
type = "openstack"
openstack-api-insecure = true
onpremise-ssh-port = 22
`)
	if len(errs) != 5 {
		t.Fatalf("five blocks refused, got %d: %v", len(errs), errs)
	}
}
