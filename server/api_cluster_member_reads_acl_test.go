// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

type clusterRouteCall struct {
	handler func(http.ResponseWriter, *http.Request)
	method  string
	path    string // under /api/clusters/{clusterName}
	vars    map[string]string
}

func callClusterRoute(cl *cluster.Cluster, token string, c clusterRouteCall) *httptest.ResponseRecorder {
	req := bearerRequest(token, "/api/clusters/"+cl.Name+c.path)
	req.Method = c.method
	vars := map[string]string{"clusterName": cl.Name}
	for k, v := range c.vars {
		vars[k] = v
	}
	req = setMuxVars(req, vars)
	w := httptest.NewRecorder()
	c.handler(w, req)
	return w
}

// The topology and object reads, the lost events and the usage pushes of a cluster check the
// cluster ACL: an account of another cluster gets 403 and no data; an account of the cluster
// reads the topology without a grant; the lost events and the usage pushes ask their grant.
func TestClusterReadsAndUsagePushCheckTheClusterACL(t *testing.T) {
	repman, c1, c2 := newLoginTestManager(t)
	c2.StateMachine = &state.StateMachine{}
	c2.StateMachine.Init()

	// an account of c1 only, holding every grant there
	other := cluster.APIUser{User: "other", Password: "other-pw", Roles: map[string]bool{}}
	c1.SetUserGrants(&other, "db cluster proxy grant token global")
	c1.APIUsers["other"] = other
	// an account of c2 without the lost events, failover and usage grants
	viewer := cluster.APIUser{User: "viewer", Password: "viewer-pw", Roles: map[string]bool{},
		Grants: map[string]bool{config.GrantClusterShowBackups: true}}
	c2.APIUsers["viewer"] = viewer

	srv := map[string]string{"serverName": "db1", "serverPort": "3306"}
	memberReads := []clusterRouteCall{
		{repman.handlerMuxServers, http.MethodGet, "/topology/servers", nil},
		{repman.handlerMuxServersCount, http.MethodGet, "/topology/servers/count", nil},
		{repman.handlerMuxMaster, http.MethodGet, "/topology/master", nil},
		{repman.handlerMuxSlaves, http.MethodGet, "/topology/slaves", nil},
		{repman.handlerMuxSlavesCount, http.MethodGet, "/topology/slaves/count", nil},
		{repman.handlerMuxSlaveIndex, http.MethodGet, "/topology/slaves/index/0", map[string]string{"slaveIndex": "0"}},
		{repman.handlerMuxSlaveAttributeByIndex, http.MethodGet, "/topology/slaves/index/0/attr/url", map[string]string{"slaveIndex": "0", "attrName": "url"}},
		{repman.handlerMuxGetServersByState, http.MethodGet, "/topology/state/Master", map[string]string{"state": "Master"}},
		{repman.handlerMuxGetServersByStateCount, http.MethodGet, "/topology/state/Master/count", map[string]string{"state": "Master"}},
		{repman.handlerMuxGetServerByStateAndIndex, http.MethodGet, "/topology/state/Master/index/0", map[string]string{"state": "Master", "index": "0"}},
		{repman.handlerMuxGetServerAttributeByStateAndIndex, http.MethodGet, "/topology/state/Master/index/0/attr/url", map[string]string{"state": "Master", "index": "0", "attrName": "url"}},
		{repman.handlerMuxLog, http.MethodGet, "/topology/logs", nil},
		{repman.handlerMuxProxies, http.MethodGet, "/topology/proxies", nil},
		{repman.handlerMuxApps, http.MethodGet, "/topology/apps", nil},
		{repman.handlerMuxDerivedApps, http.MethodGet, "/topology/derived-apps", nil},
		{repman.handlerMuxAlerts, http.MethodGet, "/topology/alerts", nil},
		{repman.handlerMuxCrashes, http.MethodGet, "/topology/crashes", nil},
		{repman.handlerMuxMonitorRows, http.MethodGet, "/topology/rows", nil},
		{repman.handlerMuxClusterTags, http.MethodGet, "/tags", nil},
		{repman.handlerMuxClusterGraphiteFilterList, http.MethodGet, "/graphite-filterlist", nil},
		{repman.handlerMuxGetTagContent, http.MethodGet, "/configurator/tags/innodb/content", map[string]string{"tagName": "innodb"}},
		{repman.handlerMuxServer, http.MethodGet, "/servers/db1", srv},
		{repman.handlerMuxServerAttribute, http.MethodGet, "/servers/db1/attr/url", map[string]string{"serverName": "db1", "attrName": "url"}},
		{repman.handlerMuxProxy, http.MethodGet, "/proxies/px1", map[string]string{"proxyName": "px1"}},
		{repman.handlerMuxApp, http.MethodGet, "/apps/app1", map[string]string{"appName": "app1"}},
		{repman.handlerMuxAppDeployments, http.MethodGet, "/apps/app1/deployment", map[string]string{"appName": "app1"}},
	}
	granted := []clusterRouteCall{
		{repman.handlerMuxServerLostEvents, http.MethodGet, "/servers/db1/lost-events", srv},
		{repman.handlerMuxServerDBUConsumed, http.MethodPost, "/servers/db1/3306/dbu", srv},
		{repman.handlerMuxAppAPUConsumed, http.MethodPost, "/apu/app/app1", map[string]string{"kind": "app", "name": "app1"}},
	}

	otherToken, code := testLogin(t, repman, "other", "other-pw")
	if code != http.StatusOK {
		t.Fatalf("login other: %d", code)
	}
	viewerToken, code := testLogin(t, repman, "viewer", "viewer-pw")
	if code != http.StatusOK {
		t.Fatalf("login viewer: %d", code)
	}
	sharedToken, code := testLogin(t, repman, "shared", "shared-pw")
	if code != http.StatusOK {
		t.Fatalf("login shared: %d", code)
	}

	for _, c := range append(append([]clusterRouteCall{}, memberReads...), granted...) {
		// an account of another cluster, and no token at all
		for name, token := range map[string]string{"other": otherToken, "no token": ""} {
			w := callClusterRoute(c2, token, c)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s on %s: got %d, want 403", name, c.path, w.Code)
			}
			if body := w.Body.String(); strings.TrimSpace(body) != "No valid ACL" {
				t.Errorf("%s on %s: the refusal carries data: %q", name, c.path, body)
			}
		}
	}
	// an account of the cluster reads the topology without a grant
	// (the ACL decision on each route; the handlers need a monitored cluster to answer)
	for _, c := range memberReads {
		if ok, _ := repman.IsValidClusterACL(bearerRequest(viewerToken, "/api/clusters/"+c2.Name+c.path), c2); !ok {
			t.Errorf("viewer on %s: refused, an account of the cluster reads it", c.path)
		}
	}
	// the lost events and the usage pushes ask their grant
	for _, c := range granted {
		if w := callClusterRoute(c2, viewerToken, c); w.Code != http.StatusForbidden {
			t.Errorf("viewer on %s: got %d, want 403 without the grant", c.path, w.Code)
		}
		if ok, _ := repman.IsValidClusterACL(bearerRequest(sharedToken, "/api/clusters/"+c2.Name+c.path), c2); !ok {
			t.Errorf("shared on %s: refused, the account holds the grant", c.path)
		}
	}
	// the member reads answer the data to an account of the cluster
	if w := callClusterRoute(c2, viewerToken, memberReads[0]); w.Code != http.StatusOK {
		t.Errorf("viewer on /topology/servers: got %d, want 200", w.Code)
	}
}

// The sensor token pushes the usage of the apps and proxies, and nothing else.
func TestSensorTokenPushesUsageOnly(t *testing.T) {
	repman, c1, c2 := newLoginTestManager(t)
	for _, cl := range []*cluster.Cluster{c1, c2} {
		system := cluster.APIUser{User: "system", Password: "system-pw", Roles: map[string]bool{}}
		cl.SetUserGrants(&system, cluster.SystemServiceGrants())
		cl.APIUsers["system"] = system
		cl.EnsureJobsPrincipal()
	}
	userInfo := struct {
		Name     string
		Role     string
		Password string
	}{cluster.SensorPrincipalName(), "Member", ""}
	token, err := repman.issueJWTFor(userInfo, "", repman.secretLoginTokenLifetime())
	if err != nil {
		t.Fatal(err)
	}
	apu := clusterRouteCall{repman.handlerMuxAppAPUConsumed, http.MethodPost, "/apu/app/app1", map[string]string{"kind": "app", "name": "app1"}}
	if ok, _ := repman.IsValidClusterACL(bearerRequest(token, "/api/clusters/"+c2.Name+apu.path), c2); !ok {
		t.Errorf("sensor token on c2 /apu: refused (403), it holds the usage grant")
	}
	// the sensor token can do nothing else
	if w := callClusterRoute(c2, token, clusterRouteCall{repman.handlerMuxClusterCertificates, http.MethodGet, "/certificates", nil}); w.Code != http.StatusForbidden {
		t.Errorf("sensor token on /certificates: got %d, want 403", w.Code)
	}
}
