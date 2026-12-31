// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// The five actions on an app's service answer 501 on an orchestrator without app services, the
// restart without asking for a node and without starting its workflow (#2639).
func TestAppActionsNotImplementedWithoutAppServices(t *testing.T) {
	repman, cl, app := newVolumeTestSetupWithVolumes(t, config.AppConfigVersionV2, nil)
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOnPremise
	cl.APIUsers[volumeTestUser] = cluster.APIUser{User: volumeTestUser, Password: "enc", Grants: map[string]bool{
		config.GrantAppStart: true, config.GrantAppStop: true, config.GrantProvAppProvision: true, config.GrantProvAppUnprovision: true}}
	for action, handler := range map[string]http.HandlerFunc{
		"provision":   repman.handlerMuxAppProvision,
		"start":       repman.handlerMuxAppStart,
		"stop":        repman.handlerMuxAppStop,
		"restart":     repman.handlerMuxAppRestart,
		"unprovision": repman.handlerMuxAppUnprovision,
	} {
		app.ClearAppError()
		req := httptest.NewRequest(http.MethodPost, "/api/clusters/"+cl.Name+"/apps/"+volumeTestAppId+"/actions/"+action, nil)
		req.Header.Set("Authorization", "Bearer "+issueVolumeTestJWT(t, repman))
		rec := httptest.NewRecorder()
		handler(rec, setMuxVars(req, map[string]string{"clusterName": cl.Name, "appName": volumeTestAppId}))
		if rec.Code != http.StatusNotImplemented {
			t.Errorf("%s: %d %s", action, rec.Code, rec.Body.String())
		}
		if _, ok := app.ErrState[cluster.ErrAppNotSupported]; !ok {
			t.Errorf("%s: no APPERR027: %+v", action, app.ErrState)
		}
	}
}

// recordingOrchestrator runs app services: it records the node a restart stops, which ends there, and
// the app whose routes are published.
type recordingOrchestrator struct {
	cluster.Orchestrator
	stopped chan string
	routes  *[]string
}

func (o recordingOrchestrator) Traits() cluster.OrchestratorTraits {
	return cluster.OrchestratorTraits{AppServices: true}
}
func (o recordingOrchestrator) InstanceNodes(cluster.ServiceDescription) ([]string, error) {
	return nil, cluster.ErrOrchestratorNotSupported
}
func (o recordingOrchestrator) Stop(_ cluster.ServiceDescription, node string) error {
	o.stopped <- node
	return errors.New("recorded")
}
func (o recordingOrchestrator) ProvisionRoutes(d cluster.ServiceDescription) error {
	if *o.routes = append(*o.routes, d.Name); len(*o.routes) > 1 {
		return errors.New("refused route")
	}
	return nil
}

// The restart of an app acts on the whole app on Kubernetes, whatever node is given: its pod may run on
// another one. OpenSVC keeps its rules, the default agent of v2 and the instance of v3; the restart of a
// container stays OpenSVC's (#2639).
func TestAppRestartNode(t *testing.T) {
	const kube, opensvc, onpremise = config.ConstOrchestratorKubernetes, config.ConstOrchestratorOpenSVC, config.ConstOrchestratorOnPremise
	for _, tc := range []struct {
		orchestrator, version, agent, node, rid string
		code                                    int
		stopped                                 string
	}{
		{kube, "", "", "", "", http.StatusOK, ""},
		{kube, "", "node1", "", "", http.StatusOK, ""},
		{kube, "", "node1", "node1", "", http.StatusOK, ""},
		{kube, "", "node1", "node2", "", http.StatusOK, ""},
		{kube, "", "node1", "ALL", "", http.StatusOK, ""},
		{kube, "", "", "", "container#02", http.StatusNotImplemented, ""},
		{kube, "", "node1", "node1", "container#02", http.StatusNotImplemented, ""},
		{opensvc, "v2", "", "", "", http.StatusBadRequest, ""},
		{opensvc, "v2", "node1", "", "", http.StatusOK, "node1"},
		{opensvc, "v2", "node1", "node2", "", http.StatusOK, "node2"},
		{opensvc, "v3", "node1", "", "", http.StatusOK, ""},
		{opensvc, "v3", "node1", "node2", "", http.StatusOK, "node2"},
		{onpremise, "", "", "", "container#02", http.StatusBadRequest, ""},
		{onpremise, "", "node1", "", "container#02", http.StatusNotImplemented, ""},
	} {
		repman, cl, app := newVolumeTestSetupWithVolumes(t, config.AppConfigVersionV2, nil)
		cl.Conf.ProvOrchestrator, app.Agent = tc.orchestrator, tc.agent
		cl.SetOrchestratorVersion(tc.version)
		stopped := make(chan string, 1)
		if tc.orchestrator != onpremise {
			cl.Orchestrators = map[string]cluster.Orchestrator{tc.orchestrator: recordingOrchestrator{stopped: stopped}}
		}
		cl.APIUsers[volumeTestUser] = cluster.APIUser{User: volumeTestUser, Password: "enc", Grants: map[string]bool{config.GrantAppStart: true, config.GrantAppStop: true}}
		path := "/api/clusters/" + cl.Name + "/apps/" + volumeTestAppId + "/actions/restart"
		if tc.node != "" {
			path += "/" + tc.node
		}
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.URL.RawQuery = strings.ReplaceAll("rid="+tc.rid, "#", "%23")
		req.Header.Set("Authorization", "Bearer "+issueVolumeTestJWT(t, repman))
		rec := httptest.NewRecorder()
		repman.handlerMuxAppRestart(rec, setMuxVars(req, map[string]string{"clusterName": cl.Name, "appName": volumeTestAppId, "node": tc.node}))
		if rec.Code != tc.code {
			t.Errorf("%+v: %d %s", tc, rec.Code, rec.Body.String())
			continue
		}
		if tc.code != http.StatusOK {
			if len(stopped) != 0 {
				t.Errorf("%+v: refused, but the app was stopped", tc)
			}
			continue
		}
		var answer struct {
			Node string `json:"node"`
			All  bool   `json:"all"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		if got := <-stopped; got != tc.stopped || answer.Node != tc.stopped || answer.All != (tc.stopped == "") {
			t.Errorf("%+v: stopped on %q, answer %+v", tc, got, answer)
		}
	}
}

// The routes of an app are published by the orchestrator that runs it, and refused by the others.
func TestAppUpdateRoutes(t *testing.T) {
	repman, cl, app := newVolumeTestSetupWithVolumes(t, config.AppConfigVersionV2, nil)
	cl.APIUsers[volumeTestUser] = cluster.APIUser{User: volumeTestUser, Password: "enc", Grants: map[string]bool{config.GrantProvAppProvision: true}}
	routes := []string{}
	cl.Orchestrators = map[string]cluster.Orchestrator{config.ConstOrchestratorKubernetes: recordingOrchestrator{routes: &routes}}
	for _, tc := range []struct {
		orchestrator string
		code         int
		body         string
	}{
		{config.ConstOrchestratorKubernetes, http.StatusOK, "App Routes Updated"},
		{config.ConstOrchestratorKubernetes, http.StatusInternalServerError, "Failed to update app routes: refused route"},
		{config.ConstOrchestratorOnPremise, http.StatusInternalServerError, "Orchestrator not supported"},
	} {
		cl.Conf.ProvOrchestrator = tc.orchestrator
		req := httptest.NewRequest(http.MethodPost, "/api/clusters/"+cl.Name+"/apps/"+volumeTestAppId+"/actions/update-routes", nil)
		req.Header.Set("Authorization", "Bearer "+issueVolumeTestJWT(t, repman))
		rec := httptest.NewRecorder()
		repman.handlerMuxAppUpdateRoutes(rec, setMuxVars(req, map[string]string{"clusterName": cl.Name, "appName": volumeTestAppId}))
		if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.body {
			t.Errorf("%s: %d %q", tc.orchestrator, rec.Code, rec.Body.String())
		}
	}
	if len(routes) != 2 || routes[0] != app.Name {
		t.Errorf("published %v", routes)
	}
}
