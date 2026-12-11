// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

const certACLTestKeyMarker = "TEST-CLIENT-KEY-MATERIAL"

// The certificates, tools and settings reload routes check the cluster ACL as their sibling
// routes do: an account of another cluster, or an account of the cluster without the grant,
// gets 403 and no certificate content; an account with the grant reads them.
func TestClusterCertificatesToolsReloadCheckTheClusterACL(t *testing.T) {
	repman, c1, c2 := newLoginTestManager(t)

	// c2 holds client certificates in its working directory
	c2.WorkingDir = t.TempDir()
	c2.HaveDBTLSCert = true
	c2.StateMachine = &state.StateMachine{}
	c2.StateMachine.Init()
	for name, content := range map[string]string{
		"client-cert.pem": "TEST-CLIENT-CERT",
		"client-key.pem":  certACLTestKeyMarker,
		"ca-cert.pem":     "TEST-CA-CERT",
	} {
		if err := os.WriteFile(filepath.Join(c2.WorkingDir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// an account of c1 only, holding every grant there
	other := cluster.APIUser{User: "other", Password: "other-pw", Roles: map[string]bool{}}
	c1.SetUserGrants(&other, "db cluster proxy grant token global")
	c1.APIUsers["other"] = other
	// an account of c2 without the certificates, agents and settings grants
	viewer := cluster.APIUser{User: "viewer", Password: "viewer-pw", Roles: map[string]bool{},
		Grants: map[string]bool{config.GrantClusterShowBackups: true}}
	c2.APIUsers["viewer"] = viewer

	call := func(token string, handler http.HandlerFunc, method, path string) *httptest.ResponseRecorder {
		req := bearerRequest(token, "/api/clusters/"+c2.Name+path)
		req.Method = method
		req = setMuxVars(req, map[string]string{"clusterName": c2.Name})
		w := httptest.NewRecorder()
		handler(w, req)
		return w
	}

	for _, user := range []struct{ name, password string }{{"other", "other-pw"}, {"viewer", "viewer-pw"}} {
		token, code := testLogin(t, repman, user.name, user.password)
		if code != http.StatusOK {
			t.Fatalf("login %s: %d", user.name, code)
		}
		for _, c := range []struct {
			handler      http.HandlerFunc
			method, path string
		}{
			{repman.handlerMuxClusterCertificates, http.MethodGet, "/certificates"},
			{repman.handlerMuxClusterTools, http.MethodGet, "/tools"},
			{repman.handlerMuxSettingsReload, http.MethodPost, "/settings/actions/reload"},
		} {
			w := call(token, c.handler, c.method, c.path)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s on %s: got %d, want 403", user.name, c.path, w.Code)
			}
			if strings.Contains(w.Body.String(), certACLTestKeyMarker) {
				t.Errorf("%s on %s: the response carries the client key", user.name, c.path)
			}
		}
	}

	// no token at all
	if w := call("", repman.handlerMuxClusterCertificates, http.MethodGet, "/certificates"); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), certACLTestKeyMarker) {
		t.Errorf("no token: got %d, want 403 and no key", w.Code)
	}

	// an account of c2 with the grant reads the certificates
	token, code := testLogin(t, repman, "shared", "shared-pw")
	if code != http.StatusOK {
		t.Fatalf("login shared: %d", code)
	}
	if !c2.APIUsers["shared"].Grants[config.GrantClusterShowCertificates] {
		t.Fatal("the shared account must hold the certificates grant on c2")
	}
	w := call(token, repman.handlerMuxClusterCertificates, http.MethodGet, "/certificates")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), certACLTestKeyMarker) {
		t.Errorf("shared on /certificates: got %d, want 200 with the certificates", w.Code)
	}
}
