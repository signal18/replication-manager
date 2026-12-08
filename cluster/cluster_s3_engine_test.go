// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/manager"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/version"
	"gopkg.in/ini.v1"
)

// s3EngineTemplate is the db_cnf_engine_s3 file given to the collector (see
// doc/implementation/cluster/S3_ENGINE_BACKEND.md): the test renders it as the configurator does.
const s3EngineTemplate = "# mariadb_version: 10.5.3\n" +
	"# mariadb_documentation: https://mariadb.com/kb/en/s3-storage-engine/\n" +
	"# The S3 variables are read at start only (no mariadb_command). The backend is the S3 provider named\n" +
	"# by the cluster setting prov-db-s3-provider; with none (or a replication-manager that does not know\n" +
	"# the placeholders), every connection line below stays commented.\n" +
	"\n" +
	"[mariadb]\n" +
	"plugin_load_add=ha_s3.so\n" +
	"loose_s3=on\n" +
	"# Primary and replica share same S3 tables.\n" +
	"loose_s3_slave_ignore_updates=1\n" +
	"#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_host_name=%%ENV:SVC_CONF_ENV_S3_HOST_NAME%%\n" +
	"#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_port=%%ENV:SVC_CONF_ENV_S3_PORT%%\n" +
	"#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_use_http=%%ENV:SVC_CONF_ENV_S3_USE_HTTP%%\n" +
	"#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_bucket=%%ENV:SVC_CONF_ENV_S3_BUCKET%%\n" +
	"#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_region=%%ENV:SVC_CONF_ENV_S3_REGION%%\n" +
	"#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_access_key=%%ENV:SVC_CONF_ENV_S3_ACCESS_KEY%%\n" +
	"#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_secret_key=%%ENV:SVC_CONF_ENV_S3_SECRET_KEY%%\n" +
	"# Path-style URLs (<host>/<bucket>) for any S3 that is not Amazon's, on the MariaDB releases that know it.\n" +
	"#%%ENV:SVC_CONF_ENV_S3_PATH_STYLE%%loose_s3_protocol_version=Path\n" +
	"loose_s3_pagecache_buffer_size=%%ENV:SVC_CONF_ENV_S3_CACHE_SIZE%%M\n"

const testS3Secret = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"

func s3EngineTestCluster(t *testing.T, providers ...config.S3Provider) *Cluster {
	t.Helper()
	cl, _ := newTestClusterForS3(t)
	for _, p := range providers {
		if err := cl.AddS3Provider(p); err != nil {
			t.Fatal(err)
		}
	}
	return cl
}

// testMariaDB is the server version the renders use unless a test says otherwise.
var testMariaDB, _ = version.NewVersionFromString("MariaDB", "12.3.4")

// renderS3Engine renders the template with the cluster's backend, the cache size set.
func renderS3Engine(cl *Cluster) string {
	return renderS3EngineFor(cl, testMariaDB)
}

// renderS3EngineFor renders the template for a server of version v.
func renderS3EngineFor(cl *Cluster, v *version.Version) string {
	env := cl.S3EngineBackend().env(v)
	env["%%ENV:SVC_CONF_ENV_S3_CACHE_SIZE%%"] = "64"
	return misc.ExtractKey(s3EngineTemplate, env)
}

// the options MariaDB reads from the rendered file (comments left out)
func s3EngineOptions(t *testing.T, cnf string) map[string]string {
	t.Helper()
	f, err := ini.LoadSources(ini.LoadOptions{AllowBooleanKeys: true}, []byte(cnf))
	if err != nil {
		t.Fatalf("rendered cnf does not parse: %v\n%s", err, cnf)
	}
	out := map[string]string{}
	for _, k := range f.Section("mariadb").Keys() {
		out[k.Name()] = k.Value()
	}
	return out
}

func TestS3EngineBackendCustom(t *testing.T) {
	cl := s3EngineTestCluster(t, config.S3Provider{Name: "store", ProviderSource: config.S3ProviderSourceCustom,
		Endpoint: "https://s3.example.com:9443/", Region: "eu-west-1", Bucket: "cdc", AccessKey: "AKIDEXAMPLE", SecretKey: testS3Secret})
	cl.Conf.ProvDbS3Provider = "store"
	o := s3EngineOptions(t, renderS3Engine(cl))
	want := map[string]string{"loose_s3_host_name": "s3.example.com", "loose_s3_port": "9443", "loose_s3_use_http": "OFF",
		"loose_s3_bucket": "cdc", "loose_s3_region": "eu-west-1", "loose_s3_access_key": "AKIDEXAMPLE",
		"loose_s3_secret_key": testS3Secret, "loose_s3_pagecache_buffer_size": "64M", "plugin_load_add": "ha_s3.so",
		"loose_s3_protocol_version": "Path"}
	for k, v := range want {
		if o[k] != v {
			t.Errorf("%s = %q, want %q", k, o[k], v)
		}
	}
	// an endpoint without a port: the default port (0), its scheme says http
	cl2 := s3EngineTestCluster(t, config.S3Provider{Name: "minio", ProviderSource: config.S3ProviderSourceCustom,
		Endpoint: "http://minio.local", Bucket: "b"})
	cl2.Conf.ProvDbS3Provider = "minio"
	if b := cl2.S3EngineBackend(); !b.Set || b.HostName != "minio.local" || b.Port != "0" || b.UseHTTP != "ON" {
		t.Fatalf("got %+v", b)
	}
}

// app mode: the sibling app's host:port in plain http, as its S3 mounts reach it; no keys.
func TestS3EngineBackendApp(t *testing.T) {
	cl := s3EngineTestCluster(t, config.S3Provider{Name: "app", ProviderSource: config.S3ProviderSourceApp,
		ProviderApp: "minio1.cluster.svc:9000", Bucket: "data"})
	cl.Conf.ProvDbS3Provider = "app"
	o := s3EngineOptions(t, renderS3Engine(cl))
	if o["loose_s3_host_name"] != "minio1.cluster.svc" || o["loose_s3_port"] != "9000" || o["loose_s3_use_http"] != "ON" ||
		o["loose_s3_bucket"] != "data" || o["loose_s3_access_key"] != "" {
		t.Fatalf("got %v", o)
	}
}

// no provider (or one that cannot back the engine): every connection line stays commented, the
// file holds what it held before the change; an older replication-manager renders the same.
func TestS3EngineBackendEmpty(t *testing.T) {
	cl := s3EngineTestCluster(t,
		config.S3Provider{Name: "nobucket", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.example.com"},
		config.S3Provider{Name: "sso", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.example.com", Bucket: "b", Cloud18SSO: true})
	for _, name := range []string{"", "missing", "nobucket", "sso"} {
		cl.Conf.ProvDbS3Provider = name
		b := cl.S3EngineBackend()
		if b.Set || b.Problem == "" {
			t.Fatalf("%q: got %+v", name, b)
		}
		o := s3EngineOptions(t, renderS3Engine(cl))
		for k := range o {
			if k != "plugin_load_add" && k != "loose_s3" && k != "loose_s3_slave_ignore_updates" && k != "loose_s3_pagecache_buffer_size" {
				t.Errorf("%q: %s is not commented", name, k)
			}
		}
	}
	// a replication-manager that does not know the placeholders renders them empty
	old := misc.ExtractKey(s3EngineTemplate, map[string]string{"%%ENV:SVC_CONF_ENV_S3_CACHE_SIZE%%": "64"})
	if o := s3EngineOptions(t, old); len(o) != 4 {
		t.Fatalf("older render: %v", o)
	}
	// the setter refuses what cannot back the engine, takes none
	for _, name := range []string{"missing", "nobucket", "sso"} {
		if err := cl.SetProvDbS3Provider(name); err == nil {
			t.Errorf("%q must be refused", name)
		}
	}
	if err := cl.SetProvDbS3Provider(""); err != nil {
		t.Fatal(err)
	}
}

// the secret key never leaves the cnf: not in the backend printed or marshalled, not in the
// provider's JSON, not in the redacted log of the cnf, not in the variables map read from it.
func TestS3EngineSecretNeverExposed(t *testing.T) {
	p := config.S3Provider{Name: "store", ProviderSource: config.S3ProviderSourceCustom,
		Endpoint: "https://s3.example.com", Bucket: "cdc", AccessKey: "AKIDEXAMPLE", SecretKey: testS3Secret}
	cl := s3EngineTestCluster(t, p)
	cl.Conf.ProvDbS3Provider = "store"
	b := cl.S3EngineBackend()
	for _, s := range []string{b.String(), fmt.Sprintf("%v", b), fmt.Sprintf("%+v", b), fmt.Sprintf("%s", b)} {
		if strings.Contains(s, testS3Secret) || strings.Contains(s, "AKIDEXAMPLE") {
			t.Fatalf("a key is printed: %s", s)
		}
	}
	for _, v := range []interface{}{b, p, cl.GetS3ProvidersSnapshot()} {
		data, _ := json.Marshal(v)
		if strings.Contains(string(data), testS3Secret) {
			t.Fatalf("the secret is in the JSON: %s", data)
		}
	}
	cnf := renderS3Engine(cl)
	if !strings.Contains(cnf, testS3Secret) {
		t.Fatal("the cnf must hold the secret: MariaDB reads it there only")
	}
	// as the deployed config is read back: one [mysqld] section
	path := filepath.Join(t.TempDir(), "my.cnf")
	if err := os.WriteFile(path, []byte(strings.Replace(cnf, "[mariadb]", "[mysqld]", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	section, err := config.LoadMySQLConfigSection(path)
	if err != nil {
		t.Fatal(err)
	}
	if logged := formatIniSectionRedacted(section); strings.Contains(logged, testS3Secret) || strings.Contains(logged, "AKIDEXAMPLE") {
		t.Fatalf("the redacted log holds a key: %s", logged)
	}
	vm := config.NewVariablesMap()
	if err := vm.LoadFromSection(section, "config"); err != nil {
		t.Fatal(err)
	}
	if _, ok := vm.CheckAndGet("s3_secret_key"); ok {
		t.Fatal("s3_secret_key must stay out of the variables map")
	}
	if _, ok := vm.CheckAndGet("s3_bucket"); !ok {
		t.Fatal("s3_bucket is an ordinary variable")
	}
	data, _ := json.Marshal(vm.ToNewMap())
	if strings.Contains(string(data), testS3Secret) {
		t.Fatalf("the secret is in the variables JSON: %s", data)
	}
}

// a child takes its parent's provider: copied with its keys (encrypted by the save path), the s3
// tag added, prov-db-s3-provider set; an unknown name is refused with the parent's names.
func TestUseS3EngineProviderOf(t *testing.T) {
	parent := s3EngineTestCluster(t, config.S3Provider{Name: "store", ProviderSource: config.S3ProviderSourceCustom,
		Endpoint: "https://s3.example.com", Bucket: "cdc", AccessKey: "AKIDEXAMPLE", SecretKey: testS3Secret},
		config.S3Provider{Name: "other", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.example.com", Bucket: "b"})
	parent.Name = "parent"
	child, _ := newTestClusterServer(t)
	child.ConfigManager = &manager.ConfigManager{} // a save is an event, no I/O
	child.WorkingDir = t.TempDir()
	child.Conf.SecretKey = []byte("0123456789abcdef") // the keys are saved encrypted (F9)
	child.Conf.DynamicFlagMap, child.Conf.ImmuableFlagMap, child.Conf.DefaultFlagMap = map[string]interface{}{}, map[string]interface{}{}, map[string]interface{}{}
	err := child.UseS3EngineProviderOf(parent, "missing")
	if err == nil || !strings.Contains(err.Error(), "store") || !strings.Contains(err.Error(), "other") {
		t.Fatalf("an unknown name is refused with the names, got %v", err)
	}
	if err := child.UseS3EngineProviderOf(parent, "store"); err != nil {
		t.Fatal(err)
	}
	if child.Conf.ProvDbS3Provider != "store" || !child.Configurator.HaveTag(configurator.TypeDB, "s3") {
		t.Fatalf("setting %q, tags %s", child.Conf.ProvDbS3Provider, child.Conf.ProvTags)
	}
	if b := child.S3EngineBackend(); !b.Set || b.SecretKey != testS3Secret || b.Bucket != "cdc" {
		t.Fatalf("the child's backend: %v", b)
	}
	data, _ := json.Marshal(child.GetS3ProvidersSnapshot())
	if strings.Contains(string(data), testS3Secret) {
		t.Fatalf("the secret is in the JSON: %s", data)
	}
	// saved by the provider save path: in the per-cluster file when the config does not keep them,
	// encrypted either way
	if raw, err := os.ReadFile(child.s3ProvidersFilePath()); err == nil && strings.Contains(string(raw), testS3Secret) {
		t.Fatalf("the secret is saved in clear: %s", raw)
	}
}

// path-style addressing: any S3 that is not Amazon's (MinIO, the Cloud18 storage, an app) gets
// loose_s3_protocol_version=Path, on the MariaDB releases whose variable accepts it (MDEV-32884);
// Amazon keeps MariaDB's default (Auto), and so does a server too old or not yet known.
func TestS3EnginePathStyle(t *testing.T) {
	mariadb := func(s string) *version.Version { v, _ := version.NewVersionFromString("MariaDB", s); return v }
	providers := []config.S3Provider{
		{Name: "minio", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://minio.crm.example.cloud", Region: "eu-west-1", Bucket: "82-dwh", AccessKey: "AKIDEXAMPLE", SecretKey: testS3Secret},
		{Name: "app", ProviderSource: config.S3ProviderSourceApp, ProviderApp: "minio1.cluster.svc:9000", Bucket: "data"},
		{Name: "aws", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.eu-west-1.amazonaws.com", Region: "eu-west-1", Bucket: "b", AccessKey: "AKIDEXAMPLE", SecretKey: testS3Secret},
		{Name: "aws-global", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "s3.amazonaws.com", Bucket: "b", AccessKey: "AKIDEXAMPLE", SecretKey: testS3Secret},
		{Name: "aws-cn", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.cn-north-1.amazonaws.com.cn", Bucket: "b", AccessKey: "AKIDEXAMPLE", SecretKey: testS3Secret},
		{Name: "lookalike", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.notamazonaws.com", Bucket: "b", AccessKey: "AKIDEXAMPLE", SecretKey: testS3Secret},
	}
	cl := s3EngineTestCluster(t, providers...)
	cases := []struct {
		provider, version string
		want              string // "" = the line stays commented
	}{
		{"minio", "12.3.4", "Path"},
		{"minio", "11.4.2", "Path"},
		{"minio", "11.8.3", "Path"},
		{"minio", "10.11.7", "Path"},
		{"minio", "10.11.6", ""},
		{"minio", "10.6.17", "Path"},
		{"minio", "10.6.16", ""},
		{"minio", "11.2.3", "Path"},
		{"minio", "11.2.2", ""},
		{"minio", "10.5.27", ""},
		{"minio", "10.9.8", ""},
		{"app", "12.3.4", "Path"},
		{"lookalike", "12.3.4", "Path"},
		{"aws", "12.3.4", ""},
		{"aws-global", "12.3.4", ""},
		{"aws-cn", "12.3.4", ""},
	}
	for _, c := range cases {
		cl.Conf.ProvDbS3Provider = c.provider
		o := s3EngineOptions(t, renderS3EngineFor(cl, mariadb(c.version)))
		if o["loose_s3_host_name"] == "" {
			t.Fatalf("%s: no backend rendered: %v", c.provider, o)
		}
		if got := o["loose_s3_protocol_version"]; got != c.want {
			t.Errorf("%s on MariaDB %s: s3_protocol_version %q, want %q", c.provider, c.version, got, c.want)
		}
	}
	// unknown version, MySQL: commented
	cl.Conf.ProvDbS3Provider = "minio"
	mysql, _ := version.NewVersionFromString("MySQL", "8.4.3")
	for _, v := range []*version.Version{nil, mysql} {
		if got := s3EngineOptions(t, renderS3EngineFor(cl, v))["loose_s3_protocol_version"]; got != "" {
			t.Errorf("version %v: s3_protocol_version %q, want commented", v, got)
		}
	}
	// no backend: commented
	cl.Conf.ProvDbS3Provider = ""
	if got := s3EngineOptions(t, renderS3Engine(cl))["loose_s3_protocol_version"]; got != "" {
		t.Errorf("no backend: s3_protocol_version %q, want commented", got)
	}
}

// before the server answers, the version comes from its MariaDB image
func TestMariaDBImageVersion(t *testing.T) {
	for image, want := range map[string]bool{
		"mariadb:12.3.4": true, "docker.io/library/mariadb:11.8": true, "mariadb:10.11.7-ubi": true, "mariadb:latest": true,
		"mariadb": true, "quay.io/mariadb-foundation/mariadb-devel:11.4": true, "mariadb:10.6.16": false, "mariadb:10.5": false,
		"mysql:8.4": false, "percona:8.0": false, "": false,
	} {
		if got := s3PathStyleSupported(mariaDBImageVersion(image)); got != want {
			t.Errorf("%q: path-style %v, want %v", image, got, want)
		}
	}
}
