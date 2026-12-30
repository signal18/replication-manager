// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// The five actions on an app's service answer 501 on an orchestrator without app services, the
// restart without asking for a node and without starting its workflow (#2639).
func TestAppActionsNotImplementedWithoutAppServices(t *testing.T) {
	repman, cl, app := newVolumeTestSetupWithVolumes(t, config.AppConfigVersionV2, nil)
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorKubernetes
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
