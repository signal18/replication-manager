// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// F9: a secret set under a legacy name (rpluser for replication-credential) is never written in
// clear by the save callback's files (the cluster toml, immutable.toml, cache.toml, overwrite.toml),
// which the config git repo stages: the legacy name is not written, the current name is, encrypted.
func TestSaveNeverWritesLegacySecretName(t *testing.T) {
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
			cl := newSecretURLTestCluster(t, map[string]interface{}{})
			switch key {
			case "replication-credential":
				cl.Conf.RplUser = value
			case "api-credentials":
				cl.Conf.APIUsers = value
			default:
				t.Fatalf("%s: a new legacy name of a secret, set its field in this test", alias)
			}
			// the immutable map as the load of a section holding the legacy name built it
			// before the fix: the legacy name next to the current one, both in clear
			cl.Conf.ImmuableFlagMap = map[string]interface{}{alias: value, key: value}
			cl.SetClusterCredentialsFromConfig()

			if _, err := cl.SaveConfigFile(); err != nil {
				t.Fatal(err)
			}
			if _, err := cl.SaveImmutableConfig(); err != nil {
				t.Fatal(err)
			}
			if err := cl.SaveCacheConfig(); err != nil {
				t.Fatal(err)
			}
			if _, err := cl.Overwrite(); err != nil {
				t.Fatal(err)
			}
			immutable, err := os.ReadFile(filepath.Join(cl.Conf.WorkingDir, cl.Name, "immutable.toml"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(immutable), key+" = \"") {
				t.Errorf("immutable.toml does not carry %s", key)
			}
			err = filepath.Walk(cl.Conf.WorkingDir, func(path string, info os.FileInfo, err error) error {
				if err != nil || info.IsDir() {
					return err
				}
				raw, rerr := os.ReadFile(path)
				if rerr != nil {
					return rerr
				}
				if strings.Contains(string(raw), "MARKERLEGACY") {
					t.Errorf("%s: the secret in clear in %s", alias, filepath.Base(path))
				}
				for _, line := range strings.Split(string(raw), "\n") {
					if strings.HasPrefix(strings.TrimSpace(line), alias+" =") {
						t.Errorf("%s: the legacy name written in %s", alias, filepath.Base(path))
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
