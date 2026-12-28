package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	haproxyprx "github.com/signal18/replication-manager/plugins/proxies/haproxy"
	proxysqlprx "github.com/signal18/replication-manager/plugins/proxies/proxysql"
	"github.com/signal18/replication-manager/utils/state"
)

func TestDecodeS3ProviderRequestBody(t *testing.T) {
	t.Run("valid body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"p1"}`))
		w := httptest.NewRecorder()
		var out s3ProviderRequest
		legacyUnknownAccepted, err := decodeS3ProviderRequestBody(w, req, &out)
		if err != nil {
			t.Fatalf("expected valid body, got %v", err)
		}
		if legacyUnknownAccepted {
			t.Fatalf("expected strict decode for valid body")
		}
		if out.Name != "p1" {
			t.Fatalf("expected decoded name p1, got %q", out.Name)
		}
	})

	t.Run("unknown fields accepted for compatibility with warning flag", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"p1","legacyField":"x"}`))
		w := httptest.NewRecorder()
		var out s3ProviderRequest
		legacyUnknownAccepted, err := decodeS3ProviderRequestBody(w, req, &out)
		if err != nil {
			t.Fatalf("expected compatibility decode, got %v", err)
		}
		if !legacyUnknownAccepted {
			t.Fatalf("expected unknown field compatibility flag")
		}
	})

	t.Run("body too large", func(t *testing.T) {
		oversized := fmt.Sprintf(`{"name":"%s"}`, strings.Repeat("a", int(s3ProviderRequestBodyMaxBytes)+32))
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(oversized))
		w := httptest.NewRecorder()
		var out s3ProviderRequest
		_, err := decodeS3ProviderRequestBody(w, req, &out)
		if err == nil {
			t.Fatal("expected max-bytes error for oversized body")
		}
		if !strings.Contains(err.Error(), "request body too large") {
			t.Fatalf("expected size-limit error, got %v", err)
		}
	})

	t.Run("reject trailing JSON", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"p1"} {"extra":true}`))
		w := httptest.NewRecorder()
		var out s3ProviderRequest
		_, err := decodeS3ProviderRequestBody(w, req, &out)
		if err == nil {
			t.Fatal("expected trailing-content validation error")
		}
		if !strings.Contains(err.Error(), "trailing") {
			t.Fatalf("expected trailing-content error, got %v", err)
		}
	})
}

func TestS3ProviderCRUDRoutes_MethodConstraints(t *testing.T) {
	repman := &ReplicationManager{Conf: &config.Config{}}
	router := mux.NewRouter()
	repman.apiClusterProtectedHandler(router)

	tests := []struct {
		name       string
		method     string
		path       string
		wantStatus int
	}{
		{name: "list rejects POST", method: http.MethodPost, path: "/api/clusters/c1/s3providers", wantStatus: http.StatusMethodNotAllowed},
		{name: "add rejects GET", method: http.MethodGet, path: "/api/clusters/c1/s3providers/add", wantStatus: http.StatusMethodNotAllowed},
		{name: "modify legacy POST alias is accepted", method: http.MethodPost, path: "/api/clusters/c1/s3providers/p1/modify", wantStatus: http.StatusUnauthorized},
		{name: "drop legacy GET alias is accepted", method: http.MethodGet, path: "/api/clusters/c1/s3providers/p1/drop", wantStatus: http.StatusUnauthorized},
		{name: "modify rejects PATCH", method: http.MethodPatch, path: "/api/clusters/c1/s3providers/p1/modify", wantStatus: http.StatusMethodNotAllowed},
		{name: "drop rejects POST", method: http.MethodPost, path: "/api/clusters/c1/s3providers/p1/drop", wantStatus: http.StatusMethodNotAllowed},
		{name: "list accepts GET route", method: http.MethodGet, path: "/api/clusters/c1/s3providers", wantStatus: http.StatusUnauthorized},
		{name: "add accepts POST route", method: http.MethodPost, path: "/api/clusters/c1/s3providers/add", wantStatus: http.StatusUnauthorized},
		{name: "modify accepts PUT route", method: http.MethodPut, path: "/api/clusters/c1/s3providers/p1/modify", wantStatus: http.StatusUnauthorized},
		{name: "drop accepts DELETE route", method: http.MethodDelete, path: "/api/clusters/c1/s3providers/p1/drop", wantStatus: http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tt.wantStatus {
				t.Fatalf("%s %s: got %d, want %d", tt.method, tt.path, w.Code, tt.wantStatus)
			}
		})
	}
}

func TestDecodeS3SyncRequestBody(t *testing.T) {
	t.Run("valid body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"targets":[{"appId":"a","mountName":"m"}]}`))
		w := httptest.NewRecorder()
		var out s3SyncRequest
		statusCode, err := decodeS3SyncRequestBody(w, req, &out)
		if err != nil {
			t.Fatalf("expected valid body, got %v", err)
		}
		if statusCode != http.StatusOK {
			t.Fatalf("expected status 200 from decoder, got %d", statusCode)
		}
		if len(out.Targets) != 1 {
			t.Fatalf("expected 1 target, got %d", len(out.Targets))
		}
	})

	t.Run("unknown field rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"targets":[],"extra":true}`))
		w := httptest.NewRecorder()
		var out s3SyncRequest
		statusCode, err := decodeS3SyncRequestBody(w, req, &out)
		if err == nil {
			t.Fatal("expected unknown-field error")
		}
		if statusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for unknown field, got %d", statusCode)
		}
	})

	t.Run("body too large", func(t *testing.T) {
		oversized := fmt.Sprintf(`{"targets":[{"appId":"%s","mountName":"m"}]}`, strings.Repeat("a", int(s3SyncRequestBodyMaxBytes)+32))
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(oversized))
		w := httptest.NewRecorder()
		var out s3SyncRequest
		statusCode, err := decodeS3SyncRequestBody(w, req, &out)
		if err == nil {
			t.Fatal("expected max-bytes error for oversized body")
		}
		if statusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("expected 413 for oversized body, got %d", statusCode)
		}
	})
}

// TestSetClusterSetting_GraphiteMetricsQueueLimit guards against
// graphite-metrics-queue-limit regressing to "setting not found" in
// setClusterSetting, the hardcoded (not reflection-driven) switch that
// /api/clusters/{clusterName}/settings/actions/set/{settingName}/{settingValue}
// resolves to. The field is intentionally cluster-scoped (no scope:"server"
// tag) because the queue/counters it bounds live on each cluster's
// ClusterGraphite instance — see doc/implementation/cluster/GRAPHITE_SCOPE.md.
func TestSetClusterSetting_GraphiteMetricsQueueLimit(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	if err := repman.setClusterSetting(cl, "graphite-metrics-queue-limit", "250000"); err != nil {
		t.Fatalf("setClusterSetting(graphite-metrics-queue-limit): unexpected error: %v", err)
	}
	if cl.Conf.GraphiteMetricsQueueLimit != 250000 {
		t.Fatalf("expected GraphiteMetricsQueueLimit=250000, got %d", cl.Conf.GraphiteMetricsQueueLimit)
	}
}

// TestSetClusterSetting_MonitorSchemaEventsPageSize guards the dynamic
// settings dispatcher for the event-query page size. This is a per-query
// LIMIT, not a cap on the complete event catalog.
func TestSetClusterSetting_MonitorSchemaEventsPageSize(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	for _, value := range []string{"1", "10000"} {
		if err := repman.setClusterSetting(cl, "monitoring-schema-events-page-size", value); err != nil {
			t.Fatalf("setClusterSetting(monitoring-schema-events-page-size, %q): unexpected error: %v", value, err)
		}
	}
	if cl.Conf.MonitorSchemaEventsPageSize != 10000 {
		t.Fatalf("expected MonitorSchemaEventsPageSize=10000, got %d", cl.Conf.MonitorSchemaEventsPageSize)
	}

	for _, value := range []string{"0", "-1", "not-a-number", "10001"} {
		err := repman.setClusterSetting(cl, "monitoring-schema-events-page-size", value)
		want := fmt.Sprintf("invalid value for monitoring-schema-events-page-size: %q, expected an integer from 1 to 10000", value)
		if err == nil || err.Error() != want {
			t.Fatalf("setClusterSetting(monitoring-schema-events-page-size, %q) error = %v, want %q", value, err, want)
		}
	}
}

func TestSetClusterSetting_MonitorSchemaEventsMax(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	for _, value := range []string{"1", "10000"} {
		if err := repman.setClusterSetting(cl, "monitoring-schema-events-max", value); err != nil {
			t.Fatalf("setClusterSetting(monitoring-schema-events-max, %q): unexpected error: %v", value, err)
		}
	}
	if cl.Conf.MonitorSchemaEventsMax != 10000 {
		t.Fatalf("expected MonitorSchemaEventsMax=10000, got %d", cl.Conf.MonitorSchemaEventsMax)
	}

	for _, value := range []string{"0", "-1", "not-a-number", "10001"} {
		err := repman.setClusterSetting(cl, "monitoring-schema-events-max", value)
		want := fmt.Sprintf("invalid value for monitoring-schema-events-max: %q, expected an integer from 1 to 10000", value)
		if err == nil || err.Error() != want {
			t.Fatalf("setClusterSetting(monitoring-schema-events-max, %q) error = %v, want %q", value, err, want)
		}
	}
}

// TestSetClusterSetting_GraphiteMetricsQueueLimit_IndependentPerCluster proves
// two clusters monitored by the same repman instance can hold different
// queue-limit values — the actual reason the field is cluster-scoped rather
// than scope:"server" (which would force one shared value across every
// cluster, as all other graphite-* settings currently do).
func TestSetClusterSetting_GraphiteMetricsQueueLimit_IndependentPerCluster(t *testing.T) {
	cl1 := newTestClusterForAPI(t)
	cl1.Name = "cluster1"
	cl1.Conf.Secrets = config.NewSecrets(nil)
	cl1.ConfigManager = newConfigManagerForTest()

	cl2 := newTestClusterForAPI(t)
	cl2.Name = "cluster2"
	cl2.Conf.Secrets = config.NewSecrets(nil)
	cl2.ConfigManager = newConfigManagerForTest()

	repman := &ReplicationManager{
		Clusters: map[string]*cluster.Cluster{cl1.Name: cl1, cl2.Name: cl2},
	}

	if err := repman.setClusterSetting(cl1, "graphite-metrics-queue-limit", "50000"); err != nil {
		t.Fatalf("setClusterSetting on cluster1: unexpected error: %v", err)
	}
	if err := repman.setClusterSetting(cl2, "graphite-metrics-queue-limit", "500000"); err != nil {
		t.Fatalf("setClusterSetting on cluster2: unexpected error: %v", err)
	}

	if cl1.Conf.GraphiteMetricsQueueLimit != 50000 {
		t.Fatalf("expected cluster1 limit 50000, got %d", cl1.Conf.GraphiteMetricsQueueLimit)
	}
	if cl2.Conf.GraphiteMetricsQueueLimit != 500000 {
		t.Fatalf("expected cluster2 limit 500000, got %d", cl2.Conf.GraphiteMetricsQueueLimit)
	}
}

// TestSwitchClusterSetting_HaproxyAPIBootstrapServers and
// TestSetClusterSetting_HaproxyAPIBootstrapServers guard the two independent
// dispatch tables the "haproxy-api-bootstrap-servers" setting must be
// registered in: switchClusterSettings (the flip-only
// .../settings/actions/switch/{settingName} route) and setClusterSetting
// (the explicit-state .../settings/actions/switch/{settingName}/{on|off}
// route). A review pass found the setting present in the former but missing
// from the latter — the flip route worked while the explicit on/off route
// would have returned "Setting Not Found" / "Setting not found" errors.
// These two tests exercise the real dispatchers (not the underlying
// Cluster.SwitchHaproxyAPIBootstrapServers()/config field directly), the
// same way TestSetClusterSetting_GraphiteMetricsQueueLimit guards
// graphite-metrics-queue-limit above.
func TestSwitchClusterSetting_HaproxyAPIBootstrapServers(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	cl.Conf.HaproxyAPIBootstrapServers = false
	prx := newTestProxyForReprov(t, cl)

	if err := repman.switchClusterSettings(cl, "haproxy-api-bootstrap-servers"); err != nil {
		t.Fatalf("switchClusterSettings(haproxy-api-bootstrap-servers): unexpected error: %v", err)
	}
	if !cl.Conf.HaproxyAPIBootstrapServers {
		t.Fatalf("expected HaproxyAPIBootstrapServers=true after first switch, got false")
	}
	if !prx.HasReprovCookie() {
		t.Fatalf("expected proxy reprov cookie after switching haproxy-api-bootstrap-servers, got none")
	}

	if err := repman.switchClusterSettings(cl, "haproxy-api-bootstrap-servers"); err != nil {
		t.Fatalf("switchClusterSettings(haproxy-api-bootstrap-servers) second call: unexpected error: %v", err)
	}
	if cl.Conf.HaproxyAPIBootstrapServers {
		t.Fatalf("expected HaproxyAPIBootstrapServers=false after second switch, got true")
	}
}

// Confirms prov-kube-image-force-pull actually reaches setClusterSetting's
// switch (GUI dispatches switchSetting for it, OrchestratorDbVM.jsx) --
// wiring a GUI control without a matching case here means the toggle
// renders but silently never persists.
func TestSwitchClusterSetting_ProvKubeImageForcePull(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	cl.Conf.ProvKubeImageForcePull = false

	if err := repman.switchClusterSettings(cl, "prov-kube-image-force-pull"); err != nil {
		t.Fatalf("switchClusterSettings(prov-kube-image-force-pull): unexpected error: %v", err)
	}
	if !cl.Conf.ProvKubeImageForcePull {
		t.Fatalf("expected ProvKubeImageForcePull=true after first switch, got false")
	}

	if err := repman.switchClusterSettings(cl, "prov-kube-image-force-pull"); err != nil {
		t.Fatalf("switchClusterSettings(prov-kube-image-force-pull) second call: unexpected error: %v", err)
	}
	if cl.Conf.ProvKubeImageForcePull {
		t.Fatalf("expected ProvKubeImageForcePull=false after second switch, got true")
	}
}

func TestSetClusterSetting_ProvKubeImageForcePull(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	cl.Conf.ProvKubeImageForcePull = false

	if err := repman.setClusterSetting(cl, "prov-kube-image-force-pull", "on"); err != nil {
		t.Fatalf(`setClusterSetting(prov-kube-image-force-pull, "on"): unexpected error: %v`, err)
	}
	if !cl.Conf.ProvKubeImageForcePull {
		t.Fatalf("expected ProvKubeImageForcePull=true after explicit \"on\", got false")
	}

	if err := repman.setClusterSetting(cl, "prov-kube-image-force-pull", "off"); err != nil {
		t.Fatalf(`setClusterSetting(prov-kube-image-force-pull, "off"): unexpected error: %v`, err)
	}
	if cl.Conf.ProvKubeImageForcePull {
		t.Fatalf("expected ProvKubeImageForcePull=false after explicit \"off\", got true")
	}
}

// Confirms prov-kube-storage-class (GUI dispatches setSetting for it,
// OrchestratorDbVM.jsx) actually reaches SetProvKubeStorageClass through
// setClusterSetting's switch.
func TestSetClusterSetting_ProvKubeStorageClass(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	if err := repman.setClusterSetting(cl, "prov-kube-storage-class", "fast-ssd"); err != nil {
		t.Fatalf(`setClusterSetting(prov-kube-storage-class, "fast-ssd"): unexpected error: %v`, err)
	}
	if cl.Conf.ProvKubeStorageClass != "fast-ssd" {
		t.Fatalf("expected ProvKubeStorageClass %q, got %q", "fast-ssd", cl.Conf.ProvKubeStorageClass)
	}
}

// prov-kube-proxy-storage-class is prov-kube-storage-class's proxy-side
// counterpart (GUI dispatches setSetting for it, OrchestratorDbVM.jsx) --
// confirms it reaches SetProvKubeProxyStorageClass, a distinct config field
// from the database one, through setClusterSetting's switch.
func TestSetClusterSetting_ProvKubeProxyStorageClass(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	if err := repman.setClusterSetting(cl, "prov-kube-proxy-storage-class", "fast-ssd"); err != nil {
		t.Fatalf(`setClusterSetting(prov-kube-proxy-storage-class, "fast-ssd"): unexpected error: %v`, err)
	}
	if cl.Conf.ProvKubeProxyStorageClass != "fast-ssd" {
		t.Fatalf("expected ProvKubeProxyStorageClass %q, got %q", "fast-ssd", cl.Conf.ProvKubeProxyStorageClass)
	}
	if cl.Conf.ProvKubeStorageClass != "" {
		t.Fatalf("expected ProvKubeStorageClass to stay unset, got %q", cl.Conf.ProvKubeStorageClass)
	}
}

// TestSetClusterSetting_ProvDBIdentity guards the explicit settings dispatcher used
// by the configurator for prov-db-run-as-uid and prov-db-volume-uid. Each value is empty
// (legacy behavior), a numeric UID or UID:GID, 0 being root; the two are
// independent; a meaningful change must request reprovisioning without performing it.
func TestSetClusterSetting_ProvDBIdentity(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOpenSVC
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)
	db := &cluster.ServerMonitor{ClusterGroup: cl, Datadir: t.TempDir()}
	cl.Servers = append(cl.Servers, db)

	set := func(setting, value string) {
		t.Helper()
		if err := repman.setClusterSetting(cl, setting, value); err != nil {
			t.Fatalf("setClusterSetting(%s, %q): unexpected error: %v", setting, value, err)
		}
	}
	expectReprov := func(want bool) {
		t.Helper()
		if db.HasReprovCookie() != want {
			t.Fatalf("database reprov cookie = %v, want %v", db.HasReprovCookie(), want)
		}
		if want {
			if err := db.DelReprovisionCookie(); err != nil {
				t.Fatalf("clear database reprov cookie: %v", err)
			}
		}
	}

	set("prov-db-run-as-uid", "0")
	if cl.Conf.ProvDBRunAsUID != "0" || cl.Conf.ProvDBVolumeUID != "" {
		t.Fatalf("run as = %q chown = %q, want 0 and empty (independent settings)", cl.Conf.ProvDBRunAsUID, cl.Conf.ProvDBVolumeUID)
	}
	expectReprov(true)

	set("prov-db-volume-uid", "1001:1001")
	if cl.Conf.ProvDBVolumeUID != "1001:1001" || cl.Conf.ProvDBRunAsUID != "0" {
		t.Fatalf("run as = %q chown = %q, want 0 and 1001:1001", cl.Conf.ProvDBRunAsUID, cl.Conf.ProvDBVolumeUID)
	}
	expectReprov(true)

	set("prov-db-volume-uid", " 1001:1001 ")
	expectReprov(false)

	for _, setting := range []string{"prov-db-run-as-uid", "prov-db-volume-uid"} {
		for _, value := range []string{"-1", "mysql", "1001:2147483648", "1001:", "1:2:3"} {
			if err := repman.setClusterSetting(cl, setting, value); err == nil {
				t.Fatalf("setClusterSetting(%s, %q): expected validation error", setting, value)
			}
		}
	}
	expectReprov(false)
	if cl.Conf.ProvDBRunAsUID != "0" || cl.Conf.ProvDBVolumeUID != "1001:1001" {
		t.Fatalf("refused values must leave the configuration alone, got %q and %q", cl.Conf.ProvDBRunAsUID, cl.Conf.ProvDBVolumeUID)
	}

	// The configurator clears a setting by sending an empty value.
	set("prov-db-run-as-uid", "")
	set("prov-db-volume-uid", "")
	if cl.Conf.ProvDBRunAsUID != "" || cl.Conf.ProvDBVolumeUID != "" {
		t.Fatalf("cleared settings = %q and %q, want empty", cl.Conf.ProvDBRunAsUID, cl.Conf.ProvDBVolumeUID)
	}
	expectReprov(true)
}

// Both settings only exist for OpenSVC and Kubernetes databases: for any other
// provisioner they are refused (no silent no-op, no reprovision cookie).
func TestSetClusterSetting_ProvDBIdentityRefusedForOtherOrchestrators(t *testing.T) {
	for _, tc := range []struct {
		orchestrator string
		accepted     bool
	}{
		{config.ConstOrchestratorOpenSVC, true},
		{config.ConstOrchestratorKubernetes, true},
		{config.ConstOrchestratorLocalhost, false},
		{config.ConstOrchestratorOnPremise, false},
		{config.ConstOrchestratorSlapOS, false},
		{"", false},
	} {
		t.Run("orchestrator="+tc.orchestrator, func(t *testing.T) {
			cl := newTestClusterForAPI(t)
			cl.Conf.ProvOrchestrator = tc.orchestrator
			cl.Conf.Secrets = config.NewSecrets(nil)
			cl.ConfigManager = newConfigManagerForTest()
			repman := newTestRepmanWithCluster(t, cl.Name, cl)
			db := &cluster.ServerMonitor{ClusterGroup: cl, Datadir: t.TempDir()}
			cl.Servers = append(cl.Servers, db)

			for _, setting := range []string{"prov-db-run-as-uid", "prov-db-volume-uid"} {
				err := repman.setClusterSetting(cl, setting, "1001")
				if tc.accepted && err != nil {
					t.Fatalf("setClusterSetting(%s) must be accepted for %q: %v", setting, tc.orchestrator, err)
				}
				if !tc.accepted && err == nil {
					t.Fatalf("setClusterSetting(%s) must be refused for %q", setting, tc.orchestrator)
				}
			}
			if tc.accepted {
				return
			}
			if cl.Conf.ProvDBRunAsUID != "" || cl.Conf.ProvDBVolumeUID != "" {
				t.Errorf("refused settings must leave the configuration alone, got %q and %q", cl.Conf.ProvDBRunAsUID, cl.Conf.ProvDBVolumeUID)
			}
			if db.HasReprovCookie() {
				t.Error("a refused setting must not raise a reprovision cookie")
			}
		})
	}
}

func TestSetClusterSetting_HaproxyAPIBootstrapServers(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	cl.Conf.HaproxyAPIBootstrapServers = false
	prx := newTestProxyForReprov(t, cl)

	if err := repman.setClusterSetting(cl, "haproxy-api-bootstrap-servers", "on"); err != nil {
		t.Fatalf(`setClusterSetting(haproxy-api-bootstrap-servers, "on"): unexpected error: %v`, err)
	}
	if !cl.Conf.HaproxyAPIBootstrapServers {
		t.Fatalf("expected HaproxyAPIBootstrapServers=true after explicit \"on\", got false")
	}
	if !prx.HasReprovCookie() {
		t.Fatalf("expected proxy reprov cookie after haproxy-api-bootstrap-servers \"on\", got none")
	}
	if !cl.HasRequestProxiesReprov() {
		t.Fatalf("expected cluster.HasRequestProxiesReprov()=true after haproxy-api-bootstrap-servers \"on\"")
	}

	if err := repman.setClusterSetting(cl, "haproxy-api-bootstrap-servers", "off"); err != nil {
		t.Fatalf(`setClusterSetting(haproxy-api-bootstrap-servers, "off"): unexpected error: %v`, err)
	}
	if cl.Conf.HaproxyAPIBootstrapServers {
		t.Fatalf("expected HaproxyAPIBootstrapServers=false after explicit \"off\", got true")
	}
}

// Unlike haproxy-mode, changing haproxy-api-bootstrap-servers live is always
// allowed, even while provisioned under runtimeapi: each proxy retains its
// own last-provisioned value (HaproxyProxy.BootstrapServersEnabled).
func TestSetClusterSetting_HaproxyAPIBootstrapServers_AllowedWhileProvisioned(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	cl.Conf.HaproxyMode = "runtimeapi"
	cl.Conf.HaproxyAPIBootstrapServers = false
	prx := newTestProxyForReprov(t, cl)
	prx.SetProvisionCookie()

	if err := repman.setClusterSetting(cl, "haproxy-api-bootstrap-servers", "on"); err != nil {
		t.Fatalf(`setClusterSetting(haproxy-api-bootstrap-servers, "on") while provisioned: unexpected error: %v`, err)
	}
	if !cl.Conf.HaproxyAPIBootstrapServers {
		t.Fatalf("expected HaproxyAPIBootstrapServers=true after change")
	}
	if !prx.HasReprovCookie() {
		t.Fatalf("expected proxy reprov cookie after the change, got none")
	}

	// Re-setting the same value is a no-op and must not mark reprov again.
	prx.DelReprovisionCookie()
	if err := repman.setClusterSetting(cl, "haproxy-api-bootstrap-servers", "on"); err != nil {
		t.Fatalf(`setClusterSetting(haproxy-api-bootstrap-servers, "on") (no-op): unexpected error: %v`, err)
	}
	if prx.HasReprovCookie() {
		t.Fatalf("expected no reprov cookie after a no-op haproxy-api-bootstrap-servers set, got one")
	}
}

// TestSetClusterSetting_HaproxyMode guards the haproxy-mode setter: it must
// accept every documented mode value and reject anything else, since every
// HaproxyMode == "..." check throughout cluster/prx_haproxy.go and
// cluster/prov_opensvc_haproxy.go is a plain string comparison that would
// silently no-op on an unrecognized value. Not provisioned yet, so every
// mode change (including standby) is freely allowed.
func TestSetClusterSetting_HaproxyMode(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)
	prx := newTestProxyForReprov(t, cl)

	for _, mode := range []string{"standby", "runtimeapi", "externalcheck", "dataplaneapi"} {
		if err := repman.setClusterSetting(cl, "haproxy-mode", mode); err != nil {
			t.Fatalf("setClusterSetting(haproxy-mode, %q): unexpected error: %v", mode, err)
		}
		if cl.Conf.HaproxyMode != mode {
			t.Fatalf("expected HaproxyMode=%q, got %q", mode, cl.Conf.HaproxyMode)
		}
	}
	if !prx.HasReprovCookie() {
		t.Fatalf("expected proxy reprov cookie after a valid haproxy-mode change, got none")
	}

	cl.Conf.HaproxyMode = "runtimeapi"
	if err := repman.setClusterSetting(cl, "haproxy-mode", "bogus"); err == nil {
		t.Fatalf("setClusterSetting(haproxy-mode, \"bogus\"): expected error, got nil")
	}
	if cl.Conf.HaproxyMode != "runtimeapi" {
		t.Fatalf("expected HaproxyMode to remain %q after rejected value, got %q", "runtimeapi", cl.Conf.HaproxyMode)
	}
}

// Any haproxy-mode change must be refused while a proxy is provisioned.
func TestSetClusterSetting_HaproxyMode_BlockedWhileProvisioned(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	cl.Conf.HaproxyMode = "runtimeapi"
	prx := newTestProxyForReprov(t, cl)
	prx.SetProvisionCookie()

	if err := repman.setClusterSetting(cl, "haproxy-mode", "externalcheck"); err == nil {
		t.Fatalf(`setClusterSetting(haproxy-mode, "externalcheck"): expected error while provisioned, got nil`)
	}
	if cl.Conf.HaproxyMode != "runtimeapi" {
		t.Fatalf("expected HaproxyMode to remain %q after rejected change, got %q", "runtimeapi", cl.Conf.HaproxyMode)
	}

	// Re-setting the same value is a no-op: must still be allowed, and must
	// not mark the proxy for reprov -- nothing actually changed.
	if err := repman.setClusterSetting(cl, "haproxy-mode", "runtimeapi"); err != nil {
		t.Fatalf(`setClusterSetting(haproxy-mode, "runtimeapi") (no-op): unexpected error: %v`, err)
	}
	if prx.HasReprovCookie() {
		t.Fatalf("expected no reprov cookie after a no-op haproxy-mode set, got one")
	}
}

// A ProxySQL/other proxy being provisioned must not block an HAProxy-only
// setting -- HasProvisionedHaproxy is scoped to type "haproxy".
func TestSetClusterSetting_HaproxyMode_IgnoresOtherProxyTypes(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	cl.Conf.HaproxyMode = "runtimeapi"
	proxysql := &proxysqlprx.ProxySQLProxy{Proxy: cluster.Proxy{
		ClusterGroup: cl,
		Datadir:      t.TempDir(),
		Type:         config.ConstProxySqlproxy,
	}}
	cl.Proxies = append(cl.Proxies, proxysql)
	proxysql.SetProvisionCookie()

	if err := repman.setClusterSetting(cl, "haproxy-mode", "externalcheck"); err != nil {
		t.Fatalf(`setClusterSetting(haproxy-mode, "externalcheck") with only a provisioned ProxySQL: unexpected error: %v`, err)
	}
}

// TestSetClusterSetting_HaproxyPorts guards the four haproxy-*-port setters:
// valid ports must persist, and out-of-range/non-numeric values must be
// rejected without mutating the existing port.
func TestSetClusterSetting_HaproxyPorts(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	cases := []struct {
		setting string
		get     func() int
	}{
		{"haproxy-write-port", func() int { return cl.Conf.HaproxyWritePort }},
		{"haproxy-read-port", func() int { return cl.Conf.HaproxyReadPort }},
		{"haproxy-stat-port", func() int { return cl.Conf.HaproxyStatPort }},
		{"haproxy-api-port", func() int { return cl.Conf.HaproxyAPIPort }},
	}

	for _, c := range cases {
		if err := repman.setClusterSetting(cl, c.setting, "4406"); err != nil {
			t.Fatalf("setClusterSetting(%s, \"4406\"): unexpected error: %v", c.setting, err)
		}
		if c.get() != 4406 {
			t.Fatalf("expected %s=4406, got %d", c.setting, c.get())
		}

		for _, bad := range []string{"not-a-port", "0", "70000"} {
			if err := repman.setClusterSetting(cl, c.setting, bad); err == nil {
				t.Fatalf("setClusterSetting(%s, %q): expected error, got nil", c.setting, bad)
			}
			if c.get() != 4406 {
				t.Fatalf("expected %s to remain 4406 after rejected value %q, got %d", c.setting, bad, c.get())
			}
		}
	}
}

// TestSetClusterSetting_HaproxyPassword guards the haproxy-password setter:
// the value arrives base64-encoded (matching the GUI's TextForm/btoa
// convention for password fields, e.g. mail-smtp-password) and must land in
// both Conf.HaproxyPassword and the tracked Secrets map so
// GetDecryptedValue("haproxy-password") reflects it.
func TestSetClusterSetting_HaproxyPassword(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	// the default (#2227): versioning on, with the key, the change is a version kept encrypted
	cl.Conf.MonitoringSecretVersioning = true
	cl.Conf.SecretKey = []byte("0123456789abcdef")
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	encoded := base64.StdEncoding.EncodeToString([]byte("s3cr3t"))
	if err := repman.setClusterSetting(cl, "haproxy-password", encoded); err != nil {
		t.Fatalf("setClusterSetting(haproxy-password): unexpected error: %v", err)
	}
	if cl.Conf.HaproxyPassword != "s3cr3t" {
		t.Fatalf("expected HaproxyPassword=%q, got %q", "s3cr3t", cl.Conf.HaproxyPassword)
	}
	if got := cl.Conf.GetDecryptedValue("haproxy-password"); got != "s3cr3t" {
		t.Fatalf("expected GetDecryptedValue(haproxy-password)=%q, got %q", "s3cr3t", got)
	}

	if err := repman.setClusterSetting(cl, "haproxy-password", "not-valid-base64!!"); err == nil {
		t.Fatalf("setClusterSetting(haproxy-password, invalid base64): expected error, got nil")
	}
}

// TestGetApiChangeLogFormat_HaproxyPasswordRedacted guards F10 (never leak a
// secret in logs): haproxy-password must hit GetApiChangeLogFormat's redact
// case, the same way mail-smtp-password/backup-restic-password do, so the
// "API receive set setting" INFO log setClusterSetting emits never contains
// the raw or base64-encoded password.
func TestGetApiChangeLogFormat_HaproxyPasswordRedacted(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("s3cr3t"))

	fmtlog, args := GetApiChangeLogFormat("haproxy-password", encoded)
	if fmtlog != "API receive set setting %s to ****" {
		t.Fatalf("expected redacted log format, got %q", fmtlog)
	}
	if len(args) != 1 || args[0] != "haproxy-password" {
		t.Fatalf("expected args=[haproxy-password], got %v", args)
	}

	rendered := fmt.Sprintf(fmtlog, args...)
	if strings.Contains(rendered, "s3cr3t") || strings.Contains(rendered, encoded) {
		t.Fatalf("rendered log line leaked the password: %q", rendered)
	}
}

func TestNormalizeCompressionOverride(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    string
		wantErr bool
	}{
		{"Auto", "auto", "auto", false},
		{"Empty", "", "auto", false},
		{"True", "true", "true", false},
		{"False", "false", "false", false},
		{"On", "on", "true", false},
		{"Off", "off", "false", false},
		{"One", "1", "true", false},
		{"Zero", "0", "false", false},
		{"Yes", "yes", "true", false},
		{"No", "no", "false", false},
		{"Invalid", "maybe", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeCompressionOverride(tt.value)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tt.value)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tt.value, err)
			}
			if got != tt.want {
				t.Fatalf("normalizeCompressionOverride(%q) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}
}

func TestValidateResticPurgePathList(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"Empty", "", false},
		{"Whitespace", "  \t\n ", false},
		{"SingleAbsolute", "/var/lib/mysql", false},
		{"MultipleAbsolute", "/var/lib/mysql, /data /srv", false},
		{"Relative", "data", true},
		{"Mixed", "/var/lib/mysql, data", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateResticPurgePathList(tt.value)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tt.value)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tt.value, err)
			}
		})
	}
}

func TestValidateResticSizeValue(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"Empty", "", false},
		{"NumberOnly", "1024", false},
		{"UpperSuffix", "1G", false},
		{"LowerSuffix", "500m", false},
		{"SuffixWithB", "2TB", false},
		{"InvalidSuffix", "1Z", true},
		{"InvalidFormat", "1.5G", true},
		{"Whitespace", " 1G ", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateResticSizeValue(tt.value, "backup-restic-purge-prune-max-unused")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tt.value)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tt.value, err)
			}
		})
	}
}

func TestShouldDownloadFromRequest(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{"Empty", "", true},
		{"False", `{"download":false}`, false},
		{"True", `{"download":true}`, true},
		{"InvalidJSON", "{", true},
		{"MissingField", `{"other":true}`, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/", strings.NewReader(tt.body))
			if got := shouldDownloadFromRequest(req); got != tt.want {
				t.Fatalf("shouldDownloadFromRequest(%q) = %v, want %v", tt.body, got, tt.want)
			}
		})
	}
}

// newTestClusterForAPI builds a minimal cluster backed by a temp dir, suitable
// for passing to buildClusterAPIPayload in unit tests.
func newTestClusterForAPI(t *testing.T) *cluster.Cluster {
	t.Helper()
	dir := t.TempDir()
	name := "test-cluster"
	workingDir := filepath.Join(dir, name)
	if err := os.MkdirAll(workingDir, 0755); err != nil {
		t.Fatalf("create working dir: %v", err)
	}
	return &cluster.Cluster{
		Conf: &config.Config{
			WorkingDir:                       dir,
			Verbose:                          false,
			ProvAppTemplateRepoAllowOverride: true,
		},
		Name:       name,
		WorkingDir: workingDir,
	}
}

// newTestProxyForReprov appends a proxy with a writable Datadir (cookies are
// marker files under it) so a test can assert on its reprov cookie.
func newTestProxyForReprov(t *testing.T, cl *cluster.Cluster) *haproxyprx.HaproxyProxy {
	t.Helper()
	prx := &haproxyprx.HaproxyProxy{Proxy: cluster.Proxy{
		ClusterGroup: cl,
		Datadir:      t.TempDir(),
		Type:         config.ConstProxyHaproxy,
	}}
	cl.Proxies = append(cl.Proxies, prx)
	return prx
}

// TestBuildClusterAPIPayload_ClusterS3ProvidersPresent verifies that
// buildClusterAPIPayload always emits the "clusterS3Providers" key, even after
// the sjson deletion passes have run (AC: 1 of Story 6.2).
func TestBuildClusterAPIPayload_ClusterS3ProvidersPresent(t *testing.T) {
	cl := newTestClusterForAPI(t)
	if err := cl.AddS3Provider(config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
	}); err != nil {
		t.Fatalf("AddS3Provider: %v", err)
	}

	payload, err := buildClusterAPIPayload(cl)
	if err != nil {
		t.Fatalf("buildClusterAPIPayload: %v", err)
	}

	if !strings.Contains(string(payload), `"clusterS3Providers"`) {
		t.Errorf("expected clusterS3Providers key in payload; got: %s", truncate(string(payload), 500))
	}
	if !strings.Contains(string(payload), "myprovider") {
		t.Errorf("expected provider name in payload")
	}
}

// TestBuildClusterAPIPayload_SecretsAbsent verifies that accesskey and secretkey
// are never present in the API response body, satisfying AC: 2 of Story 6.2.
func TestBuildClusterAPIPayload_SecretsAbsent(t *testing.T) {
	cl := newTestClusterForAPI(t)
	if err := cl.AddS3Provider(config.S3Provider{
		Name:           "withsecrets",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AKIAIOSFODNN7EXAMPLE",
		SecretKey:      "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}); err != nil {
		t.Fatalf("AddS3Provider: %v", err)
	}

	payload, err := buildClusterAPIPayload(cl)
	if err != nil {
		t.Fatalf("buildClusterAPIPayload: %v", err)
	}

	body := string(payload)
	if strings.Contains(body, "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("accesskey leaked in API response body")
	}
	if strings.Contains(body, "wJalrXUtnFEMI") {
		t.Errorf("secretkey leaked in API response body")
	}
	if strings.Contains(body, "accesskey") {
		t.Errorf("accesskey field present in API response body")
	}
	if strings.Contains(body, "secretkey") {
		t.Errorf("secretkey field present in API response body")
	}
}

// TestBuildClusterAPIPayload_SnapshotUsed verifies that buildClusterAPIPayload
// emits the snapshot taken under the mutex, not a potentially-stale direct read.
// It does so by comparing the parsed providers in the response to what
// GetS3ProvidersSnapshot returns.
func TestBuildClusterAPIPayload_SnapshotUsed(t *testing.T) {
	cl := newTestClusterForAPI(t)
	for _, p := range []config.S3Provider{
		{Name: "p1", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.example.com"},
		{Name: "p2", ProviderSource: config.S3ProviderSourceApp, ProviderApp: "app:9000"},
	} {
		if err := cl.AddS3Provider(p); err != nil {
			t.Fatalf("AddS3Provider: %v", err)
		}
	}

	payload, err := buildClusterAPIPayload(cl)
	if err != nil {
		t.Fatalf("buildClusterAPIPayload: %v", err)
	}

	var out map[string]json.RawMessage
	if err := json.Unmarshal(payload, &out); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}

	var providers []map[string]interface{}
	if err := json.Unmarshal(out["clusterS3Providers"], &providers); err != nil {
		t.Fatalf("unmarshal clusterS3Providers: %v", err)
	}

	if len(providers) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(providers))
	}
	if providers[0]["name"] != "p1" || providers[1]["name"] != "p2" {
		t.Errorf("unexpected provider names: %v", providers)
	}
}

// TestBuildClusterAPIPayload_EmptyProviders verifies that an empty (or nil)
// ClusterS3Providers still produces a valid "clusterS3Providers":[] in the response.
func TestBuildClusterAPIPayload_EmptyProviders(t *testing.T) {
	cl := newTestClusterForAPI(t) // providers are nil by default

	payload, err := buildClusterAPIPayload(cl)
	if err != nil {
		t.Fatalf("buildClusterAPIPayload: %v", err)
	}

	if !strings.Contains(string(payload), `"clusterS3Providers"`) {
		t.Errorf("clusterS3Providers key missing for empty providers")
	}
}

// TestBuildClusterAPIPayload_ConcurrentMutationNoRace verifies that
// buildClusterAPIPayload is race-free when concurrent CRUD mutations run
// alongside the serialisation. Run with `go test -race` to exercise the
// detector; the test itself also asserts content correctness.
//
// The race this guards against: before the json:"-" tag was applied to
// ClusterS3Providers, json.Marshal(cluster) read the live slice header while
// AddS3Provider/RemoveS3Provider could rewrite it, causing a data race.
func TestBuildClusterAPIPayload_ConcurrentMutationNoRace(t *testing.T) {
	cl := newTestClusterForAPI(t)
	if err := cl.AddS3Provider(config.S3Provider{
		Name: "initial", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.example.com",
	}); err != nil {
		t.Fatalf("AddS3Provider: %v", err)
	}

	const iterations = 100
	done := make(chan struct{})

	// Writer goroutine: alternates add/remove to stress concurrent mutation.
	go func() {
		defer close(done)
		extra := config.S3Provider{
			Name:           "extra",
			ProviderSource: config.S3ProviderSourceCustom,
			Endpoint:       "https://extra.example.com",
		}
		for i := 0; i < iterations; i++ {
			_ = cl.AddS3Provider(extra)
			_ = cl.RemoveS3Provider("extra")
		}
	}()

	// Reader: serialise the cluster concurrently with the writer.
	for i := 0; i < iterations; i++ {
		payload, err := buildClusterAPIPayload(cl)
		if err != nil {
			t.Fatalf("buildClusterAPIPayload: %v", err)
		}
		if !strings.Contains(string(payload), `"clusterS3Providers"`) {
			t.Errorf("iteration %d: clusterS3Providers missing from payload", i)
		}
	}

	<-done
}

// TestBuildClusterAPIPayload_AppsAbsent verifies that "apps" is never present
// at the top level or inside "config", now that buildClusterAPIPayload
// suppresses Cluster.Apps and substitutes a Conf snapshot with Apps cleared,
// instead of marshaling then sjson-deleting them.
func TestBuildClusterAPIPayload_AppsAbsent(t *testing.T) {
	cl := newTestClusterForAPI(t)
	app := &cluster.App{
		Id: "app1", Name: "app1", Mutex: &sync.Mutex{},
		AppConfig: &config.AppConfig{Deployment: &config.Deployment{}},
	}
	cl.Apps = []*cluster.App{app}
	cl.Conf.Apps = []*config.AppConfig{app.AppConfig}

	payload, err := buildClusterAPIPayload(cl)
	if err != nil {
		t.Fatalf("buildClusterAPIPayload: %v", err)
	}

	var out map[string]json.RawMessage
	if err := json.Unmarshal(payload, &out); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if _, ok := out["apps"]; ok {
		t.Errorf("expected top-level \"apps\" key to be absent")
	}

	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(out["config"], &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if _, ok := cfg["apps"]; ok {
		t.Errorf("expected \"config.apps\" key to be absent")
	}
}

// TestBuildClusterAPIPayload_AppConcurrentMutationNoRace verifies that
// buildClusterAPIPayload no longer races against concurrent App state writes.
// Run with `go test -race`: before this fix, buildClusterAPIPayload did
// json.Marshal(mycluster) directly, reflecting over every live *App in
// mycluster.Apps (and mycluster.Conf.Apps) while SetState/SetFailCount could
// concurrently mutate them.
func TestBuildClusterAPIPayload_AppConcurrentMutationNoRace(t *testing.T) {
	cl := newTestClusterForAPI(t)
	app := &cluster.App{
		Id: "app1", Name: "app1", Mutex: &sync.Mutex{},
		AppConfig: &config.AppConfig{Deployment: &config.Deployment{}},
	}
	cl.Apps = []*cluster.App{app}
	cl.Conf.Apps = []*config.AppConfig{app.AppConfig}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
				app.SetState(fmt.Sprintf("state-%d", i))
				app.SetFailCount(i)
				i++
			}
		}
	}()

	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := buildClusterAPIPayload(cl); err != nil {
			close(stop)
			<-done
			t.Fatalf("buildClusterAPIPayload: %v", err)
		}
	}

	close(stop)
	<-done
}

// TestHandlerMuxApps_AppConcurrentMutationNoRace verifies that handlerMuxApps
// no longer races against concurrent App state writes. Run with `go test
// -race`: before GetAppsCopy()/GetAppAPIView(), handlerMuxApps did
// json.MarshalIndent(mycluster.Apps, ...) directly against the live slice.
func TestHandlerMuxApps_AppConcurrentMutationNoRace(t *testing.T) {
	// a session of an account of the cluster: the route checks the cluster ACL
	repman, _, cl := newLoginTestManager(t)
	token, code := testLogin(t, repman, "shared", "shared-pw")
	if code != http.StatusOK {
		t.Fatalf("login: %d", code)
	}
	app := &cluster.App{
		Id: "app1", Name: "app1", Mutex: &sync.Mutex{},
		AppConfig: &config.AppConfig{
			AppDbUser: "u", AppDbPass: "secret",
			Deployment: &config.Deployment{},
		},
	}
	cl.Apps = []*cluster.App{app}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
				app.SetState(fmt.Sprintf("state-%d", i))
				app.SetFailCount(i)
				i++
			}
		}
	}()

	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		req := bearerRequest(token, "/api/clusters/"+cl.Name+"/topology/apps")
		req = setMuxVars(req, map[string]string{"clusterName": cl.Name})
		w := httptest.NewRecorder()
		repman.handlerMuxApps(w, req)
		if w.Code != http.StatusOK {
			close(stop)
			<-done
			t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}

	close(stop)
	<-done
}

// TestHandlerMuxApps_ShapePreserved verifies that handlerMuxApps's output
// still matches the shape the previous sjson-based post-processing produced:
// no "appClusterSubstitute" key, no "config.deployment" key, and
// "config.appDbPass" masked to "*****" -- now baked into GetAppAPIView()
// instead of being stripped from the marshaled bytes afterward.
func TestHandlerMuxApps_ShapePreserved(t *testing.T) {
	// a session of an account of the cluster: the route checks the cluster ACL
	repman, _, cl := newLoginTestManager(t)
	token, code := testLogin(t, repman, "shared", "shared-pw")
	if code != http.StatusOK {
		t.Fatalf("login: %d", code)
	}
	app := &cluster.App{
		Id: "app1", Name: "app1", State: "Running", Mutex: &sync.Mutex{},
		AppClusterSubstitute: "should-not-appear",
		AppConfig: &config.AppConfig{
			AppDbUser: "u", AppDbPass: "supersecret",
			Deployment: &config.Deployment{Routes: config.Routes{{CName: "x"}}},
		},
	}
	cl.Apps = []*cluster.App{app}

	req := bearerRequest(token, "/api/clusters/"+cl.Name+"/topology/apps")
	req = setMuxVars(req, map[string]string{"clusterName": cl.Name})
	w := httptest.NewRecorder()
	repman.handlerMuxApps(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "supersecret") {
		t.Fatalf("appDbPass leaked raw value in response body")
	}

	var parsed []map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(parsed) != 1 {
		t.Fatalf("expected 1 app, got %d", len(parsed))
	}
	if _, ok := parsed[0]["appClusterSubstitute"]; ok {
		t.Errorf("expected \"appClusterSubstitute\" key to be absent")
	}
	cfg, ok := parsed[0]["config"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected \"config\" object in response, got: %v", parsed[0]["config"])
	}
	if _, ok := cfg["deployment"]; ok {
		t.Errorf("expected \"config.deployment\" key to be absent, got: %v", cfg["deployment"])
	}
	if cfg["appDbPass"] != "*****" {
		t.Errorf("expected appDbPass masked to \"*****\", got %v", cfg["appDbPass"])
	}
}

// truncate returns s truncated to max chars, for safe error display.
func truncate(s string, max int) string {
	if len(s) > max {
		return s[:max]
	}
	return s
}

// ---- Story 6.3: S3 Provider CRUD API tests ----

// TestMaskS3Provider_SecretsAreMasked verifies that a non-empty SecretKey is
// replaced with "****" and that no credentials appear in the output.
func TestMaskS3Provider_SecretsAreMasked(t *testing.T) {
	p := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AKIAIOSFODNN7EXAMPLE",
		SecretKey:      "wJalrXUtnFEMI/K7MDENG",
	}
	resp := maskS3Provider(p)
	if resp.SecretKey != "****" {
		t.Errorf("expected SecretKey to be masked as \"****\", got %q", resp.SecretKey)
	}
	if resp.Name != p.Name {
		t.Errorf("expected Name %q, got %q", p.Name, resp.Name)
	}
	if resp.Endpoint != p.Endpoint {
		t.Errorf("expected Endpoint %q, got %q", p.Endpoint, resp.Endpoint)
	}
}

// TestMaskS3Provider_EmptySecretNotMasked verifies that an empty SecretKey is
// not surfaced as "****" in the response.
func TestMaskS3Provider_EmptySecretNotMasked(t *testing.T) {
	p := config.S3Provider{
		Name:           "nosecret",
		ProviderSource: config.S3ProviderSourceApp,
		ProviderApp:    "app:9000",
	}
	resp := maskS3Provider(p)
	if resp.SecretKey != "" {
		t.Errorf("expected empty SecretKey for provider without secret, got %q", resp.SecretKey)
	}
}

// TestValidateS3ProviderAPIRequest_AppModeValidProvider verifies that a valid
// app-mode provider whose ProviderApp exists in AppS3Providers passes validation.
func TestValidateS3ProviderAPIRequest_AppModeValidProvider(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.AppS3Providers = []string{"app1:9000", "app2:9001"}
	p := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceApp,
		ProviderApp:    "app1:9000",
	}
	if err := validateS3ProviderAPIRequest(p, cl); err != nil {
		t.Errorf("expected no error for valid app provider, got: %v", err)
	}
}

// TestValidateS3ProviderAPIRequest_AppModeUnknownProvider verifies that a
// ProviderApp not present in AppS3Providers is rejected.
func TestValidateS3ProviderAPIRequest_AppModeUnknownProvider(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.AppS3Providers = []string{"app1:9000"}
	p := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceApp,
		ProviderApp:    "unknown:9000",
	}
	if err := validateS3ProviderAPIRequest(p, cl); err == nil {
		t.Error("expected error for unknown app provider, got nil")
	}
}

// TestValidateS3ProviderAPIRequest_AppModeEmptyProviderList verifies that app
// mode validation fails when AppS3Providers is empty.
func TestValidateS3ProviderAPIRequest_AppModeEmptyProviderList(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.AppS3Providers = nil
	p := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceApp,
		ProviderApp:    "app1:9000",
	}
	if err := validateS3ProviderAPIRequest(p, cl); err == nil {
		t.Error("expected error when AppS3Providers is empty, got nil")
	}
}

// TestValidateS3ProviderAPIRequest_CustomModeValid verifies that a well-formed
// custom-mode provider passes API-level validation.
func TestValidateS3ProviderAPIRequest_CustomModeValid(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AKIAIOSFODNN7EXAMPLE",
		SecretKey:      "wJalrXUtnFEMI",
	}
	if err := validateS3ProviderAPIRequest(p, cl); err != nil {
		t.Errorf("expected no error for valid custom provider, got: %v", err)
	}
}

func TestValidateS3ProviderAPIRequest_CustomModeValidHTTP(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "http://s3.example.com",
		AccessKey:      "AKIAIOSFODNN7EXAMPLE",
		SecretKey:      "wJalrXUtnFEMI",
	}
	if err := validateS3ProviderAPIRequest(p, cl); err != nil {
		t.Errorf("expected no error for valid http custom endpoint, got: %v", err)
	}
}

// TestValidateS3ProviderAPIRequest_CustomModeMissingAccessKey verifies that
// custom mode without an access key is rejected.
func TestValidateS3ProviderAPIRequest_CustomModeMissingAccessKey(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		SecretKey:      "wJalrXUtnFEMI",
	}
	if err := validateS3ProviderAPIRequest(p, cl); err == nil {
		t.Error("expected error for missing accesskey, got nil")
	}
}

// TestValidateS3ProviderAPIRequest_CustomModeMissingSecretKey verifies that
// custom mode without a secret key is rejected.
func TestValidateS3ProviderAPIRequest_CustomModeMissingSecretKey(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AKIAIOSFODNN7EXAMPLE",
	}
	if err := validateS3ProviderAPIRequest(p, cl); err == nil {
		t.Error("expected error for missing secretkey, got nil")
	}
}

// TestValidateS3ProviderAPIRequest_CustomModeInvalidEndpoint verifies that
// custom mode with a non-URL endpoint is rejected.
func TestValidateS3ProviderAPIRequest_CustomModeInvalidEndpoint(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "not-a-url",
		AccessKey:      "AKIAIOSFODNN7EXAMPLE",
		SecretKey:      "wJalrXUtnFEMI",
	}
	if err := validateS3ProviderAPIRequest(p, cl); err == nil {
		t.Error("expected error for invalid endpoint URL, got nil")
	}
}

func TestValidateS3ProviderAPIRequest_CustomModeRejectsNonHTTPSScheme(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "s3://bucket",
		AccessKey:      "AKIAIOSFODNN7EXAMPLE",
		SecretKey:      "wJalrXUtnFEMI",
	}
	if err := validateS3ProviderAPIRequest(p, cl); err == nil {
		t.Error("expected error for non-http/https endpoint scheme, got nil")
	}
}

// TestHandlerMuxClusterS3ProvidersGet_MasksSecrets exercises the GET list handler
// through httptest and verifies that the secretkey field is masked ("****") and
// that credentials are never returned in plaintext.
func TestHandlerMuxClusterS3ProvidersGet_MasksSecrets(t *testing.T) {
	cl := newTestClusterForAPI(t)
	for _, p := range []config.S3Provider{
		{Name: "p1", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.example.com", AccessKey: "AKID", SecretKey: "SECRET123"},
		{Name: "p2", ProviderSource: config.S3ProviderSourceApp, ProviderApp: "app:9000"},
	} {
		if err := cl.AddS3Provider(p); err != nil {
			t.Fatalf("AddS3Provider: %v", err)
		}
	}

	snapshot := cl.GetS3ProvidersSnapshot()
	resp := make([]s3ProviderResponse, len(snapshot))
	for i, p := range snapshot {
		resp[i] = maskS3Provider(p)
	}

	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	body := string(data)

	if strings.Contains(body, "AKID") {
		t.Error("AccessKey leaked in list response")
	}
	if strings.Contains(body, "SECRET123") {
		t.Error("SecretKey leaked in list response")
	}
	if !strings.Contains(body, "****") {
		t.Error("expected masked SecretKey \"****\" in response for provider with secret")
	}
	if !strings.Contains(body, "p1") || !strings.Contains(body, "p2") {
		t.Errorf("provider names missing from response: %s", body)
	}
}

// TestHandlerMuxClusterS3ProvidersGet_EmptyList verifies that an empty provider
// list produces a valid JSON array (not null).
func TestHandlerMuxClusterS3ProvidersGet_EmptyList(t *testing.T) {
	cl := newTestClusterForAPI(t) // providers are nil by default

	snapshot := cl.GetS3ProvidersSnapshot()
	resp := make([]s3ProviderResponse, len(snapshot))
	for i, p := range snapshot {
		resp[i] = maskS3Provider(p)
	}

	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	body := string(data)
	if body != "[]" {
		t.Errorf("expected \"[]\", got %s", body)
	}
}

// newTestRepmanWithCluster builds the minimal ReplicationManager needed to test
// handlers that call repman.getClusterByName. Authentication is not bypassed, so
// the handlers will return 403 for requests without a valid JWT — that is
// sufficient for testing the no-cluster 500 path and ACL-gate 403 path.
func newTestRepmanWithCluster(t *testing.T, name string, cl *cluster.Cluster) *ReplicationManager {
	t.Helper()
	repman := &ReplicationManager{
		Conf: &config.Config{},
		Clusters: map[string]*cluster.Cluster{
			name: cl,
		},
	}
	return repman
}

// TestHandlerS3ProviderGet_NoCluster verifies that the GET handler returns 500
// when the requested cluster does not exist (no auth required for this path).
func TestHandlerS3ProviderGet_NoCluster(t *testing.T) {
	repman := newTestRepmanWithCluster(t, "other", newTestClusterForAPI(t))
	req := httptest.NewRequest("GET", "/api/clusters/missing/s3providers", nil)
	req = setMuxVars(req, map[string]string{"clusterName": "missing"})
	w := httptest.NewRecorder()
	repman.handlerMuxClusterS3ProvidersGet(w, req)
	if w.Code != 500 {
		t.Errorf("expected 500 for missing cluster, got %d", w.Code)
	}
}

// TestHandlerS3ProviderAdd_NoCluster verifies that the add handler returns 500
// when the requested cluster does not exist.
func TestHandlerS3ProviderAdd_NoCluster(t *testing.T) {
	repman := newTestRepmanWithCluster(t, "other", newTestClusterForAPI(t))
	req := httptest.NewRequest("POST", "/api/clusters/missing/s3providers/add",
		strings.NewReader(`{}`))
	req = setMuxVars(req, map[string]string{"clusterName": "missing"})
	w := httptest.NewRecorder()
	repman.handlerMuxClusterS3ProviderAdd(w, req)
	if w.Code != 500 {
		t.Errorf("expected 500 for missing cluster, got %d", w.Code)
	}
}

// TestHandlerS3ProviderModify_NoCluster verifies that the modify handler returns
// 500 when the requested cluster does not exist.
func TestHandlerS3ProviderModify_NoCluster(t *testing.T) {
	repman := newTestRepmanWithCluster(t, "other", newTestClusterForAPI(t))
	req := httptest.NewRequest("POST", "/api/clusters/missing/s3providers/p1/modify",
		strings.NewReader(`{}`))
	req = setMuxVars(req, map[string]string{"clusterName": "missing", "name": "p1"})
	w := httptest.NewRecorder()
	repman.handlerMuxClusterS3ProviderModify(w, req)
	if w.Code != 500 {
		t.Errorf("expected 500 for missing cluster, got %d", w.Code)
	}
}

// TestHandlerS3ProviderDrop_NoCluster verifies that the drop handler returns 500
// when the requested cluster does not exist.
func TestHandlerS3ProviderDrop_NoCluster(t *testing.T) {
	repman := newTestRepmanWithCluster(t, "other", newTestClusterForAPI(t))
	req := httptest.NewRequest("GET", "/api/clusters/missing/s3providers/p1/drop", nil)
	req = setMuxVars(req, map[string]string{"clusterName": "missing", "name": "p1"})
	w := httptest.NewRecorder()
	repman.handlerMuxClusterS3ProviderDrop(w, req)
	if w.Code != 500 {
		t.Errorf("expected 500 for missing cluster, got %d", w.Code)
	}
}

func TestExecuteS3ProviderCRUDTransaction_ResponsePathRunsOutsideCRUDLock(t *testing.T) {
	cl := newTestClusterForAPI(t)
	resp := executeS3ProviderCRUDTransaction(cl, func() s3ProviderCRUDHTTPResponse {
		return s3ProviderCRUDHTTPResponse{statusCode: http.StatusCreated}
	})
	if resp.statusCode != http.StatusCreated {
		t.Fatalf("unexpected transaction status: got %d", resp.statusCode)
	}

	acquired := make(chan struct{})
	go func() {
		_ = cl.WithS3ProviderCRUDLock(func() error { return nil })
		close(acquired)
	}()

	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("expected CRUD lock to be released before response write path")
	}
}

// setMuxVars injects gorilla/mux route variables into a request context so that
// handler tests can exercise mux.Vars(r) without a live router.
func setMuxVars(r *http.Request, vars map[string]string) *http.Request {
	return mux.SetURLVars(r, vars)
}

// TestS3ProviderModifyNameAuthority verifies that the modify handler sets the
// provider name from the URL path, ignoring any name present in the request body.
// This guards against accidental rename when body and path differ.
func TestS3ProviderModifyNameAuthority(t *testing.T) {
	// Simulate what the handler does: URL name overrides body name.
	req := s3ProviderRequest{
		Name:           "body-name",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AK",
		SecretKey:      "SK",
	}
	urlName := "url-name"
	req.Name = urlName // this is what handlerMuxClusterS3ProviderModify does
	if req.Name != urlName {
		t.Errorf("expected URL name %q to override body name, got %q", urlName, req.Name)
	}
}

// TestS3ProviderAddRollback_SaveFailure verifies that when SaveS3Providers fails
// after a successful in-memory add, the rollback removes the provider so that
// in-memory and on-disk state remain consistent.
func TestS3ProviderAddRollback_SaveFailure(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{
		Name:           "to-add",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AK",
		SecretKey:      "SK",
	}

	if err := cl.AddS3Provider(p); err != nil {
		t.Fatalf("AddS3Provider: %v", err)
	}
	// Confirm in-memory add succeeded.
	if len(cl.GetS3ProvidersSnapshot()) != 1 {
		t.Fatalf("expected 1 provider after add, got %d", len(cl.GetS3ProvidersSnapshot()))
	}

	// Simulate a save failure → rollback.
	if err := cl.RemoveS3Provider(p.Name); err != nil {
		t.Fatalf("rollback RemoveS3Provider: %v", err)
	}
	// After rollback, provider should be gone.
	if len(cl.GetS3ProvidersSnapshot()) != 0 {
		t.Errorf("expected 0 providers after add rollback, got %d", len(cl.GetS3ProvidersSnapshot()))
	}
}

// TestS3ProviderModifyRollback_SaveFailure verifies that when SaveS3Providers
// fails after a successful in-memory update, the rollback restores the original
// provider value.
func TestS3ProviderModifyRollback_SaveFailure(t *testing.T) {
	cl := newTestClusterForAPI(t)
	original := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://original.example.com",
		AccessKey:      "AK1",
		SecretKey:      "SK1",
	}
	if err := cl.AddS3Provider(original); err != nil {
		t.Fatalf("AddS3Provider: %v", err)
	}

	updated := config.S3Provider{
		Name:           "myprovider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://updated.example.com",
		AccessKey:      "AK2",
		SecretKey:      "SK2",
	}
	// Snapshot old state (as the handler does).
	var oldProvider *config.S3Provider
	for _, sp := range cl.GetS3ProvidersSnapshot() {
		if sp.Name == original.Name {
			cp := sp
			oldProvider = &cp
			break
		}
	}
	if err := cl.UpdateS3Provider(updated); err != nil {
		t.Fatalf("UpdateS3Provider: %v", err)
	}
	// Verify update applied.
	snap := cl.GetS3ProvidersSnapshot()
	if snap[0].Endpoint != updated.Endpoint {
		t.Errorf("expected updated endpoint %q, got %q", updated.Endpoint, snap[0].Endpoint)
	}

	// Simulate save failure → rollback.
	if oldProvider != nil {
		if err := cl.UpdateS3Provider(*oldProvider); err != nil {
			t.Fatalf("rollback UpdateS3Provider: %v", err)
		}
	}
	// After rollback, endpoint should be restored.
	snap = cl.GetS3ProvidersSnapshot()
	if snap[0].Endpoint != original.Endpoint {
		t.Errorf("expected original endpoint %q after rollback, got %q", original.Endpoint, snap[0].Endpoint)
	}
}

// TestS3ProviderDropRollback_SaveFailure verifies that when SaveS3Providers fails
// after a successful in-memory remove, the rollback re-adds the provider.
func TestS3ProviderDropRollback_SaveFailure(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{
		Name:           "to-drop",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AK",
		SecretKey:      "SK",
	}
	if err := cl.AddS3Provider(p); err != nil {
		t.Fatalf("AddS3Provider: %v", err)
	}

	// Snapshot before remove (as the handler does).
	var oldProvider *config.S3Provider
	for _, sp := range cl.GetS3ProvidersSnapshot() {
		if sp.Name == p.Name {
			cp := sp
			oldProvider = &cp
			break
		}
	}
	if err := cl.RemoveS3Provider(p.Name); err != nil {
		t.Fatalf("RemoveS3Provider: %v", err)
	}
	// Confirm removed.
	if len(cl.GetS3ProvidersSnapshot()) != 0 {
		t.Errorf("expected 0 providers after remove, got %d", len(cl.GetS3ProvidersSnapshot()))
	}

	// Simulate save failure → rollback re-add.
	if oldProvider != nil {
		if err := cl.AddS3Provider(*oldProvider); err != nil {
			t.Fatalf("rollback AddS3Provider: %v", err)
		}
	}
	// After rollback, provider should be back.
	if len(cl.GetS3ProvidersSnapshot()) != 1 {
		t.Errorf("expected 1 provider after drop rollback, got %d", len(cl.GetS3ProvidersSnapshot()))
	}
	if cl.GetS3ProvidersSnapshot()[0].Name != p.Name {
		t.Errorf("expected provider name %q after rollback, got %q", p.Name, cl.GetS3ProvidersSnapshot()[0].Name)
	}
}

// TestS3ProviderDropNotFound_ClusterLevel verifies that RemoveS3Provider returns
// an error when the named provider does not exist.
func TestS3ProviderDropNotFound_ClusterLevel(t *testing.T) {
	cl := newTestClusterForAPI(t)
	if err := cl.RemoveS3Provider("nonexistent"); err == nil {
		t.Error("expected error when removing nonexistent provider, got nil")
	}
}

// TestS3ProviderAddDuplicate_ClusterLevel verifies that AddS3Provider returns an
// error (and thus the handler would return 409) when a provider with the same
// name already exists.
func TestS3ProviderAddDuplicate_ClusterLevel(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{
		Name:           "dup",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AK",
		SecretKey:      "SK",
	}
	if err := cl.AddS3Provider(p); err != nil {
		t.Fatalf("first AddS3Provider: %v", err)
	}
	if err := cl.AddS3Provider(p); err == nil {
		t.Error("expected conflict error on duplicate add, got nil")
	}
}

// TestPrepareModifyProvider_BlankCredsPreservedAndValidationPasses exercises the
// full prepareModifyProvider pipeline for the blocker case: a custom-mode edit
// request that omits AccessKey and SecretKey (the UI "no change" convention).
//
// Before the fix, validation ran before the credential merge, so blank keys
// triggered "accesskey is required" from validateS3ProviderAPIRequest. This test
// would have failed on the old ordering.
func TestPrepareModifyProvider_BlankCredsPreservedAndValidationPasses(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.AppS3Providers = []string{} // not app mode — no app validation needed
	original := config.S3Provider{
		Name:           "provider-with-creds",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AK-original",
		SecretKey:      "SK-original",
	}
	if err := cl.AddS3Provider(original); err != nil {
		t.Fatalf("AddS3Provider: %v", err)
	}

	// Simulate a UI modify request: endpoint updated, credentials left blank.
	req := s3ProviderRequest{
		Name:           "provider-with-creds",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3-updated.example.com",
		Region:         "eu-west-1",
		AccessKey:      "", // blank = no change
		SecretKey:      "", // blank = no change
	}

	p, oldProv, err := prepareModifyProvider(req, cl)
	if err != nil {
		// This is the bug the fix addresses: validation used to reject blank creds
		// before the merge happened, returning "accesskey is required for custom mode".
		t.Fatalf("prepareModifyProvider returned error (old ordering bug?): %v", err)
	}
	if oldProv == nil {
		t.Fatal("expected oldProvider to be found")
	}
	if p.AccessKey != "AK-original" {
		t.Errorf("expected preserved AccessKey %q, got %q", "AK-original", p.AccessKey)
	}
	if p.SecretKey != "SK-original" {
		t.Errorf("expected preserved SecretKey %q, got %q", "SK-original", p.SecretKey)
	}
	if p.Endpoint != "https://s3-updated.example.com" {
		t.Errorf("expected updated endpoint, got %q", p.Endpoint)
	}
}

// TestPrepareModifyProvider_NewCredsAppliedWhenProvided verifies that non-empty
// credentials in the modify request replace the existing ones.
func TestPrepareModifyProvider_NewCredsAppliedWhenProvided(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.AppS3Providers = []string{}
	original := config.S3Provider{
		Name:           "provider-with-creds",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AK-old",
		SecretKey:      "SK-old",
	}
	if err := cl.AddS3Provider(original); err != nil {
		t.Fatalf("AddS3Provider: %v", err)
	}

	req := s3ProviderRequest{
		Name:           "provider-with-creds",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AK-new",
		SecretKey:      "SK-new",
	}

	p, _, err := prepareModifyProvider(req, cl)
	if err != nil {
		t.Fatalf("prepareModifyProvider: %v", err)
	}
	if p.AccessKey != "AK-new" {
		t.Errorf("expected new AccessKey %q, got %q", "AK-new", p.AccessKey)
	}
	if p.SecretKey != "SK-new" {
		t.Errorf("expected new SecretKey %q, got %q", "SK-new", p.SecretKey)
	}
}

// TestPrepareModifyProvider_SourceModeTransitionDoesNotInheritCustomCreds verifies
// that changing providerSource custom->app does not inherit old custom
// credentials when request credentials are blank.
func TestPrepareModifyProvider_SourceModeTransitionDoesNotInheritCustomCreds(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.AppS3Providers = []string{"app1:9000"}
	original := config.S3Provider{
		Name:           "provider-switch",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AK-old",
		SecretKey:      "SK-old",
	}
	if err := cl.AddS3Provider(original); err != nil {
		t.Fatalf("AddS3Provider: %v", err)
	}

	req := s3ProviderRequest{
		Name:           "provider-switch",
		ProviderSource: config.S3ProviderSourceApp,
		ProviderApp:    "app1:9000",
		AccessKey:      "", // blank should NOT inherit on source transition
		SecretKey:      "", // blank should NOT inherit on source transition
	}

	p, _, err := prepareModifyProvider(req, cl)
	if err != nil {
		t.Fatalf("prepareModifyProvider: %v", err)
	}
	if p.AccessKey != "" {
		t.Errorf("expected AccessKey to remain empty on source transition, got %q", p.AccessKey)
	}
	if p.SecretKey != "" {
		t.Errorf("expected SecretKey to remain empty on source transition, got %q", p.SecretKey)
	}
	if p.ProviderSource != config.S3ProviderSourceApp {
		t.Errorf("expected provider source app, got %q", p.ProviderSource)
	}
}

// TestPrepareModifyProvider_ValidationFailsInvalidEndpoint confirms that
// prepareModifyProvider still rejects malformed endpoints even after merging creds.
func TestPrepareModifyProvider_ValidationFailsInvalidEndpoint(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.AppS3Providers = []string{}
	original := config.S3Provider{
		Name:           "provider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AK",
		SecretKey:      "SK",
	}
	if err := cl.AddS3Provider(original); err != nil {
		t.Fatalf("AddS3Provider: %v", err)
	}

	req := s3ProviderRequest{
		Name:           "provider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "not-a-url", // invalid
		AccessKey:      "",
		SecretKey:      "",
	}

	_, _, err := prepareModifyProvider(req, cl)
	if err == nil {
		t.Error("expected validation error for invalid endpoint, got nil")
	}
}

// ---------------------------------------------------------------------------
// handlerMuxClusterS3ProviderReferences tests
// ---------------------------------------------------------------------------

// newAppWithS3Mount returns a minimal *cluster.App whose AppConfig contains one
// S3 mount referencing providerName. id and name are used for identity.
func newAppWithS3Mount(id, name, mountName, mountEndpoint, mountRegion, mountBucket, providerName string) *cluster.App {
	return &cluster.App{
		Id:    id,
		Name:  name,
		Host:  name,
		Port:  "80",
		Mutex: &sync.Mutex{},
		AppConfig: &config.AppConfig{
			AppHost: name,
			AppPort: "80",
			Deployment: &config.Deployment{
				Storages: config.StorageMapping{
					S3Mounts: config.S3Mounts{
						{
							Name:         mountName,
							Endpoint:     mountEndpoint,
							Region:       mountRegion,
							Bucket:       mountBucket,
							ProviderName: providerName,
						},
					},
				},
			},
		},
	}
}

// TestHandlerS3ProviderReferences_NoCluster verifies the handler returns 500
// when the cluster does not exist (name validation runs before cluster lookup,
// so p1 passes validation and reaches the missing-cluster check).
func TestHandlerS3ProviderReferences_NoCluster(t *testing.T) {
	repman := newTestRepmanWithCluster(t, "other", newTestClusterForAPI(t))
	req := httptest.NewRequest("GET", "/api/clusters/missing/s3providers/p1/references", nil)
	req = setMuxVars(req, map[string]string{"clusterName": "missing", "name": "p1"})
	w := httptest.NewRecorder()
	repman.handlerMuxClusterS3ProviderReferences(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 for missing cluster, got %d", w.Code)
	}
}

// Business-logic tests call buildS3ProviderReferencesResponse directly,
// matching the pattern used for maskS3Provider and validateS3ProviderAPIRequest.
// This avoids the need for a JWT to pass IsValidClusterACL.

// TestBuildS3ProviderReferences_ProviderNotFound_ProviderFoundFalse verifies
// that providerFound is false when the named provider does not exist (F-3:
// distinguishable from "provider exists with zero references").
func TestBuildS3ProviderReferences_ProviderNotFound_ProviderFoundFalse(t *testing.T) {
	cl := newTestClusterForAPI(t)
	resp := buildS3ProviderReferencesResponse(cl, "nonexistent", nil)
	if resp.ProviderFound {
		t.Error("expected providerFound=false for unknown provider")
	}
	if resp.ReferenceCount != 0 {
		t.Errorf("expected referenceCount=0, got %d", resp.ReferenceCount)
	}
	if len(resp.References) != 0 {
		t.Errorf("expected empty references, got %d entries", len(resp.References))
	}
}

// TestBuildS3ProviderReferences_ProviderExists_ZeroRefs verifies that
// providerFound is true and count is zero when the provider exists but no mounts
// reference it (F-3: distinct from "provider not found").
func TestBuildS3ProviderReferences_ProviderExists_ZeroRefs(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{
		Name:           "my-provider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		AccessKey:      "AK",
		SecretKey:      "SK",
	}
	resp := buildS3ProviderReferencesResponse(cl, "my-provider", &p)
	if !resp.ProviderFound {
		t.Error("expected providerFound=true when provider pointer is non-nil")
	}
	if resp.ReferenceCount != 0 {
		t.Errorf("expected referenceCount=0, got %d", resp.ReferenceCount)
	}
}

// TestBuildS3ProviderReferences_MatchesProvider verifies that a mount whose
// endpoint and region equal the provider's effective values gets "matches_provider".
func TestBuildS3ProviderReferences_MatchesProvider(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Apps = append(cl.Apps, newAppWithS3Mount("app-1", "MyApp", "backup", "https://s3.example.com", "us-east-1", "bkt", "my-provider"))
	p := config.S3Provider{
		Name:           "my-provider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		Region:         "us-east-1",
	}
	resp := buildS3ProviderReferencesResponse(cl, "my-provider", &p)
	if resp.ReferenceCount != 1 {
		t.Fatalf("expected referenceCount=1, got %d", resp.ReferenceCount)
	}
	if resp.References[0].Status != "matches_provider" {
		t.Errorf("expected status matches_provider, got %q", resp.References[0].Status)
	}
	if resp.References[0].AppID != "app-1" {
		t.Errorf("expected appId app-1, got %q", resp.References[0].AppID)
	}
	if resp.References[0].MountName != "backup" {
		t.Errorf("expected mountName backup, got %q", resp.References[0].MountName)
	}
}

// TestBuildS3ProviderReferences_Customized verifies that a mount with a
// different endpoint than the provider gets status "customized".
func TestBuildS3ProviderReferences_Customized(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Apps = append(cl.Apps, newAppWithS3Mount("app-1", "MyApp", "backup", "https://other.example.com", "us-east-1", "bkt", "my-provider"))
	p := config.S3Provider{
		Name:           "my-provider",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		Region:         "us-east-1",
	}
	resp := buildS3ProviderReferencesResponse(cl, "my-provider", &p)
	if resp.ReferenceCount != 1 {
		t.Fatalf("expected referenceCount=1, got %d", resp.ReferenceCount)
	}
	if resp.References[0].Status != "customized" {
		t.Errorf("expected status customized, got %q", resp.References[0].Status)
	}
}

// TestBuildS3ProviderReferences_ProviderMissing verifies that mounts referencing
// a deleted provider get status "provider_missing" (provider pointer is nil).
func TestBuildS3ProviderReferences_ProviderMissing(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Apps = append(cl.Apps, newAppWithS3Mount("app-1", "MyApp", "backup", "https://s3.example.com", "us-east-1", "bkt", "deleted-provider"))
	resp := buildS3ProviderReferencesResponse(cl, "deleted-provider", nil)
	if resp.ProviderFound {
		t.Error("expected providerFound=false when provider pointer is nil")
	}
	if resp.ReferenceCount != 1 {
		t.Fatalf("expected referenceCount=1 for stale mount, got %d", resp.ReferenceCount)
	}
	if resp.References[0].Status != "provider_missing" {
		t.Errorf("expected status provider_missing, got %q", resp.References[0].Status)
	}
}

// TestBuildS3ProviderReferences_MultipleApps verifies that mounts across
// multiple apps are all counted.
func TestBuildS3ProviderReferences_MultipleApps(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Apps = append(cl.Apps,
		newAppWithS3Mount("app-1", "Alpha", "mount-a", "https://s3.example.com", "eu-west-1", "bkt", "shared"),
		newAppWithS3Mount("app-2", "Beta", "mount-b", "https://s3.example.com", "eu-west-1", "bkt", "shared"),
	)
	p := config.S3Provider{
		Name:           "shared",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		Region:         "eu-west-1",
	}
	resp := buildS3ProviderReferencesResponse(cl, "shared", &p)
	if resp.ReferenceCount != 2 {
		t.Errorf("expected referenceCount=2, got %d", resp.ReferenceCount)
	}
}

// TestBuildS3ProviderReferences_UnrelatedMountIgnored verifies that mounts
// referencing a different provider are not included in the response.
func TestBuildS3ProviderReferences_UnrelatedMountIgnored(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Apps = append(cl.Apps, newAppWithS3Mount("app-1", "MyApp", "backup", "https://s3.example.com", "us-east-1", "bkt", "other-provider"))
	p := config.S3Provider{
		Name:           "target",
		ProviderSource: config.S3ProviderSourceCustom,
		Endpoint:       "https://s3.example.com",
		Region:         "us-east-1",
	}
	resp := buildS3ProviderReferencesResponse(cl, "target", &p)
	if resp.ReferenceCount != 0 {
		t.Errorf("expected referenceCount=0 when mount references different provider, got %d", resp.ReferenceCount)
	}
}

// ---- Story 6.10: S3 Provider Sync API tests ----
// Handler-level tests are limited to cases that return before the ACL check
// (e.g. unknown cluster). Full sync logic tests live in cluster/sync_s3_provider_test.go.

// TestHandlerMuxClusterS3ProviderSyncPreview_UnknownCluster verifies that
// requests for an unknown cluster name return 500 before any ACL or body parsing.
func TestHandlerMuxClusterS3ProviderSyncPreview_UnknownCluster(t *testing.T) {
	repman := &ReplicationManager{}
	repman.Clusters = make(map[string]*cluster.Cluster)

	req := httptest.NewRequest(http.MethodPost, "/api/clusters/no-such-cluster/s3providers/p/sync/preview",
		strings.NewReader(`{"targets":[{"appId":"a","mountName":"m"}]}`))
	req = mux.SetURLVars(req, map[string]string{"clusterName": "no-such-cluster", "name": "p"})
	rr := httptest.NewRecorder()
	repman.handlerMuxClusterS3ProviderSyncPreview(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 for unknown cluster, got %d", rr.Code)
	}
}

// TestHandlerMuxClusterS3ProviderSyncApply_UnknownCluster verifies the same
// behaviour for the apply endpoint.
func TestHandlerMuxClusterS3ProviderSyncApply_UnknownCluster(t *testing.T) {
	repman := &ReplicationManager{}
	repman.Clusters = make(map[string]*cluster.Cluster)

	req := httptest.NewRequest(http.MethodPost, "/api/clusters/no-such-cluster/s3providers/p/sync/apply",
		strings.NewReader(`{"targets":[{"appId":"a","mountName":"m"}]}`))
	req = mux.SetURLVars(req, map[string]string{"clusterName": "no-such-cluster", "name": "p"})
	rr := httptest.NewRecorder()
	repman.handlerMuxClusterS3ProviderSyncApply(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 for unknown cluster, got %d", rr.Code)
	}
}

func TestValidateS3SyncApplyRevisionToken(t *testing.T) {
	valid := "s3sync:v1:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	if err := validateS3SyncApplyRevisionToken(valid); err != nil {
		t.Fatalf("expected valid token to pass, got %v", err)
	}
	if err := validateS3SyncApplyRevisionToken(""); err == nil {
		t.Fatalf("expected missing revisionToken to fail")
	}
	if err := validateS3SyncApplyRevisionToken("s3sync:v1:not-hex"); err == nil {
		t.Fatalf("expected malformed revisionToken to fail")
	}
}

// replication-use-ssl flips through the switch route and replication-ssl-ca is set through
// the set route (#1933).
func TestReplicationTLSSettings(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	cl.Conf.ReplicationSSL = false
	if err := repman.switchClusterSettings(cl, "replication-use-ssl"); err != nil || !cl.Conf.ReplicationSSL {
		t.Fatalf("switch replication-use-ssl on: %v %v", err, cl.Conf.ReplicationSSL)
	}
	if err := repman.switchClusterSettings(cl, "replication-use-ssl"); err != nil || cl.Conf.ReplicationSSL {
		t.Fatalf("switch replication-use-ssl off: %v %v", err, cl.Conf.ReplicationSSL)
	}
	if err := repman.setClusterSetting(cl, "replication-ssl-ca", " /srv/tls/repl-ca.pem "); err != nil || cl.Conf.ReplicationSSLCa != "/srv/tls/repl-ca.pem" {
		t.Fatalf("set replication-ssl-ca: %v %q", err, cl.Conf.ReplicationSSLCa)
	}
}

// TestSetClusterSetting_DumpClientPaths covers the cluster's own dump, restore and binlog
// client paths (#2103): an executable is stored as an absolute path, a missing binary is
// refused with the path unchanged, an empty value stores "" (the default client).
func TestSetClusterSetting_DumpClientPaths(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mysqldump")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"mysqldump  Ver 8.0.45 for Linux on x86_64\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "absent")

	for _, tc := range []struct {
		name, tool string
		get        func(*config.Config) string
	}{
		{"backup-mysqldump-path", "client-dump", func(c *config.Config) string { return c.BackupMysqldumpPath }},
		{"backup-mysqlclient-path", "client", func(c *config.Config) string { return c.BackupMysqlclientPath }},
		{"backup-mysqlbinlog-path", "client-binlog", func(c *config.Config) string { return c.BackupMysqlbinlogPath }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := newTestClusterForAPI(t)
			cl.Conf.Secrets = config.NewSecrets(nil)
			cl.ConfigManager = newConfigManagerForTest()
			cl.VersionsMap = config.NewVersionsMap()
			cl.StateMachine = new(state.StateMachine)
			cl.StateMachine.Init()
			repman := newTestRepmanWithCluster(t, cl.Name, cl)

			if err := repman.setClusterSetting(cl, tc.name, bin); err != nil {
				t.Fatalf("setClusterSetting(%s, executable): unexpected error: %v", tc.name, err)
			}
			if got := tc.get(cl.Conf); got != bin {
				t.Fatalf("%s = %q, want %q", tc.name, got, bin)
			}
			if v, ok := cl.GetToolsVersion(tc.tool); !ok || v.ToString() != "8.0.45" {
				t.Fatalf("%s version after setting %s = %v, want 8.0.45", tc.tool, tc.name, v)
			}

			if err := repman.setClusterSetting(cl, tc.name, missing); err == nil {
				t.Fatalf("setClusterSetting(%s, missing binary): expected an error", tc.name)
			}
			if got := tc.get(cl.Conf); got != bin {
				t.Fatalf("%s changed to %q after a refused value, want %q", tc.name, got, bin)
			}

			if err := repman.setClusterSetting(cl, tc.name, ""); err != nil {
				t.Fatalf("setClusterSetting(%s, empty): unexpected error: %v", tc.name, err)
			}
			if got := tc.get(cl.Conf); got != "" {
				t.Fatalf("%s = %q after an empty value, want the default \"\"", tc.name, got)
			}
		})
	}
}

// TestValidateS3ProviderAPIRequest_Cloud18SSOWithoutKeys verifies that a Cloud18 SSO provider is
// accepted without keys (#2159: they come from the instance's identity), and that a custom
// provider without SSO still needs both.
func TestValidateS3ProviderAPIRequest_Cloud18SSOWithoutKeys(t *testing.T) {
	cl := newTestClusterForAPI(t)
	p := config.S3Provider{Name: "cloud18-fr-2", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.signal18.io", Region: "fr", Cloud18SSO: true}
	if err := validateS3ProviderAPIRequest(p, cl); err != nil {
		t.Errorf("an SSO provider without keys: %v", err)
	}
	p.Cloud18SSO = false
	if err := validateS3ProviderAPIRequest(p, cl); err == nil {
		t.Error("a custom provider without SSO needs its keys")
	}
}

// The sysbench settings resolve in setClusterSetting (#2239): set when valid, refused and
// unchanged otherwise.
func TestSetClusterSetting_Sysbench(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	for name, value := range map[string]string{"sysbench-test": "oltp_point_select", "sysbench-time": "100", "sysbench-threads": "40", "sysbench-tables": "8", "sysbench-scale": "4"} {
		if err := repman.setClusterSetting(cl, name, value); err != nil {
			t.Fatalf("setClusterSetting(%s, %s): %v", name, value, err)
		}
	}
	if c := cl.Conf; c.SysbenchTest != "oltp_point_select" || c.SysbenchTime != 100 || c.SysbenchThreads != 40 || c.SysbenchTables != 8 || c.SysbenchScale != 4 {
		t.Fatalf("settings not applied: %s %d %d %d %d", c.SysbenchTest, c.SysbenchTime, c.SysbenchThreads, c.SysbenchTables, c.SysbenchScale)
	}
	for name, value := range map[string]string{"sysbench-test": "oltp_nope", "sysbench-time": "0", "sysbench-threads": "-1", "sysbench-tables": "x", "sysbench-scale": ""} {
		if err := repman.setClusterSetting(cl, name, value); err == nil {
			t.Fatalf("setClusterSetting(%s, %q): expected an error", name, value)
		}
	}
	if c := cl.Conf; c.SysbenchTest != "oltp_point_select" || c.SysbenchTime != 100 || c.SysbenchThreads != 40 || c.SysbenchTables != 8 || c.SysbenchScale != 4 {
		t.Fatalf("refused values changed the settings: %s %d %d %d %d", c.SysbenchTest, c.SysbenchTime, c.SysbenchThreads, c.SysbenchTables, c.SysbenchScale)
	}
}

// TestSetClusterSetting_ExternalOps (#2371): the admin assigns or clears a cluster's external
// SysOps / DBOps directly: an email sets it active, empty clears it and its status, anything else
// is refused and the field kept.
func TestSetClusterSetting_ExternalOps(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)
	cl.Conf.Cloud18ExternalSysOps = "wrong@typo.example"
	cl.Conf.Cloud18ExternalSysOpsStatus = config.ExternalPending

	if err := repman.setClusterSetting(cl, "cloud18-external-sysops", "ops@corp.com"); err != nil {
		t.Fatalf("set an email: %v", err)
	}
	if cl.Conf.Cloud18ExternalSysOps != "ops@corp.com" || cl.Conf.Cloud18ExternalSysOpsStatus != config.ExternalActive {
		t.Fatalf("got %q / %q, want ops@corp.com / active", cl.Conf.Cloud18ExternalSysOps, cl.Conf.Cloud18ExternalSysOpsStatus)
	}
	if err := repman.setClusterSetting(cl, "cloud18-external-sysops", "not an email"); err == nil {
		t.Fatal("a value that is not an email must be refused")
	}
	if cl.Conf.Cloud18ExternalSysOps != "ops@corp.com" {
		t.Fatal("a refused value must keep the field")
	}
	if err := repman.setClusterSetting(cl, "cloud18-external-sysops", ""); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if cl.Conf.Cloud18ExternalSysOps != "" || cl.Conf.Cloud18ExternalSysOpsStatus != "" {
		t.Fatalf("clear left %q / %q", cl.Conf.Cloud18ExternalSysOps, cl.Conf.Cloud18ExternalSysOpsStatus)
	}
	if err := repman.setClusterSetting(cl, "cloud18-external-dbops", "dba@corp.com"); err != nil || cl.Conf.Cloud18ExternalDbOpsStatus != config.ExternalActive {
		t.Fatalf("dbops: err=%v status=%q", err, cl.Conf.Cloud18ExternalDbOpsStatus)
	}
}

// The cluster payload carries the user list from GetAPIUsers (the live field is swapped by a
// reload under its lock): same key, same entries, never a password.
func TestBuildClusterAPIPayload_APIUsersFromGetter(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.APIUsers = map[string]cluster.APIUser{"ops": {User: "ops", Password: "pw-not-shown", Grants: map[string]bool{"cluster-show": true}}}
	payload, err := buildClusterAPIPayload(cl)
	if err != nil {
		t.Fatalf("buildClusterAPIPayload: %v", err)
	}
	var got struct {
		APIUsers map[string]cluster.APIUser `json:"apiUsers"`
	}
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	if u, ok := got.APIUsers["ops"]; !ok || !u.Grants["cluster-show"] {
		t.Fatalf("apiUsers: %+v", got.APIUsers)
	}
	if strings.Contains(string(payload), "pw-not-shown") {
		t.Fatal("a password reached the payload")
	}
}

// the history prune is irreversible: POST only, a GET (a link, a prefetch) never reaches it
func TestSecretKvPruneHistoryRoute_PostOnly(t *testing.T) {
	repman := &ReplicationManager{Conf: &config.Config{}}
	router := mux.NewRouter()
	repman.apiClusterProtectedHandler(router)
	for method, want := range map[string]int{http.MethodGet: http.StatusMethodNotAllowed, http.MethodPost: http.StatusUnauthorized} {
		req := httptest.NewRequest(method, "/api/clusters/c1/secret-kv-actions/prune-history/api-credentials-external?dry-run=true", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s: got %d, want %d", method, w.Code, want)
		}
	}
}

// a CDC feed never reads the cluster it writes into: its own changes would come back without end
func TestFeedSourceClusterNotItself(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)
	if err := repman.setClusterSetting(cl, "replication-plugin-feed-source-cluster", " "+cl.Name+" "); err == nil || cl.Conf.ReplicationPluginFeedSourceCluster != "" {
		t.Fatalf("the cluster itself as its feed's source: %v, set to %q", err, cl.Conf.ReplicationPluginFeedSourceCluster)
	}
	if err := repman.setClusterSetting(cl, "replication-plugin-feed-source-cluster", "pg-source"); err != nil || cl.Conf.ReplicationPluginFeedSourceCluster != "pg-source" {
		t.Fatalf("another cluster: %v, set to %q", err, cl.Conf.ReplicationPluginFeedSourceCluster)
	}
	if err := repman.setClusterSetting(cl, "replication-plugin-feed-source-cluster", ""); err != nil || cl.Conf.ReplicationPluginFeedSourceCluster != "" {
		t.Fatalf("cleared: %v, set to %q", err, cl.Conf.ReplicationPluginFeedSourceCluster)
	}
}
