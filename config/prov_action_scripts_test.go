// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import "testing"

// Every pre and post key has its Config field (T16), and the eight former hook names are aliases
// of the post scripts of their action.
func TestProvActionScriptKeys(t *testing.T) {
	keys := ProvActionScriptKeys()
	if len(keys) != 50 {
		t.Fatalf("%d keys, want 50 (25 actions, pre and post)", len(keys))
	}
	var conf Config
	for _, k := range keys {
		f := conf.ProvActionScriptField(k)
		if f == nil {
			t.Fatalf("%s has no Config field", k)
		}
		*f = "/x/" + k
	}
	if got := conf.ProvActionScript(ProvActionTypeDb, "stop", ProvActionScriptPre); got != "/x/prov-db-stop-pre-script" || conf.ProvDbStopPreScript != got {
		t.Fatalf("prov-db-stop-pre-script reads %q", got)
	}
	if IsProvActionScriptKey("prov-db-action-script") || IsProvActionScriptKey("failover-pre-script") {
		t.Fatal("the action-workflow and failover scripts are not pre/post action scripts")
	}
	legacy := map[string]string{
		"prov-db-bootstrap-script": "prov-db-provision-post-script", "prov-db-cleanup-script": "prov-db-unprovision-post-script",
		"prov-db-start-script": "prov-db-start-post-script", "prov-db-stop-script": "prov-db-stop-post-script",
		"prov-proxy-bootstrap-script": "prov-proxy-provision-post-script", "prov-proxy-cleanup-script": "prov-proxy-unprovision-post-script",
		"prov-proxy-start-script": "prov-proxy-start-post-script", "prov-proxy-stop-script": "prov-proxy-stop-post-script",
	}
	for old, key := range legacy {
		if CanonicalKey(old) != key {
			t.Errorf("%s is read as %s, want %s", old, CanonicalKey(old), key)
		}
		if names := ProvActionScriptLegacyKeysOf(key); len(names) != 1 || names[0] != old {
			t.Errorf("legacy names of %s: %v", key, names)
		}
	}
	if names := ProvActionScriptLegacyKeysOf("prov-db-stop-pre-script"); len(names) != 0 {
		t.Errorf("a pre script has no former name, got %v", names)
	}
}
