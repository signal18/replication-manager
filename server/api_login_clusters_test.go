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

// The login path is chosen by one fact: whether repman stores a password for the account.
// An API user (a stored password, admin or not, whatever its grants) is checked against that
// password and never sent to Cloud18. A Cloud18 user (no stored password) is validated by
// Cloud18 only, even holding every grant. The registering user is a Cloud18 user.
func TestLoginPathFollowsStoredPassword(t *testing.T) {
	f, issuer := newRegisterFakes(t)
	repman := loginRepman(t, issuer)
	repman.Conf.Cloud18GitUser = "owner@acme.example"
	f.mu.Lock()
	f.accounts["owner@acme.example"] = "owner-cloud18"
	f.accounts["c18@acme.example"] = "c18-cloud18"
	f.mu.Unlock()
	cl := newLoginTestCluster("c1")
	add := func(name, password, grants string) {
		u := cluster.APIUser{User: name, Password: password, Roles: map[string]bool{}}
		cl.SetUserGrants(&u, grants)
		cl.APIUsers[name] = u
	}
	add("admin", "admin-pw", "db cluster proxy grant token global")
	add("bob", "bob-pw", "db-show-variables")
	// a Cloud18 user holding every grant, global-admin-show included: no stored password
	add("c18@acme.example", "", "db cluster proxy grant token global")
	// the registering user, still named with a password in a list
	add("owner@acme.example", "", "db cluster proxy grant token global")
	repman.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"api-credentials": {Value: "admin:admin-pw,owner@acme.example:stale-pw"}})
	repman.Clusters = map[string]*cluster.Cluster{cl.Name: cl}
	repman.ClusterList = []string{cl.Name}
	repman.clustersReady.Store(true)

	realmPosts := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.authPosts
	}
	cases := []struct {
		name, user, password string
		apiUser              bool
		code                 int
	}{
		{"admin API user", "admin", "admin-pw", true, http.StatusOK},
		{"admin API user, wrong password", "admin", "wrong", true, http.StatusUnauthorized},
		{"another API user", "bob", "bob-pw", true, http.StatusOK},
		{"another API user, wrong password", "bob", "wrong", true, http.StatusUnauthorized},
		{"Cloud18 user holding every grant", "c18@acme.example", "c18-cloud18", false, http.StatusOK},
		{"registering user", "owner@acme.example", "owner-cloud18", false, http.StatusOK},
		{"registering user, stale list password", "owner@acme.example", "stale-pw", false, http.StatusUnauthorized},
	}
	for _, c := range cases {
		if got := repman.isAPIUser(c.user); got != c.apiUser {
			t.Fatalf("%s: isAPIUser = %v, want %v", c.name, got, c.apiUser)
		}
		before := realmPosts()
		_, code := testLogin(t, repman, c.user, c.password)
		if code != c.code {
			t.Fatalf("%s: login %d, want %d", c.name, code, c.code)
		}
		if asked := realmPosts() != before; asked == c.apiUser {
			t.Fatalf("%s: Cloud18 asked = %v (an API user never goes to Cloud18, a Cloud18 user always does)", c.name, asked)
		}
	}
}

// A session stays refused on a cluster where its password is not the account's (the per-cluster
// ACL), and a cluster section's own `admin` account is never the instance's admin on the
// instance-wide gates: only the admin entry of the instance's list is.
func TestClusterAdminIsNotInstanceAdmin(t *testing.T) {
	repman, c1, c2 := newLoginTestManager(t)
	for _, cl := range []*cluster.Cluster{c1, c2} {
		pw := "admin-pw"
		if cl == c2 {
			pw = "tenant-admin-pw" // a cluster section's own admin password
		}
		u := cluster.APIUser{User: "admin", Password: pw, Roles: map[string]bool{}}
		cl.SetUserGrants(&u, "db cluster proxy grant token global")
		cl.APIUsers["admin"] = u
	}
	tenant, code := testLogin(t, repman, "admin", "tenant-admin-pw")
	if code != http.StatusOK {
		t.Fatalf("the cluster's admin logs in on its cluster: %d", code)
	}
	if ok, _ := repman.IsValidClusterACL(bearerRequest(tenant, "/api/clusters/c2"), c2); !ok {
		t.Fatal("the cluster's admin passes on its cluster")
	}
	if ok, _ := repman.IsValidClusterACL(bearerRequest(tenant, "/api/clusters/c1"), c1); ok {
		t.Fatal("a password that is not the account's on c1 stays refused there")
	}
	claims, err := repman.GetJWTClaims(bearerRequest(tenant, "/api/clusters/settings"))
	if err != nil || repman.isInstanceAdminSession(claims) {
		t.Fatalf("a cluster section's admin is not the instance's admin: %v %v", claims["User"], err)
	}
	w := httptest.NewRecorder()
	if repman.isGlobalSettingsAdmin(w, bearerRequest(tenant, "/api/clusters/settings/actions/set/x/y"), "x") {
		t.Fatal("a cluster section's admin never changes a global setting")
	}
	instance, _ := testLogin(t, repman, "admin", "admin-pw")
	claims, err = repman.GetJWTClaims(bearerRequest(instance, "/api/clusters/settings"))
	if err != nil || !repman.isInstanceAdminSession(claims) {
		t.Fatalf("the instance's admin is the instance's admin: %v", err)
	}
}
