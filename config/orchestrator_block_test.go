// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"errors"
	"reflect"
	"slices"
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
	// [orchestrator.opensvc] of type opensvc is the type's own entry (#2657): valid
	if len(blocks) != 2 || blocks["infra1"] == nil || blocks["opensvc"] == nil {
		t.Fatalf("infra1 and the opensvc type entry are valid, got %v", blocks)
	}
	if len(errs) != 2 {
		t.Fatalf("two blocks refused (unknown type, foreign key), got %v", errs)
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
	// [orchestrator.kube] of type kube is the type's own entry (#2657): valid
	if len(errs) != 4 {
		t.Fatalf("four blocks refused, got %d: %v", len(errs), errs)
	}
}

// TestOrchestratorBlockInfrastructure (#2657): the infrastructure under the servers is the
// block's (the templates, the image, the network, the DNS zone, the host upgrade script and
// reboot timeout, on the backends that drive the hosts): a block's value overrides the cluster's,
// the cluster keeps its own servers' VMs and its rolling-upgrade switch, and a cluster without a
// block (the flat form) keeps its own values, unchanged.
func TestOrchestratorBlockInfrastructure(t *testing.T) {
	infra := []string{"prov-db-host-template", "prov-proxy-host-template", "prov-db-host-image-url",
		"prov-db-host-image-checksum", "prov-net-cni-cluster", "prov-orchestrator-cluster",
		"prov-db-host-upgrade-script", "prov-db-host-reboot-timeout"}
	for _, typ := range []string{ConstOrchestratorProxmox, ConstOrchestratorScript, ConstOrchestratorOpenStack} {
		keys := OrchestratorBlockKeys(typ)
		for _, k := range infra {
			if !slices.Contains(keys, k) {
				t.Errorf("a %s block carries %s", typ, k)
			}
		}
		for _, k := range []string{"prov-db-host-vmids", "prov-db-rolling-upgrade-host", "prov-orchestrator"} {
			if slices.Contains(keys, k) {
				t.Errorf("%s is the cluster's, not a %s block's", k, typ)
			}
		}
	}
	// the backends without hosts keep their keys: no host template on onpremise or opensvc
	if slices.Contains(OrchestratorBlockKeys(ConstOrchestratorOnPremise), "prov-db-host-template") ||
		slices.Contains(OrchestratorBlockKeys(ConstOrchestratorOpenSVC), "prov-db-host-template") {
		t.Error("a host template on a backend without hosts")
	}
	if !slices.Contains(OrchestratorBlockKeys(ConstOrchestratorOpenSVC), "prov-orchestrator-cluster") ||
		!slices.Contains(OrchestratorBlockKeys(ConstOrchestratorKubernetes), "prov-net-cni-cluster") {
		t.Error("opensvc keeps prov-orchestrator-cluster, kube prov-net-cni-cluster")
	}
	// the script contract exports the type's own keys only (its API and credentials): a key
	// shared by the host backends is not one
	for _, k := range OrchestratorOwnKeys(ConstOrchestratorProxmox) {
		if slices.Contains(infra, k) {
			t.Errorf("%s is shared by the host backends, not proxmox's own", k)
		}
	}

	blocks, errs := readBlocksFrom(t, `
[orchestrator.pve-lab]
type = "proxmox"
prov-db-host-template = "pve1/9000"
prov-net-cni-cluster = "vmbr1"
prov-orchestrator-cluster = "lab.example"
prov-db-host-reboot-timeout = 900
`)
	if len(errs) != 0 || blocks["pve-lab"] == nil {
		t.Fatalf("pve-lab: %v", errs)
	}
	own := func() *Config {
		return &Config{ProvDbHostTemplate: "pve2/9100", ProvNetCNICluster: "vmbr0", ProvOrchestratorCluster: "own.example",
			ProvDbHostRebootTimeout: 600, ProvDbHostVmids: "db1=pve1/101", ProvDbRollingUpgradeHost: true,
			ProvProxyHostTemplate: "pve2/9200", ProvDbHostImageURL: "https://images.example/own.qcow2", ProvDbHostUpgradeScript: "/own/upgrade.sh",
			DefaultFlagMap: testDefaults}
	}

	// a cluster on the block: the block's infrastructure, the cluster's own VMs and switch
	conf := own()
	conf.SetOrchestratorBlocks(blocks)
	if err := conf.ResolveOrchestrator("pve-lab"); err != nil {
		t.Fatal(err)
	}
	if conf.ProvDbHostTemplate != "pve1/9000" || conf.ProvNetCNICluster != "vmbr1" ||
		conf.ProvOrchestratorCluster != "lab.example" || conf.ProvDbHostRebootTimeout != 900 {
		t.Fatalf("the block's values: %q %q %q %d", conf.ProvDbHostTemplate, conf.ProvNetCNICluster, conf.ProvOrchestratorCluster, conf.ProvDbHostRebootTimeout)
	}
	if conf.ProvDbHostVmids != "db1=pve1/101" || !conf.ProvDbRollingUpgradeHost {
		t.Fatalf("the cluster's own: %q %v", conf.ProvDbHostVmids, conf.ProvDbRollingUpgradeHost)
	}
	// only what the block sets is the block's: the keys it leaves unset keep the cluster's own
	// value (a cluster that set them on itself before #2657 keeps working, F8) and stay the
	// cluster's to change
	for _, k := range []string{"prov-db-host-template", "prov-net-cni-cluster", "prov-orchestrator-cluster", "prov-db-host-reboot-timeout"} {
		if !conf.OrchestratorBlockOwns(k) {
			t.Errorf("%s is set by the block: the block's", k)
		}
	}
	for _, k := range []string{"prov-proxy-host-template", "prov-db-host-image-url", "prov-db-host-image-checksum", "prov-db-host-upgrade-script"} {
		if conf.OrchestratorBlockOwns(k) {
			t.Errorf("%s is left unset by the block: the cluster's", k)
		}
	}
	if conf.ProvProxyHostTemplate != "pve2/9200" || conf.ProvDbHostImageURL != "https://images.example/own.qcow2" || conf.ProvDbHostUpgradeScript != "/own/upgrade.sh" {
		t.Fatalf("an unset block key replaced the cluster's own: %q %q %q", conf.ProvProxyHostTemplate, conf.ProvDbHostImageURL, conf.ProvDbHostUpgradeScript)
	}
	if conf.OrchestratorBlockOwns("prov-db-host-vmids") || conf.OrchestratorBlockOwns("prov-db-rolling-upgrade-host") {
		t.Error("the VMs and the rolling switch stay the cluster's")
	}

	// a block key at the setting's default is not set by the block: a block created with every
	// key at its default leaves the cluster's own values
	withDefaults := map[string]interface{}{"prov-db-host-reboot-timeout": 600, "prov-db-host-image-url": "https://images.example/default.qcow2"}
	for k, v := range testDefaults {
		withDefaults[k] = v
	}
	atDefault := &Config{DefaultFlagMap: withDefaults}
	fresh := atDefault.NewOrchestratorConfig("fresh", ConstOrchestratorProxmox)
	c2 := own()
	c2.ProvDbHostRebootTimeout = 1200
	c2.DefaultFlagMap = withDefaults
	c2.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"fresh": fresh})
	if err := c2.ResolveOrchestrator("fresh"); err != nil {
		t.Fatal(err)
	}
	if c2.ProvDbHostRebootTimeout != 1200 || c2.ProvDbHostImageURL != "https://images.example/own.qcow2" || c2.ProvDbHostTemplate != "pve2/9100" ||
		c2.OrchestratorBlockOwns("prov-db-host-reboot-timeout") || c2.OrchestratorBlockOwns("prov-db-host-image-url") {
		t.Fatalf("a block at its defaults replaced the cluster's own: %d %q %q", c2.ProvDbHostRebootTimeout, c2.ProvDbHostImageURL, c2.ProvDbHostTemplate)
	}
	// the block then sets the template: from then on it is the block's
	fresh2 := fresh.Clone()
	fresh2.ProvDbHostTemplate = "pve1/9000"
	c2.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"fresh": fresh2})
	if err := c2.ResolveOrchestrator("fresh"); err != nil {
		t.Fatal(err)
	}
	if c2.ProvDbHostTemplate != "pve1/9000" || !c2.OrchestratorBlockOwns("prov-db-host-template") {
		t.Fatalf("a set block key must override: %q", c2.ProvDbHostTemplate)
	}

	// a cluster without a block: its own values, unchanged
	flat := own()
	flat.SetOrchestratorBlocks(blocks)
	if err := flat.ResolveOrchestrator(ConstOrchestratorProxmox); err != nil {
		t.Fatal(err)
	}
	if flat.ProvDbHostTemplate != "pve2/9100" || flat.ProvNetCNICluster != "vmbr0" ||
		flat.ProvOrchestratorCluster != "own.example" || flat.ProvDbHostRebootTimeout != 600 || flat.ProvOrchestratorName != "" {
		t.Fatalf("flat form changed: %q %q %q %d %q", flat.ProvDbHostTemplate, flat.ProvNetCNICluster, flat.ProvOrchestratorCluster, flat.ProvDbHostRebootTimeout, flat.ProvOrchestratorName)
	}
	for _, k := range infra {
		if flat.OrchestratorBlockOwns(k) {
			t.Errorf("flat form: %s owned", k)
		}
	}
}

// TestOrchestratorBlockSSHIdentityLegacy (#2657): the SSH identity (onpremise-ssh, the private
// key, the credential) is the cluster's. A block no longer lists, owns or locks it; a block
// written before that still holds one is read without error, keeps it encrypted (F9) when saved,
// and its value is only the default of a cluster that has none of its own: a cluster with its
// own key or credential keeps it.
func TestOrchestratorBlockSSHIdentityLegacy(t *testing.T) {
	const cred = "repman:legacy-plain-password"
	identity := []string{"onpremise-ssh", "onpremise-ssh-private-key", "onpremise-ssh-credential"}
	for _, typ := range []string{ConstOrchestratorOnPremise, ConstOrchestratorProxmox, ConstOrchestratorScript, ConstOrchestratorOpenStack} {
		for _, k := range identity {
			if slices.Contains(OrchestratorBlockKeys(typ), k) {
				t.Errorf("a %s block lists %s: it is the cluster's", typ, k)
			}
		}
		if !slices.Contains(OrchestratorBlockKeys(typ), "onpremise-ssh-port") {
			t.Errorf("a %s block keeps the SSH port of its hosts", typ)
		}
	}
	for _, k := range identity {
		if !IsOrchestratorLegacyKey(k) {
			t.Errorf("%s is a legacy key", k)
		}
	}

	key := []byte("0123456789abcdef")
	writer := &Config{DefaultFlagMap: testDefaults}
	writer.SecretKey = key
	// a block written before #2657, holding the identity
	blocks, errs := readBlocksFrom(t, `
[orchestrator.pve-lab]
type = "proxmox"
onpremise-ssh = true
onpremise-ssh-private-key = "/etc/replication-manager/lab_key"
onpremise-ssh-credential = "`+cred+`"
prov-db-host-template = "pve1/9000"
`)
	if len(errs) != 0 || blocks["pve-lab"] == nil {
		t.Fatalf("a block written before must still be read: %v", errs)
	}
	b := blocks["pve-lab"]
	if err := writer.EncryptOrchestratorBlockSecrets(b); err != nil {
		t.Fatal(err)
	}
	writer.SetOrchestratorBlocks(blocks)
	text, withheld, err := writer.OrchestratorBlocksToml()
	if err != nil || len(withheld) != 0 {
		t.Fatal(err, withheld)
	}
	if strings.Contains(text, "legacy-plain-password") || !strings.Contains(text, "onpremise-ssh-credential = \"repman:hash_") ||
		!strings.Contains(text, "onpremise-ssh-private-key") {
		t.Fatalf("the legacy identity must be kept, encrypted, until each cluster has its own:\n%s", text)
	}
	if _, ok := b.Values()["onpremise-ssh-credential"]; ok {
		t.Fatal("the API view lists a legacy key")
	}

	// a cluster without its own identity: the block's stands in, never owned
	bare := &Config{ProvOrchestrator: "pve-lab", DefaultFlagMap: testDefaults}
	bare.SecretKey = key
	bare.SetOrchestratorBlocks(blocks)
	if err := bare.ResolveOrchestrator("pve-lab"); err != nil {
		t.Fatal(err)
	}
	bare.RebuildSecrets(func(string) (interface{}, bool) { return nil, false })
	if !bare.OnPremiseSSH || bare.OnPremiseSSHPrivateKey != "/etc/replication-manager/lab_key" || bare.GetDecryptedValue("onpremise-ssh-credential") != cred {
		t.Fatalf("the block's identity is the default of a cluster without one: %v %q", bare.OnPremiseSSH, bare.OnPremiseSSHPrivateKey)
	}
	for _, k := range identity {
		if bare.OrchestratorBlockOwns(k) {
			t.Errorf("%s owned by the block: the cluster must be able to set its own", k)
		}
	}

	// a cluster with its own key and credential: they stay
	own := &Config{ProvOrchestrator: "pve-lab", OnPremiseSSHPrivateKey: "/var/lib/replication-manager/c/.ssh/onpremise_ssh_key", DefaultFlagMap: testDefaults}
	own.SecretKey = key
	own.SetOrchestratorBlocks(blocks)
	if err := own.ResolveOrchestrator("pve-lab"); err != nil {
		t.Fatal(err)
	}
	own.RebuildSecrets(func(k string) (interface{}, bool) {
		if k == "onpremise-ssh-credential" {
			return "repman:own-password", true
		}
		return nil, false
	})
	if own.OnPremiseSSHPrivateKey != "/var/lib/replication-manager/c/.ssh/onpremise_ssh_key" || own.GetDecryptedValue("onpremise-ssh-credential") != "repman:own-password" {
		t.Fatalf("the cluster's own identity replaced: %q", own.OnPremiseSSHPrivateKey)
	}

	// a block created before #2657 took the identity at the setting's default ("root:"): that is
	// no identity of its own: never written again, never used, never listed
	_, set := RedactedOrchestratorBlock(b)
	if slices.Contains(set, "onpremise-ssh-credential") {
		t.Errorf("the view lists a legacy secret: %v", set)
	}
	atDefault := &Config{DefaultFlagMap: map[string]interface{}{"onpremise-ssh-credential": "root:"}}
	dflt := atDefault.NewOrchestratorConfig("old", ConstOrchestratorProxmox)
	dflt.OnPremiseSSHCredential = "root:"
	atDefault.SetOrchestratorBlocks(map[string]*OrchestratorConfig{"old": dflt})
	if text, _, _ := atDefault.OrchestratorBlocksToml(); strings.Contains(text, "onpremise-ssh-credential") {
		t.Fatalf("a legacy key at its default written again:\n%s", text)
	}
	viaDefault := &Config{ProvOrchestrator: "old", DefaultFlagMap: atDefault.DefaultFlagMap}
	viaDefault.SetOrchestratorBlocks(atDefault.OrchestratorBlocks())
	if err := viaDefault.ResolveOrchestrator("old"); err != nil {
		t.Fatal(err)
	}
	viaDefault.RebuildSecrets(func(string) (interface{}, bool) { return nil, false })
	if viaDefault.GetDecryptedValue("onpremise-ssh-credential") != "" {
		t.Fatal("a legacy key at its default used as a cluster's identity")
	}

	// leaving the block gives the defaulted keys back
	if err := bare.ResolveOrchestrator(ConstOrchestratorProxmox); err != nil {
		t.Fatal(err)
	}
	bare.RebuildSecrets(func(string) (interface{}, bool) { return nil, false })
	if bare.OnPremiseSSH || bare.OnPremiseSSHPrivateKey != "" || bare.GetDecryptedValue("onpremise-ssh-credential") != "" {
		t.Fatalf("the block's identity stayed after leaving it: %v %q", bare.OnPremiseSSH, bare.OnPremiseSSHPrivateKey)
	}
}
