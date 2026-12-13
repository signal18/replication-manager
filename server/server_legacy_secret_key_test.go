// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// F9: a cluster section holding a secret under a legacy name (rpluser = "user:password") loads
// it under the current name only. The immutable map kept the legacy name, which the save wrote
// in clear to immutable.toml, staged by the config git repo.
func TestClusterSectionLegacySecretNameLoadsUnderCurrentName(t *testing.T) {
	secret := map[string]bool{}
	for _, k := range config.SecretKeys {
		secret[k] = true
	}
	for alias, key := range config.GetKeyAliasMap() {
		if !secret[key] {
			continue
		}
		t.Run(alias, func(t *testing.T) {
			value := "legacyuser:MARKERLEGACY"
			mainConfigPath := filepath.Join(t.TempDir(), "config.toml")
			content := "[dev2]\ndb-servers-hosts = \"db1\"\n" + alias + " = \"" + value + "\"\n"
			if err := os.WriteFile(mainConfigPath, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			workingDir := t.TempDir()
			// a saved section holding the legacy name too: the dynamic map keeps the current name
			if err := os.MkdirAll(filepath.Join(workingDir, "dev2"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(workingDir, "dev2", "dev2.toml"),
				[]byte("[saved-dev2]\n"+alias+" = \"legacyuser:MARKERSAVED\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			repman := newReloadTestRepman(&config.Config{ConfigFile: mainConfigPath, WorkingDir: workingDir, ConfRewrite: true})
			if _, err := repman.ReconstructLiveClusterConfig("dev2"); err != nil {
				t.Fatal(err)
			}
			imm := repman.ImmuableFlagMaps["dev2"]
			dyn := repman.DynamicFlagMaps["dev2"]
			for k := range imm {
				if config.IsAliasKey(k) {
					t.Errorf("the immutable map keeps the legacy name %s", k)
				}
			}
			for k := range dyn {
				if config.IsAliasKey(k) {
					t.Errorf("the dynamic map keeps the legacy name %s", k)
				}
			}
			if v, ok := imm[key]; !ok || v != value {
				t.Errorf("the immutable map does not hold %s from the legacy name", key)
			}
		})
	}
}

// A legacy name of a secret set only in the saved section (no /etc value) goes to the dynamic
// map under its current name, never under the legacy one.
func TestSavedSectionLegacySecretNameLoadsUnderCurrentName(t *testing.T) {
	secret := map[string]bool{}
	for _, k := range config.SecretKeys {
		secret[k] = true
	}
	for alias, key := range config.GetKeyAliasMap() {
		if !secret[key] {
			continue
		}
		t.Run(alias, func(t *testing.T) {
			saved := "legacyuser:MARKERSAVED"
			mainConfigPath := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(mainConfigPath, []byte("[dev2]\ndb-servers-hosts = \"db1\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			workingDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(workingDir, "dev2"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(workingDir, "dev2", "dev2.toml"),
				[]byte("[saved-dev2]\n"+alias+" = \""+saved+"\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			repman := newReloadTestRepman(&config.Config{ConfigFile: mainConfigPath, WorkingDir: workingDir, ConfRewrite: true})
			if _, err := repman.ReconstructLiveClusterConfig("dev2"); err != nil {
				t.Fatal(err)
			}
			dyn := repman.DynamicFlagMaps["dev2"]
			for k := range dyn {
				if config.IsAliasKey(k) {
					t.Errorf("the dynamic map keeps the legacy name %s", k)
				}
			}
			if v, ok := dyn[key]; !ok || v != saved {
				t.Errorf("the dynamic map does not hold %s from the saved legacy name", key)
			}
		})
	}
}
