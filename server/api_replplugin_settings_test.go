// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// The settings of a replication plugin through the API: a secret needs global-settings on top of
// cluster-settings (403 without), a config file setting the entries refuses any change (409), a
// secret is never stored without the repman key (500, mapped from ErrReplSecretNoKey); with the
// grants, stored, and never sent back.
func TestReplicationPluginSetSettingsHandler(t *testing.T) {
	repman, _, c2 := newLoginTestManager(t)
	// a delivered plugin that declares a setting and a secret (its manifest beside its binary)
	c2.Conf.WorkingDir = t.TempDir()
	dir := filepath.Join(c2.Conf.WorkingDir, "plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, cluster.ReplicationPluginPostgreSQLMariaDBCDC)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"postgresql","kind":"replication-plugin","settings":[{"name":"replication-plugin-capture-ddl","type":"bool","default":"false"},{"name":"token","type":"secret"}]}`
	if err := os.WriteFile(bin+".manifest.json", []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	settingsOnly := cluster.APIUser{User: "settings", Password: "settings-pw", Roles: map[string]bool{},
		Grants: map[string]bool{config.GrantClusterSettings: true}}
	c2.APIUsers["settings"] = settingsOnly

	post := func(user, password, body string) *httptest.ResponseRecorder {
		token, code := testLogin(t, repman, user, password)
		if code != http.StatusOK {
			t.Fatalf("login %s: %d", user, code)
		}
		path := "/api/clusters/" + c2.Name + "/replication-plugin-actions/set-settings/" + cluster.ReplicationPluginPostgreSQLMariaDBCDC
		req := bearerRequest(token, path)
		req.Method = http.MethodPost
		req.Body = io.NopCloser(bytes.NewBufferString(body))
		req = setMuxVars(req, map[string]string{"clusterName": c2.Name, "pluginName": cluster.ReplicationPluginPostgreSQLMariaDBCDC})
		w := httptest.NewRecorder()
		repman.handlerMuxReplicationPluginSetSettings(w, req)
		return w
	}
	secret := `{"settings":{"token":"s3cr3t"}}`
	if w := post("settings", "settings-pw", secret); w.Code != http.StatusForbidden {
		t.Errorf("a secret with cluster-settings only: %d %s, want 403", w.Code, w.Body.String())
	}
	if w := post("settings", "settings-pw", `{"unset":["token"]}`); w.Code != http.StatusForbidden {
		t.Errorf("a secret removed with cluster-settings only: %d, want 403", w.Code)
	}
	if w := post("settings", "settings-pw", `{"settings":{"replication-plugin-capture-ddl":"true"}}`); w.Code != http.StatusOK {
		t.Errorf("a setting with cluster-settings: %d %s, want 200", w.Code, w.Body.String())
	}
	if !c2.Conf.ReplPluginBool("replication-plugin-capture-ddl", false, cluster.ReplicationPluginPostgreSQLMariaDBCDC) {
		t.Error("the setting was not stored")
	}
	// no repman key (500): the store refuses it with ErrReplSecretNoKey (TestPutReplPluginSettings),
	// which this handler maps to 500; the key cannot be removed here, the session check needs it
	if w := post("shared", "shared-pw", secret); w.Code != http.StatusOK || bytes.Contains(w.Body.Bytes(), []byte("s3cr3t")) {
		t.Errorf("a secret with global-settings: %d, want 200 and never the value back", w.Code)
	}
	// a config file sets the entries: refused
	c2.Conf.ImmuableFlagMap = map[string]interface{}{"repl-plugin": true}
	if w := post("shared", "shared-pw", `{"settings":{"replication-plugin-capture-ddl":"false"}}`); w.Code != http.StatusConflict {
		t.Errorf("pinned: %d, want 409", w.Code)
	}
}
