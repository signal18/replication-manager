// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package credstore

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// Without an encryption key the config stores refuse a change they would write to the saved
// config (monitoring-save-config on): it goes to the config repo, a secret never reaches it in
// clear (F9). The refusal names the key, never the value (F10), and nothing is stored. In static
// mode (memory only) the change is taken; with the key it is stored encrypted.
func TestConfigStoresRefuseWithoutKey(t *testing.T) {
	conf := testConf()
	conf.SecretKey = nil
	conf.MonitoringKeyPath = filepath.Join(t.TempDir(), "no.key")
	c := NewConfigChain(conf, nil)
	c.Refresh()
	const key, value = "proxmox-api-token", "user@pve!tok=MARKERTOKEN"

	err := c.Set(key, value)
	if !errors.Is(err, ErrChangeRefused) || !errors.Is(err, ErrNoEncryptionKeyConfig) {
		t.Fatalf("set without a key: %v, want the refusal", err)
	}
	if strings.Contains(err.Error(), "MARKER") || !strings.Contains(err.Error(), key) {
		t.Fatalf("the refusal must name the key and never the value: %v", err)
	}
	if raw, ok := conf.GetDynamicFlag(key); ok {
		t.Fatalf("a refused change was stored: %v", raw)
	}
	if v := conf.GetDecryptedValue(key); v != "" {
		t.Fatalf("a refused change reached the cache: %q", v)
	}
	if err := c.CanSet(key); !errors.Is(err, ErrNoEncryptionKeyConfig) {
		t.Fatalf("CanSet without a key: %v, want the refusal (shown before a change is tried)", err)
	}

	// static mode: memory only, nothing is written, the change is taken
	conf.ConfRewrite = false
	if err := c.Set(key, value); err != nil {
		t.Fatalf("set in static mode: %v", err)
	}

	// the key is back: stored encrypted
	conf.ConfRewrite = true
	conf.SecretKey = []byte("0123456789abcdef")
	if err := c.Set(key, value); err != nil {
		t.Fatalf("set with the key: %v", err)
	}
	raw, _ := conf.GetDynamicFlag(key)
	if s := fmt.Sprintf("%v", raw); !config.IsEncryptedSecretValue(s) || strings.Contains(s, "MARKER") {
		t.Fatalf("stored as %q, want a ciphertext", s)
	}
	if v := conf.GetDecryptedValue(key); v != value {
		t.Fatalf("read back as %q", v)
	}
}

// The connected archive's secret (#2088) is refused the same way: the archive list is written to
// the saved config.
func TestArchiveStoreRefusesWithoutKey(t *testing.T) {
	conf := archiveChainConf()
	conf.SecretKey = nil
	conf.MonitoringKeyPath = filepath.Join(t.TempDir(), "no.key")
	c := NewConfigChain(conf, nil)
	c.Refresh()
	err := c.Set("backup-restic-password", "MARKERRESTIC")
	if !errors.Is(err, ErrNoEncryptionKeyConfig) || strings.Contains(err.Error(), "MARKER") {
		t.Fatalf("archive secret without a key: %v", err)
	}
	if v, held := conf.ConnectedArchiveSecret("password"); held && strings.Contains(v, "MARKER") {
		t.Fatalf("the archive took the value in clear: %q", v)
	}
	if raw, ok := conf.GetDynamicFlag("backup-restic-password"); ok {
		t.Fatalf("the flat config took the value: %v", raw)
	}
}
