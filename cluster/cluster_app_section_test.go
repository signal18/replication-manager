// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"encoding/json"
	"hash/crc64"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/pelletier/go-toml"
	"github.com/signal18/replication-manager/config"
)

// sectionTestApp is an app file of the shape repman writes: routes, paths, volumes, variables
// (an env, an encrypted secret, a secret in clear as a template literal left it before #2248).
const sectionTestApp = `app-config-version = 2
app-db-pass = "dbpass-in-clear"
app-host = "web"
app-port = "8080"
app-monitor-mode = ""
prov-app-agents = "n1,n2"
prov-app-cpu-cores = "2"
prov-app-docker-img = "nginx:1.27"
prov-app-ha-topology = "flex"
prov-app-memory = "1024"
prov-app-disk-size = "2"
prov-app-template = "shared/nginx"

[deployment]

  [[deployment.routes]]
    cname = "web.example.org"
    destport = "8080"
    name = "web"
    port = "443"
    primary = true
    protocol = "https"

  [[deployment.variables]]
    name = "APP_ENV"
    type = "env"
    value = "prod"

  [[deployment.variables]]
    name = "CRON_KEY"
    type = "secret"
    value = "in-clear"
`

// newSectionTestCluster is a cluster whose working directory holds apps/<name>.toml for each file.
func newSectionTestCluster(t *testing.T, files map[string][]byte) *Cluster {
	t.Helper()
	root := t.TempDir()
	c := &Cluster{
		Name: "c1",
		Conf: &config.Config{
			WorkingDir:         root,
			AppConfigInSection: true,
			SecretKey:          []byte("0123456789abcdef0123456789abcdef"),
			ProvMem:            "256",
			ProvDisk:           "1",
			ProvType:           "docker",
		},
		WorkingDir: filepath.Join(root, "c1"),
		crcTable:   crc64.MakeTable(crc64.ISO),
	}
	if err := os.MkdirAll(filepath.Join(c.WorkingDir, "apps"), 0750); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(c.WorkingDir, "apps", name+".toml"), content, 0640); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// appsFromConf builds the app list from the loaded configs, as newAppList does for the fields
// the section and the rendering read.
func appsFromConf(c *Cluster) {
	c.Apps = nil
	for _, cnf := range c.Conf.Apps {
		c.Apps = append(c.Apps, &App{Name: cnf.AppHost, Host: cnf.AppHost, Port: cnf.AppPort, ClusterGroup: c, AppConfig: cnf, Mutex: &sync.Mutex{}})
	}
}

// writeSection writes the cluster's config file as the config save does: header, then the apps.
func writeSection(t *testing.T, c *Cluster) string {
	t.Helper()
	apps, err := c.AppsToml("saved-" + c.Name)
	if err != nil {
		t.Fatal(err)
	}
	content := "[saved-" + c.Name + "]\ntitle = \"" + c.Name + "\" \n" + apps
	if os.Getenv("APP_CONFIG_SECTION_DUMP") != "" {
		_ = os.WriteFile(os.Getenv("APP_CONFIG_SECTION_DUMP"), []byte(content), 0600)
	}
	if err := os.WriteFile(c.clusterConfigFilePath(), []byte(content), 0640); err != nil {
		t.Fatal(err)
	}
	return content
}

func marshalApps(t *testing.T, apps []*config.AppConfig) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, a := range apps {
		b, err := toml.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		out[a.AppHost] = b
	}
	return out
}

// sectionRoundTrip loads files from apps/ (the migration), writes the section, loads the section
// again: every app must read the same, and be rendered the same, from both.
func sectionRoundTrip(t *testing.T, files map[string][]byte) {
	t.Helper()
	// the file store as before: app-config-in-section off
	legacy := newSectionTestCluster(t, files)
	legacy.Conf.AppConfigInSection = false
	if err := legacy.LoadAppConfigs(); err != nil {
		t.Fatalf("file load: %v", err)
	}
	appsFromConf(legacy)

	c := newSectionTestCluster(t, files)
	if err := c.LoadAppConfigs(); err != nil {
		t.Fatalf("migration load: %v", err)
	}
	if len(c.Conf.Apps) != len(files) {
		t.Fatalf("migration loaded %d apps, want %d", len(c.Conf.Apps), len(files))
	}
	if len(c.appFilesMigrating) != len(files) {
		t.Fatalf("%d files to retire, want %d", len(c.appFilesMigrating), len(files))
	}
	migrated := marshalApps(t, c.Conf.Apps)
	appsFromConf(c)
	writeSection(t, c)

	again := newSectionTestCluster(t, files)
	again.Conf.WorkingDir = c.Conf.WorkingDir
	again.WorkingDir = c.WorkingDir
	if err := again.LoadAppConfigs(); err != nil {
		t.Fatalf("section load: %v", err)
	}
	if len(again.appFileConflicts) != 0 {
		t.Fatalf("a file the section carries unchanged is no conflict: %v", again.appFileConflicts)
	}
	fromSection := marshalApps(t, again.Conf.Apps)
	if len(fromSection) != len(migrated) {
		t.Fatalf("section has %d apps, want %d", len(fromSection), len(migrated))
	}
	for name, want := range migrated {
		if !bytes.Equal(fromSection[name], want) {
			t.Errorf("app %s: the section reads differently from the migrated file", name)
		}
	}
	for i := range again.Conf.Apps {
		var src *config.AppConfig
		for _, m := range c.Conf.Apps {
			if m.AppHost == again.Conf.Apps[i].AppHost {
				src = m
			}
		}
		if !reflect.DeepEqual(src, again.Conf.Apps[i]) {
			t.Errorf("app %s: the section's config is not deep-equal to the migrated one: %s", again.Conf.Apps[i].AppHost, deepDiff(reflect.ValueOf(src).Elem(), reflect.ValueOf(again.Conf.Apps[i]).Elem(), ""))
		}
	}

	// the gate: the service definition rendered from the section equals the one rendered from the
	// file, byte for byte, and so do the decrypted secrets the service gets
	appsFromConf(again)
	byName := map[string]*App{}
	for _, a := range legacy.Apps {
		byName[a.Name] = a
	}
	for _, a := range again.Apps {
		l := byName[a.Name]
		if l == nil {
			t.Fatalf("app %s missing from the file load", a.Name)
		}
		// the volume sections read the orchestrator's pool list (a live call): they are rendered
		// from Storages.Volumes, compared above with the rest of the config, and by the live gate
		// (the app's templateMD5 before and after the migration)
		lvol, svol := l.AppConfig.Deployment.Storages.Volumes, a.AppConfig.Deployment.Storages.Volumes
		l.AppConfig.Deployment.Storages.Volumes, a.AppConfig.Deployment.Storages.Volumes = nil, nil
		ls, lerr := legacy.OpenSVCGetAppTemplateSectionMap(l)
		ss, serr := again.OpenSVCGetAppTemplateSectionMap(a)
		l.AppConfig.Deployment.Storages.Volumes, a.AppConfig.Deployment.Storages.Volumes = lvol, svol
		if lerr != nil {
			t.Logf("app %s: not rendered here (%v), compared by its config", a.Name, lerr)
		}
		if (lerr == nil) != (serr == nil) {
			t.Fatalf("app %s: rendering from the file err=%v, from the section err=%v", a.Name, lerr, serr)
		}
		lj, _ := json.Marshal(ls)
		sj, _ := json.Marshal(ss)
		if !bytes.Equal(lj, sj) {
			t.Errorf("app %s: the service definition rendered from the section differs from the file's", a.Name)
		}
		if lv, sv := decryptedSecrets(legacy, l), decryptedSecrets(again, a); !reflect.DeepEqual(lv, sv) {
			t.Errorf("app %s: the secrets the service gets differ", a.Name)
		}
	}
}

// decryptedSecrets are the app's secret variables as the service gets them, by name.
func decryptedSecrets(c *Cluster, a *App) map[string]string {
	out := map[string]string{}
	if a.AppConfig.Deployment == nil {
		return out
	}
	for _, v := range a.AppConfig.Deployment.Variables {
		if v.Type == config.VariableTypeSecret {
			out[v.Name] = c.Conf.GetDecryptedPassword(v.Name, v.Value)
		}
	}
	return out
}

func TestAppsSectionRoundTrip(t *testing.T) {
	sectionRoundTrip(t, map[string][]byte{"web": []byte(sectionTestApp)})
}

// The app files of real instances (a read-only copy, never in the repository: they hold the
// instances' encrypted secrets): APP_CONFIG_SECTION_FIXTURES names a directory of
// <app>.toml files; every app must read and render the same from the section.
func TestAppsSectionRoundTripFixtures(t *testing.T) {
	dir := os.Getenv("APP_CONFIG_SECTION_FIXTURES")
	if dir == "" {
		t.Skip("APP_CONFIG_SECTION_FIXTURES not set")
	}
	for _, sub := range strings.Split(dir, ",") {
		entries, err := os.ReadDir(sub)
		if err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{}
		var names []string
		for _, e := range entries {
			if e.IsDir() || filepath.Ext(e.Name()) != ".toml" {
				continue
			}
			b, err := os.ReadFile(filepath.Join(sub, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			name := strings.TrimSuffix(e.Name(), ".toml")
			files[name] = b
			names = append(names, name)
		}
		sort.Strings(names)
		t.Logf("%s: %d apps: %s", sub, len(names), strings.Join(names, " "))
		sectionRoundTrip(t, files)
	}
}

// A secret in clear in an app file is encrypted before the app enters the cluster's config (F9),
// and the section's text never holds it.
func TestAppsSectionNoSecretInClear(t *testing.T) {
	c := newSectionTestCluster(t, map[string][]byte{"web": []byte(sectionTestApp)})
	if err := c.LoadAppConfigs(); err != nil {
		t.Fatal(err)
	}
	appsFromConf(c)
	content := writeSection(t, c)
	if strings.Contains(content, "in-clear") {
		t.Fatal("the section holds a secret in clear")
	}
	// the event a peer replays carries the entry: no secret in clear either
	flat, err := flattenTomlValues([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range flat {
		if strings.Contains(v, "in-clear") {
			t.Fatalf("the event value %s holds a secret in clear", k)
		}
	}
	if got := c.Conf.GetDecryptedPassword("app-db-pass", c.Apps[0].AppConfig.AppDbPass); got != "dbpass-in-clear" {
		t.Fatalf("app-db-pass decrypts to %q", got)
	}
	if got := decryptedSecrets(c, c.Apps[0])["CRON_KEY"]; got != "in-clear" {
		t.Fatalf("the secret decrypts to %q", got)
	}
}

// A file that says something else than the app's entry is not read: the entry wins and the app
// carries APPERR020; the next save renames only the files the section carries unchanged.
func TestAppsSectionFileConflictAndRetire(t *testing.T) {
	c := newSectionTestCluster(t, map[string][]byte{"web": []byte(sectionTestApp)})
	if err := c.LoadAppConfigs(); err != nil {
		t.Fatal(err)
	}
	appsFromConf(c)
	writeSection(t, c)
	c.retireMigratedAppFiles()
	if _, err := os.Stat(filepath.Join(c.WorkingDir, "apps", "web.toml"+appMigratedSuffix)); err != nil {
		t.Fatalf("the migrated file is kept as a backup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.WorkingDir, "apps", "web.toml")); !os.IsNotExist(err) {
		t.Fatal("the migrated file is not read any more")
	}

	// a file put back, with another memory
	changed := strings.Replace(sectionTestApp, `prov-app-memory = "1024"`, `prov-app-memory = "2048"`, 1)
	if err := os.WriteFile(filepath.Join(c.WorkingDir, "apps", "web.toml"), []byte(changed), 0640); err != nil {
		t.Fatal(err)
	}
	c.Conf.Apps = nil
	if err := c.LoadAppConfigs(); err != nil {
		t.Fatal(err)
	}
	if len(c.Conf.Apps) != 1 || c.Conf.Apps[0].ProvAppMem != "1024" {
		t.Fatalf("the entry wins: %+v", c.Conf.Apps)
	}
	if c.appFileConflict("web") == "" {
		t.Fatal("the differing file is a conflict (APPERR020)")
	}
	if len(c.appFilesMigrating) != 0 {
		t.Fatal("a conflicting file is never renamed")
	}
}

// app-config-in-section off: the files are the store, the save writes no section and renames
// nothing.
func TestAppsSectionOff(t *testing.T) {
	c := newSectionTestCluster(t, map[string][]byte{"web": []byte(sectionTestApp)})
	c.Conf.AppConfigInSection = false
	if err := c.LoadAppConfigs(); err != nil {
		t.Fatal(err)
	}
	if len(c.Conf.Apps) != 1 || len(c.appFilesMigrating) != 0 {
		t.Fatalf("apps %d, files to rename %d", len(c.Conf.Apps), len(c.appFilesMigrating))
	}
	if c.appConfigInSection() {
		t.Fatal("off is off")
	}
}

// The event log diffs an app as one value, apps.<name> = its entry without its name, which the
// app parser reads back.
func TestAppsSectionEventValue(t *testing.T) {
	c := newSectionTestCluster(t, map[string][]byte{"web": []byte(sectionTestApp)})
	if err := c.LoadAppConfigs(); err != nil {
		t.Fatal(err)
	}
	appsFromConf(c)
	content := writeSection(t, c)
	flat, err := flattenTomlValues([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	v, ok := flat["saved-c1.apps.web"]
	if !ok {
		t.Fatalf("no apps.web value: %v", flat)
	}
	for k := range flat {
		if strings.HasPrefix(k, "saved-c1.apps.web.") {
			t.Fatalf("an app is one value, not %s", k)
		}
	}
	parsed, _, _, err := c.parseAppConfig([]byte(v), "web", "event")
	if err != nil {
		t.Fatal(err)
	}
	pa, _ := toml.Marshal(parsed)
	pb, _ := toml.Marshal(c.Conf.Apps[0])
	if !bytes.Equal(pa, pb) {
		t.Fatalf("the event's value reads as the app:\n%s\n---\n%s", pa, pb)
	}
}

// A reset keeps the overrides: a template-owned setting and a variable the operator set.
func TestApplyTemplateOwnedProjectionKeepsOverrides(t *testing.T) {
	dst := &config.AppConfig{ProvAppMem: "4096", ProvAppCpuCores: "4", ProvAppDockerImg: "old", Deployment: config.NewDeploymentConfig()}
	dst.Deployment.Variables = config.VariableMaps{{Name: "MODE", Type: "env", Value: "mine"}, {Name: "OTHER", Type: "env", Value: "x"}}
	dst.ProvAppTemplateOverrides = []string{"prov-app-memory", AppTemplateVariableOverride("MODE")}
	src := &config.AppConfig{ProvAppMem: "1024", ProvAppCpuCores: "1", ProvAppDockerImg: "new", Deployment: config.NewDeploymentConfig()}
	src.Deployment.Variables = config.VariableMaps{{Name: "MODE", Type: "env", Value: "template"}, {Name: "OTHER", Type: "env", Value: "y"}}

	changes := TemplateProjectionImpact(dst, src, "tpl")
	var memKept bool
	for _, ch := range changes {
		if ch.Key == "prov-app-memory" && ch.Override && ch.Old == "4096" && ch.New == "1024" {
			memKept = true
		}
	}
	if !memKept {
		t.Fatalf("the preview shows the override and the template's value: %+v", changes)
	}

	ApplyTemplateOwnedProjection(dst, src, "tpl", "sha256:abc")
	if dst.ProvAppMem != "4096" || dst.ProvAppCpuCores != "1" || dst.ProvAppDockerImg != "new" {
		t.Fatalf("settings: mem %s cores %s img %s", dst.ProvAppMem, dst.ProvAppCpuCores, dst.ProvAppDockerImg)
	}
	vals := map[string]string{}
	for _, v := range dst.Deployment.Variables {
		vals[v.Name] = v.Value
	}
	if vals["MODE"] != "mine" || vals["OTHER"] != "y" {
		t.Fatalf("variables %v", vals)
	}
	if dst.ProvAppTemplateVersion != "sha256:abc" || dst.ProvAppTemplate != "tpl" {
		t.Fatalf("template %s version %s", dst.ProvAppTemplate, dst.ProvAppTemplateVersion)
	}
}

// Only a template-owned setting or a variable is an override; identity is the app's own.
func TestMarkTemplateOverride(t *testing.T) {
	a := &App{Name: "web", AppConfig: &config.AppConfig{}, Mutex: &sync.Mutex{}}
	if !a.MarkTemplateOverride("prov-app-memory") || a.MarkTemplateOverride("prov-app-memory") {
		t.Fatal("marked once")
	}
	if a.MarkTemplateOverride("app-port") {
		t.Fatal("the identity is never overwritten: no override")
	}
	if !a.MarkTemplateOverride(AppTemplateVariableOverride("X")) {
		t.Fatal("a variable is an override")
	}
	if !a.ClearTemplateOverride("prov-app-memory") || len(a.AppConfig.ProvAppTemplateOverrides) != 1 {
		t.Fatalf("cleared: %v", a.AppConfig.ProvAppTemplateOverrides)
	}
}

// deepDiff names the first field path where a and b differ.
func deepDiff(a, b reflect.Value, path string) string {
	if a.Kind() != b.Kind() {
		return path + ": kind"
	}
	switch a.Kind() {
	case reflect.Ptr, reflect.Interface:
		if a.IsNil() || b.IsNil() {
			if a.IsNil() != b.IsNil() {
				return path + ": nil"
			}
			return ""
		}
		return deepDiff(a.Elem(), b.Elem(), path)
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			if d := deepDiff(a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name); d != "" {
				return d
			}
		}
		return ""
	case reflect.Slice:
		if a.IsNil() != b.IsNil() {
			return path + ": nil vs empty slice"
		}
		if a.Len() != b.Len() {
			return path + ": len"
		}
		for i := 0; i < a.Len(); i++ {
			if d := deepDiff(a.Index(i), b.Index(i), path+"["+string(rune('0'+i%10))+"]"); d != "" {
				return d
			}
		}
		return ""
	case reflect.Map:
		if a.IsNil() != b.IsNil() {
			return path + ": nil vs empty map"
		}
		if a.Len() != b.Len() {
			return path + ": map len"
		}
		return ""
	default:
		if a.CanInterface() && b.CanInterface() && !reflect.DeepEqual(a.Interface(), b.Interface()) {
			return path + ": value"
		}
		return ""
	}
}

// A peer's entry with an unsafe name is refused; a peer's removal drops the app from the lists
// only (its service and routes are the peer's).
func TestApplyPeerAppEntryNameAndRemoval(t *testing.T) {
	c := newSectionTestCluster(t, map[string][]byte{"web": []byte(sectionTestApp)})
	if err := c.LoadAppConfigs(); err != nil {
		t.Fatal(err)
	}
	appsFromConf(c)
	if err := c.ApplyPeerAppEntry("../x", sectionTestApp, false); err == nil {
		t.Fatal("an unsafe name is refused")
	}
	if err := c.ApplyPeerAppEntry("web", "", true); err != nil {
		t.Fatal(err)
	}
	if len(c.Apps) != 0 || len(c.Conf.Apps) != 0 || !c.IsNeedConfigSave {
		t.Fatalf("apps %d confs %d save %v", len(c.Apps), len(c.Conf.Apps), c.IsNeedConfigSave)
	}
}

// The monitor mode is the template's, and with it the configurator type: a reset sets it from the
// catalogue (an app made before its template named one gets it, with the start command that runs
// its script), or keeps the operator's when it is an override. A template still naming its engine
// (prov-app-configurator) is migrated to the mode when it is read.
func TestApplyTemplateProjectsMonitorMode(t *testing.T) {
	if !IsAppTemplateOwnedSetting("app-monitor-mode") || IsAppTemplateOwnedSetting("prov-app-configurator") {
		t.Fatal("app-monitor-mode is template-owned, prov-app-configurator is gone")
	}
	dst := &config.AppConfig{ProvAppDockerCmd: "-- --skip_binary_checksum_checks=1", Deployment: config.NewDeploymentConfig()}
	src := &config.AppConfig{ProvAppConfigurator: "clickhouse", AppMonitorMode: "port", ProvAppDockerCmd: "bash -c 'printenv APP_CONFIGURATOR_SCRIPT | sh; exec /entrypoint.sh'", Deployment: config.NewDeploymentConfig()}
	if msg := migrateAppConfigurator(src); msg == "" || src.ProvAppConfigurator != "" || src.AppMonitorMode != "clickhouse" {
		t.Fatalf("migration %q: %q %q", msg, src.ProvAppConfigurator, src.AppMonitorMode)
	}
	ApplyTemplateOwnedProjection(dst, src, "clickhouse/clickhouse", "sha256:def")
	if dst.AppMonitorMode != "clickhouse" || dst.ProvAppDockerCmd != src.ProvAppDockerCmd {
		t.Fatalf("mode %q cmd %q", dst.AppMonitorMode, dst.ProvAppDockerCmd)
	}
	dst.AppMonitorMode = "http"
	dst.ProvAppTemplateOverrides = []string{"app-monitor-mode"}
	ApplyTemplateOwnedProjection(dst, src, "clickhouse/clickhouse", "sha256:def")
	if dst.AppMonitorMode != "http" {
		t.Fatalf("an override kept: %q", dst.AppMonitorMode)
	}
}
