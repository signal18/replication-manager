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
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/utils/crypto"
	"github.com/signal18/replication-manager/utils/state"
)

// newNoKeyCluster is a cluster loaded with secrets in clear (an older save wrote them so) on an
// instance with no encryption key: the key file it names does not exist.
func newNoKeyCluster(t *testing.T, dynamic map[string]interface{}) *Cluster {
	t.Helper()
	cl := newSecretURLTestCluster(t, dynamic)
	cl.Conf.SecretKey = nil
	cl.Conf.MonitoringKeyPath = filepath.Join(t.TempDir(), "no.key")
	cl.ConfigStateMachine = new(state.StateMachine)
	cl.ConfigStateMachine.Init()
	return cl
}

// giveKey writes a key file and points the cluster at it: the key can be read from now on.
func giveKey(t *testing.T, cl *Cluster) {
	t.Helper()
	key, err := crypto.Keygen()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "test.key")
	if err := crypto.WriteKey(key, path, false); err != nil {
		t.Fatal(err)
	}
	cl.Conf.MonitoringKeyPath = path
}

func withheldState(cl *Cluster) (state.State, bool) {
	for _, s := range cl.ConfigStateMachine.GetOpenStates() {
		if s.ErrKey == "ERR00151" {
			return s, true
		}
	}
	return state.State{}, false
}

var noKeySecrets = map[string]interface{}{
	"proxmox-api-token":           "user@pve!tok=MARKERPVE",
	"alert-alertmanager-password": "MARKERAM",
	"cloud18-domain-secret":       "MARKERDOMAIN",
}

// Without a key, the cluster's saved config leaves out the secrets it holds in clear (loaded from
// a file an older save wrote): no clear value, no empty line that would blank them at the next
// start, no event (neither the value nor an unset a peer would replay). ERR00151 names them in the
// config domain, never their value; they stay in memory. With the key back, the next save writes
// them encrypted and the state closes.
func TestSaveConfigFileWithholdsSecretsWithoutKey(t *testing.T) {
	cl := newNoKeyCluster(t, noKeySecrets)
	path := filepath.Join(cl.Conf.WorkingDir, cl.Name, cl.Name+".toml")
	old := "[saved-" + cl.Name + "]\ntitle = \"" + cl.Name + "\" \n" +
		"alert-alertmanager-password = \"MARKERAM\"\ncloud18-domain-secret = \"MARKERDOMAIN\"\nproxmox-api-token = \"user@pve!tok=MARKERPVE\"\n"
	if err := os.WriteFile(path, []byte(old), 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.SaveConfigFile(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for k := range noKeySecrets {
		if strings.Contains(string(data), k) {
			t.Errorf("%s written without a key:\n%s", k, data)
		}
	}
	if strings.Contains(string(data), "MARKER") {
		t.Fatalf("a secret in clear in the saved file:\n%s", data)
	}
	events, _ := os.ReadFile(EventLogPath(cl.Conf.WorkingDir, cl.Conf.ArbitrationSasUniqueId))
	for k := range noKeySecrets {
		if strings.Contains(string(events), k) {
			t.Errorf("an event for the withheld %s:\n%s", k, events)
		}
	}

	cl.CheckSecretsWithheld()
	st, open := withheldState(cl)
	if !open || st.ErrType != config.LvlErr {
		t.Fatalf("ERR00151 not raised as an error: %+v", cl.ConfigStateMachine.GetOpenStates())
	}
	for k := range noKeySecrets {
		if !strings.Contains(st.ErrDesc, k) {
			t.Errorf("ERR00151 does not name %s: %s", k, st.ErrDesc)
		}
	}
	if strings.Contains(st.ErrDesc, "MARKER") {
		t.Fatalf("ERR00151 carries a value: %s", st.ErrDesc)
	}
	if v := cl.Conf.GetDecryptedValue("proxmox-api-token"); v != "user@pve!tok=MARKERPVE" {
		t.Fatalf("the value left memory: %q", v)
	}

	giveKey(t, cl)
	if _, err := cl.SaveConfigFile(); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), "MARKER") {
		t.Fatalf("a secret in clear once the key is back:\n%s", data)
	}
	for k := range noKeySecrets {
		if !strings.Contains(string(data), k+" = \"hash_") {
			t.Errorf("%s not written encrypted once the key is back:\n%s", k, data)
		}
	}
	cl.ConfigStateMachine.ClearState()
	cl.CheckSecretsWithheld()
	if _, open := withheldState(cl); open {
		t.Fatal("ERR00151 still raised once every secret is written")
	}
}

// A ciphertext the instance cannot decrypt (no key, or another key) is never dropped: the save
// writes it as it is, and it is not reported as left out.
func TestSaveConfigFileKeepsCiphertextWithoutKey(t *testing.T) {
	cipher := "hash_" + strings.Repeat("ab", 20)
	cl := newNoKeyCluster(t, map[string]interface{}{"cloud18-domain-secret": cipher})
	cl.CredentialChain().Refresh() // loaded without a key: the value is the ciphertext as read
	if _, err := cl.SaveConfigFile(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(cl.Conf.WorkingDir, cl.Name, cl.Name+".toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `cloud18-domain-secret = "`+cipher+`"`) || cl.secretsWithheld.Has("cloud18-domain-secret") {
		t.Fatalf("a ciphertext dropped or reported without a key (withheld %v):\n%s", cl.secretsWithheld.Keys(), data)
	}
}

// The copy of the configuration files' secrets (immutable.toml, in the config repo) and the local
// cache.toml never hold a secret in clear: without a key the secret is left out and named; the
// files are written again at each save while one is left out.
func TestImmutableAndCacheWithholdSecretsWithoutKey(t *testing.T) {
	cl := newNoKeyCluster(t, map[string]interface{}{})
	cl.Conf.ImmuableFlagMap["mail-smtp-password"] = "MARKERETC"
	cl.Conf.ImmuableFlagMap["db-servers-hosts"] = "db1:3306"
	cl.CredentialChain().Refresh()
	if _, err := cl.SaveImmutableConfig(); err != nil {
		t.Fatal(err)
	}
	if err := cl.SaveCacheConfig(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"immutable.toml", "cache.toml"} {
		data, err := os.ReadFile(filepath.Join(cl.Conf.WorkingDir, cl.Name, f))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "MARKER") || strings.Contains(string(data), "mail-smtp-password") {
			t.Fatalf("%s holds the secret without a key:\n%s", f, data)
		}
	}
	if !cl.secretsWithheld.In("immutable.toml") || !cl.secretsWithheld.In("cache.toml") || !cl.secretsWithheld.Has("mail-smtp-password") {
		t.Fatalf("withheld %v", cl.secretsWithheld.Keys())
	}
	data, _ := os.ReadFile(filepath.Join(cl.Conf.WorkingDir, cl.Name, "immutable.toml"))
	if !strings.Contains(string(data), `db-servers-hosts = "db1:3306"`) {
		t.Fatalf("a plain setting left out:\n%s", data)
	}

	giveKey(t, cl)
	if _, err := cl.SaveImmutableConfig(); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(filepath.Join(cl.Conf.WorkingDir, cl.Name, "immutable.toml"))
	if !strings.Contains(string(data), `mail-smtp-password = "hash_`) || cl.secretsWithheld.In("immutable.toml") {
		t.Fatalf("not written encrypted once the key is back:\n%s", data)
	}
}

// A versioned credential's starting value is never written in clear either (#2227 rule 1): without
// a key it is left out and named.
func TestStartingValueWithheldWithoutKey(t *testing.T) {
	cl := newNoKeyCluster(t, map[string]interface{}{})
	if v, ok := cl.startingValueEncrypted("repl:MARKERREPL"); ok || v != "" {
		t.Fatalf("a clear starting value without a key: (%q, %v)", v, ok)
	}
	if v, ok := cl.startingValueEncrypted("repl:hash_00ff"); !ok || v != "repl:hash_00ff" {
		t.Fatalf("an encrypted starting value: (%q, %v)", v, ok)
	}
	giveKey(t, cl)
	if v, ok := cl.startingValueEncrypted("repl:MARKERREPL"); !ok || !config.IsEncryptedSecretValue(v) || strings.Contains(v, "MARKER") {
		t.Fatalf("with the key back: (%q, %v)", v, ok)
	}
}

// The event provenance kept on disk (event-log-state.json) drops a secret's value in clear, kept
// from before the change was refused; a ciphertext and an unset are kept.
func TestEventProvenanceExportDropsClearSecrets(t *testing.T) {
	cl := newNoKeyCluster(t, map[string]interface{}{})
	now := time.Now()
	cl.RecordEventProvenance("proxmox-api-token", "user@pve!tok=MARKERPVE", now, 1)
	cl.RecordEventProvenance("alert-alertmanager-password", "hash_00ff", now, 1)
	cl.RecordEventProvenance("cloud18-domain-secret", "", now, 1)
	cl.RecordEventProvenance("db-servers-hosts", "db1:3306", now, 1)
	out := cl.ExportEventProvenance()
	if _, kept := out["proxmox-api-token"]; kept {
		t.Fatalf("a clear secret exported: %+v", out)
	}
	for _, k := range []string{"alert-alertmanager-password", "cloud18-domain-secret", "db-servers-hosts"} {
		if _, kept := out[k]; !kept {
			t.Errorf("%s dropped", k)
		}
	}
}

// A restic password change never touches the repository when the new password cannot be stored
// (no key): the refusal comes first, the repository keeps the password the config holds.
func TestResticPasswordChangeRefusedBeforeTheRepository(t *testing.T) {
	cl := newNoKeyCluster(t, map[string]interface{}{})
	cl.Conf.BackupRestic = true
	err := cl.ChangeResticRepoPassword("MARKERNEW")
	if !errors.Is(err, credstore.ErrNoEncryptionKeyConfig) {
		t.Fatalf("restic password change without a key: %v, want the refusal", err)
	}
	if strings.Contains(err.Error(), "MARKER") {
		t.Fatalf("the refusal carries the value: %v", err)
	}
}
