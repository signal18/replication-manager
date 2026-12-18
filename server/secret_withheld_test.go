// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/crypto"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/spf13/viper"
)

func openGlobalState(repman *ReplicationManager, code string) (state.State, bool) {
	for _, s := range repman.StateMachine.GetOpenStates() {
		if s.ErrKey == code {
			return s, true
		}
	}
	return state.State{}, false
}

// Without a key the instance's saved config (default.toml, in the config repo) leaves out a secret
// it holds in clear, and GERR006 names it, never its value. GERR007 is raised while the key file
// is there and cannot be read, not when there is no file at all. Once the key can be read the next
// save writes the secret encrypted and both states close.
func TestGlobalSaveWithholdsSecretsWithoutKey(t *testing.T) {
	repman := &ReplicationManager{Conf: &config.Config{WorkingDir: t.TempDir()}}
	repman.SetDefaultFlags(viper.New())
	repman.Conf.SecretKey = nil
	repman.Conf.MonitoringKeyPath = filepath.Join(t.TempDir(), "no.key")
	repman.Conf.SetDynamicFlag("mail-smtp-password", "MARKERGLOBAL")
	repman.Conf.DecryptSecretsFromConfig()
	repman.InitAlertStateMachine()

	if _, err := repman.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repman.Conf.WorkingDir, "default.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "MARKER") || strings.Contains(string(data), "mail-smtp-password") {
		t.Fatalf("default.toml holds the secret without a key:\n%s", data)
	}
	repman.ProduceEncryptionStates()
	st, open := openGlobalState(repman, "GERR006")
	if !open || st.ErrType != config.LvlErr || !strings.Contains(st.ErrDesc, "mail-smtp-password") || strings.Contains(st.ErrDesc, "MARKER") {
		t.Fatalf("GERR006: %+v (open %v)", st, open)
	}
	if _, open := openGlobalState(repman, "GERR007"); open {
		t.Fatal("GERR007 with no key file at all")
	}

	// a key file that is there and cannot be read (as root, below a regular file)
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	repman.Conf.MonitoringKeyPath = filepath.Join(notDir, ".replication-manager.key")
	repman.StateMachine.ClearState()
	repman.ProduceEncryptionStates()
	st, open = openGlobalState(repman, "GERR007")
	if !open || st.ErrType != config.LvlErr || !strings.Contains(st.ErrDesc, repman.Conf.MonitoringKeyPath) || !strings.Contains(st.ErrDesc, "secrets will not be saved") {
		t.Fatalf("GERR007: %+v (open %v)", st, open)
	}

	// the key can be read: the next save writes the secret encrypted, the states close
	key, err := crypto.Keygen()
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "test.key")
	if err := crypto.WriteKey(key, keyPath, false); err != nil {
		t.Fatal(err)
	}
	repman.Conf.MonitoringKeyPath = keyPath
	if _, err := repman.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), "MARKER") || !strings.Contains(string(data), `mail-smtp-password = "hash_`) {
		t.Fatalf("not written encrypted once the key is back:\n%s", data)
	}
	repman.StateMachine.ClearState()
	repman.ProduceEncryptionStates()
	for _, code := range []string{"GERR006", "GERR007"} {
		if _, open := openGlobalState(repman, code); open {
			t.Errorf("%s still raised once the key is read", code)
		}
	}
}

// Every setting tagged secret is logged without its value when it is changed through the API, or
// replayed from a peer's event log (F10), whatever the hand list of GetApiChangeLogFormat holds.
func TestGetApiChangeLogFormatMasksEverySecret(t *testing.T) {
	for _, k := range config.SecretKeys {
		format, args := GetApiChangeLogFormat(k, "MARKERVALUE")
		if line := fmt.Sprintf(format, args...); strings.Contains(line, "MARKERVALUE") || !strings.Contains(line, k) {
			t.Errorf("%s: %q", k, line)
		}
	}
	if format, args := GetApiChangeLogFormat("db-servers-hosts", "db1:3306"); !strings.Contains(fmt.Sprintf(format, args...), "db1:3306") {
		t.Fatal("a plain setting lost its value in the log")
	}
}
