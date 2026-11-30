// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
)

func newEnginesBundleCluster(dbImage string, tags ...string) *Cluster {
	c := newIdentityCluster(dbImage, "", "")
	c.Conf.ProvDbDockerEnginesBundle = true
	c.Conf.ProvType = "docker"
	c.Configurator.SetDBTags(tags)
	return c
}

// The tags decide the engines; the switch, an image that is not an official MariaDB one, or no
// such tag render nothing at all.
func TestEnginesBundleEngines(t *testing.T) {
	for _, tc := range []struct {
		image string
		tags  []string
		on    bool
		want  string
	}{
		{"mariadb:13.0.2", []string{"s3", "duckdb", "innodb"}, true, "s3 duckdb"},
		{"mariadb:13.0.2", []string{"s3"}, true, "s3"},
		{"ghcr.io/mariadb/duckdb:13.0.2", []string{"duckdb"}, true, "duckdb"},
		{"ghcr.io/mariadb/mariadb:13.0.2", []string{"s3"}, true, "s3"},
		{"mariadb:13.0.2", []string{"innodb"}, true, ""},
		{"mariadb:13.0.2", []string{"s3"}, false, ""},
		{"mysql:8.4", []string{"s3"}, true, ""},
		{"someone/mariadb:13.0.2", []string{"s3"}, true, ""},
	} {
		c := newEnginesBundleCluster(tc.image, tc.tags...)
		c.Conf.ProvDbDockerEnginesBundle = tc.on
		if got := strings.Join(c.enginesBundleEngines(), " "); got != tc.want {
			t.Errorf("%s %v on=%v: %q, want %q", tc.image, tc.tags, tc.on, got, tc.want)
		}
	}
}

// OpenSVC: the init container of the database's own image, the read-only mount, the plugin
// directory and the library path on the database container, the volume directory; nothing off.
func TestEnginesBundleOpenSVC(t *testing.T) {
	off := newEnginesBundleCluster("mariadb:13.0.2")
	if s := off.openSVCGetEnginesBundleContainerSection(off.enginesBundleEngines()); len(s) != 0 {
		t.Fatalf("no tag: no init container, got %v", s)
	}
	db := map[string]string{"volume_mounts": "a:b", "environment": "X=1"}
	openSVCAddEnginesBundleToDBContainer(db, nil)
	if db["volume_mounts"] != "a:b" || db["environment"] != "X=1" || db["command"] != "" {
		t.Fatalf("off: the database container changed: %v", db)
	}

	c := newEnginesBundleCluster("mariadb:13.0.2", "s3", "duckdb")
	section := c.openSVCGetEnginesBundleContainerSection(c.enginesBundleEngines())
	for k, want := range map[string]string{
		"image": "{env.docker_image}", "detach": "false", "optional": "true", "rm": "true",
		"run_args": "--user 0:0", "entrypoint": "/bin/sh", "type": "docker",
		"volume_mounts": "/etc/localtime:/etc/localtime:ro {name}/engines:/bundle",
	} {
		if section[k] != want {
			t.Errorf("init container %s = %q, want %q", k, section[k], want)
		}
	}
	const suffix = ` | base64 -d | ENGINES='s3 duckdb' sh"`
	cmd := section["command"]
	if !strings.HasPrefix(cmd, `-c "echo `) || !strings.HasSuffix(cmd, suffix) {
		t.Fatalf("init command shape: %.60s ... %s", cmd, cmd[max(0, len(cmd)-60):])
	}
	script, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(cmd, `-c "echo `), suffix))
	if err != nil || strings.Contains(string(script), "@MOUNT@") || !strings.Contains(string(script), `MOUNT="`+enginesBundleMount+`"`) {
		t.Fatalf("the script carried: %v", err)
	}
	db = map[string]string{"volume_mounts": "a:b", "environment": "X=1"}
	openSVCAddEnginesBundleToDBContainer(db, c.enginesBundleEngines())
	if db["volume_mounts"] != "a:b {name}/engines:"+enginesBundleMount+":ro" || db["environment"] != "X=1 LD_LIBRARY_PATH="+enginesBundleMount+"/lib" ||
		db["command"] != "--plugin-dir="+enginesBundleMount+"/plugin" {
		t.Fatalf("the database container: %v", db)
	}
	galera := map[string]string{"command": "--wsrep-new-cluster"}
	openSVCAddEnginesBundleToDBContainer(galera, c.enginesBundleEngines())
	if galera["command"] != "--wsrep-new-cluster --plugin-dir="+enginesBundleMount+"/plugin" {
		t.Fatalf("a bootstrap command keeps its option: %q", galera["command"])
	}
	if got := c.OpenSVCGetVolumeDataSection()["directories"]; !strings.Contains(got, " engines") {
		t.Errorf("volume directories %q", got)
	}
}

// Kubernetes: the emptyDir, the init container of the database image, and the database
// container's mount, library path and plugin directory.
func TestEnginesBundleK8s(t *testing.T) {
	c := newEnginesBundleCluster("mariadb:13.0.2", "s3")
	s := &ServerMonitor{Name: "db1", ClusterGroup: c}
	dep := &appsv1.Deployment{}
	dep.Spec.Template.Spec.Containers = []apiv1.Container{{Name: "db1"}, {Name: "db1-dbjobs"}}
	c.k8sAddEnginesBundle(dep, s)
	spec := dep.Spec.Template.Spec
	if len(spec.InitContainers) != 1 || spec.InitContainers[0].Name != "db1-engines" || len(spec.Volumes) != 1 || spec.Volumes[0].EmptyDir == nil {
		t.Fatalf("init container and volume: %+v %+v", spec.InitContainers, spec.Volumes)
	}
	db := spec.Containers[0]
	if len(db.VolumeMounts) != 1 || !db.VolumeMounts[0].ReadOnly || db.VolumeMounts[0].MountPath != enginesBundleMount ||
		len(db.Env) != 1 || db.Env[0].Value != enginesBundleMount+"/lib" || len(db.Args) != 1 || db.Args[0] != "--plugin-dir="+enginesBundleMount+"/plugin" {
		t.Fatalf("the database container: %+v", db)
	}
	if len(spec.Containers[1].VolumeMounts) != 0 {
		t.Error("the jobs container is not the engines' business")
	}
	off := newEnginesBundleCluster("mysql:8.4", "s3")
	dep2 := &appsv1.Deployment{}
	off.k8sAddEnginesBundle(dep2, &ServerMonitor{Name: "db1", ClusterGroup: off})
	if len(dep2.Spec.Template.Spec.InitContainers) != 0 {
		t.Fatal("a MySQL image: nothing")
	}
}

// The script, run with stand-ins for dpkg-query, apt-get and dpkg-deb: the image's plugins always
// linked; an engine fetched once per release with its libraries; a second run fetches nothing; a
// failed download is a status, the plugins still linked, the exit code 0.
func TestEnginesBundleScript(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	script, err := os.ReadFile("../share/scripts/engines_bundle.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bundle, src, bin, calls := filepath.Join(dir, "bundle"), filepath.Join(dir, "plugin"), filepath.Join(dir, "bin"), filepath.Join(dir, "calls")
	for _, d := range []string{bundle, src, bin} {
		os.MkdirAll(d, 0755)
	}
	os.WriteFile(filepath.Join(src, "auth_ed25519.so"), []byte("std"), 0644)
	stub := func(name, body string) { os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0755) }
	stub("dpkg-query", `printf %s "1:13.0.2+maria~ubu2604"`)
	// apt-get: records its calls; update fails when APT_FAIL is set; the download writes one .deb
	stub("apt-get", `echo "apt-get $*" >> `+calls+`
case "$*" in *update*) [ -n "$APT_FAIL" ] && exit 1; exit 0;; esac
for a in "$@"; do case "$a" in Dir::Cache::archives=*) d="${a#Dir::Cache::archives=}";; esac; done
touch "$d/mariadb-plugin-s3.deb" "$d/libcurl4t64.deb"`)
	// dpkg-deb -x <deb> <root>: the engine's library, or a library
	stub("dpkg-deb", `case "$2" in *plugin-s3*) mkdir -p "$3`+src+`" && echo engine > "$3`+src+`/ha_s3.so";;
*) mkdir -p "$3/usr/lib/x86_64-linux-gnu" && echo curl > "$3/usr/lib/x86_64-linux-gnu/libcurl.so.4";; esac`)
	run := func(env ...string) {
		t.Helper()
		cmd := exec.Command("sh", "-c", string(script))
		cmd.Env = append(os.Environ(), append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "ENGINES_BUNDLE_DIR=" + bundle, "ENGINES_PLUGIN_SRC=" + src, "ENGINES=s3"}, env...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the script must never fail the init container: %v %s", err, out)
		}
	}
	read := func(p string) string {
		b, _ := os.ReadFile(filepath.Join(bundle, p))
		return strings.TrimSpace(string(b))
	}

	// a failed download: a status, the standard plugins linked
	run("APT_FAIL=1")
	if st := read("status"); !strings.HasPrefix(st, "failed apt-get update failed") {
		t.Fatalf("status %q", st)
	}
	if l, err := os.Readlink(filepath.Join(bundle, "plugin", "auth_ed25519.so")); err != nil || l != filepath.Join(src, "auth_ed25519.so") {
		t.Fatalf("the image's plugins must always be linked: %q %v", l, err)
	}
	// the fetch
	os.Remove(calls)
	run()
	if st := read("status"); st != "ok 1:13.0.2+maria~ubu2604 s3" {
		t.Fatalf("status %q", st)
	}
	if read("plugin/ha_s3.so") != "engine" || read("lib/libcurl.so.4") != "curl" || read("s3.release") != "1:13.0.2+maria~ubu2604" {
		t.Fatal("the engine, its library and its release marker")
	}
	if c := read("../calls"); !strings.Contains(c, "mariadb-plugin-s3=1:13.0.2+maria~ubu2604") || !strings.Contains(c, "--download-only") {
		t.Fatalf("the exact release, downloaded only: %s", c)
	}
	// a second run with the same release: no network
	os.Remove(calls)
	run()
	if _, err := os.Stat(calls); err == nil {
		t.Fatalf("a second run called apt-get: %s", read("../calls"))
	}
	if read("plugin/ha_s3.so") != "engine" {
		t.Fatal("the fetched engine must survive the relinking")
	}
}
