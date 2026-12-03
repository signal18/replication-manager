// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integrity of the license.

package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	log "github.com/sirupsen/logrus"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

var loginTestKey = []byte("0123456789abcdef")

func newLoginTestCluster(name string) *cluster.Cluster {
	cl := &cluster.Cluster{
		Name:           name,
		Conf:           &config.Config{SecretKey: loginTestKey, Secrets: config.NewSecrets(map[string]config.Secret{})},
		APIUsers:       map[string]cluster.APIUser{},
		Grants:         config.GetGrantType(),
		Roles:          config.GetRoleType(),
		SecurityLogrus: log.New(),
	}
	shared := cluster.APIUser{User: "shared", Password: "shared-pw", Roles: map[string]bool{}}
	cl.SetUserGrants(&shared, "db cluster proxy grant token global")
	cl.APIUsers["shared"] = shared
	return cl
}

// newLoginTestManager: two clusters, "shared" is an account of both with the same password.
func newLoginTestManager(t *testing.T) (*ReplicationManager, *cluster.Cluster, *cluster.Cluster) {
	t.Helper()
	c1 := newLoginTestCluster("c1")
	c2 := newLoginTestCluster("c2")
	repman := &ReplicationManager{
		Clusters:    map[string]*cluster.Cluster{c1.Name: c1, c2.Name: c2},
		ClusterList: []string{c1.Name, c2.Name},
		Conf: &config.Config{
			TokenTimeout:                   1,
			WorkingDir:                     t.TempDir(),
			SecretKey:                      loginTestKey,
			APIUserTokens:                  true,
			APIUserTokensDefaultExpireDays: 120,
			Secrets:                        config.NewSecrets(map[string]config.Secret{"api-credentials": {Value: "admin:admin-pw"}}),
		},
		Logrus: log.New(),
	}
	repman.initKeys()
	repman.clustersReady.Store(true)
	return repman, c1, c2
}

func testLogin(t *testing.T, repman *ReplicationManager, user, password string) (string, int) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": user, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewReader(body))
	w := httptest.NewRecorder()
	repman.loginHandler(w, req)
	repman.UserAuthTry.Delete(user)
	if w.Code != http.StatusOK {
		return "", w.Code
	}
	var out AuthTokenWithUpgrade
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Token == "" {
		t.Fatalf("login %s: no token in %s", user, w.Body.String())
	}
	return out.Token, w.Code
}

// A session is the account's on every cluster where the account is, including a cluster
// added after the login: the session carries no list of clusters fixed at the login.
func TestLoginSessionCoversEveryClusterOfTheAccount(t *testing.T) {
	repman, c1, c2 := newLoginTestManager(t)
	session, code := testLogin(t, repman, "shared", "shared-pw")
	if code != http.StatusOK {
		t.Fatalf("login refused: %d", code)
	}
	for _, cl := range []*cluster.Cluster{c1, c2} {
		if ok, _ := repman.IsValidClusterACL(bearerRequest(session, "/api/clusters/"+cl.Name), cl); !ok {
			t.Fatalf("the session must pass on %s, where the account is", cl.Name)
		}
	}
	c3 := newLoginTestCluster("c3")
	repman.Clusters[c3.Name] = c3
	repman.ClusterList = append(repman.ClusterList, c3.Name)
	if ok, _ := repman.IsValidClusterACL(bearerRequest(session, "/api/clusters/c3"), c3); !ok {
		t.Fatal("the session must pass on a cluster added after the login, where the account is")
	}
	p, err := repman.AuthenticateMCP(bearerRequest(session, "/mcp"))
	if err != nil {
		t.Fatal(err)
	}
	if !repman.AuthorizeMCP(p, "c3", "/api/clusters/c3") {
		t.Fatal("MCP must follow the account on every cluster where it is")
	}
}

// The instance's Cloud18 identity never logs in with a local password, whatever a list holds.
func TestLoginRefusesLocalPasswordOfCloud18Identity(t *testing.T) {
	repman, _, _ := newLoginTestManager(t)
	repman.Conf.Cloud18GitUser = "shared"
	if _, code := testLogin(t, repman, "shared", "shared-pw"); code != http.StatusUnauthorized {
		t.Fatalf("a local password under the Cloud18 identity must be refused 401, got %d", code)
	}
}
