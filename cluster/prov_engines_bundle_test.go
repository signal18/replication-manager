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

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	osvcbackend "github.com/signal18/replication-manager/plugins/orchestrators/opensvc"

	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
)

func newEnginesBundleCluster(dbImage string, tags ...string) *Cluster {
	c := newIdentityCluster(dbImage, "", "")
	c.Conf.ProvDbDockerEnginesBundle = true
	c.Conf.ProvType = "docker"
	c.Configurator.SetTags(configurator.TypeDB, tags)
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
		// the configurator's myrocks tag fetches the rocksdb package
		{"mariadb:13.0.2", []string{"myrocks"}, true, "rocksdb"},
		{"ghcr.io/mariadb/duckdb:13.0.2", []string{"duckdb"}, true, "duckdb"},
		{"ghcr.io/mariadb/mariadb:13.0.2", []string{"s3"}, true, "s3"},
		// our ColumnStore image is the official one of its release plus ColumnStore: one server
		// carries ColumnStore (the image's), S3 and DuckDB (the bundle's)
		{"signal18/mariadb-columnstore:11.8", []string{"mcs", "s3", "duckdb"}, true, "s3 duckdb"},
		{"docker.io/signal18/mariadb-columnstore:11.8.9", []string{"duckdb"}, true, "duckdb"},
		{"signal18/mariadb-columnstore:11.8", []string{"mcs"}, true, ""},
		// on the official image the mcs tag fetches ColumnStore
		{"mariadb:12.3.4", []string{"mcs", "duckdb", "s3"}, true, "s3 duckdb columnstore"},
		{"mariadb:12.3.4", []string{"mcs"}, false, ""},
		{"someone/mariadb-columnstore:11.8", []string{"s3"}, true, ""},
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
	if s := off.openSVCGetEnginesBundleContainerSection(off.enginesBundleEngines(), "{env.docker_image}"); len(s) != 0 {
		t.Fatalf("no tag: no init container, got %v", s)
	}
	db := map[string]string{"volume_mounts": "a:b", "environment": "X=1"}
	openSVCAddEnginesBundleToDBContainer(db, nil)
	if db["volume_mounts"] != "a:b" || db["environment"] != "X=1" || db["command"] != "" {
		t.Fatalf("off: the database container changed: %v", db)
	}

	c := newEnginesBundleCluster("mariadb:13.0.2", "s3", "duckdb")
	section := c.openSVCGetEnginesBundleContainerSection(c.enginesBundleEngines(), "{env.docker_image}")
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
	jobs := map[string]string{"volume_mounts": "a:b", "environment": "X=1"}
	openSVCAddEnginesBundleToJobsContainer(jobs, c.enginesBundleEngines())
	if jobs["volume_mounts"] != "a:b {name}/engines:"+enginesBundleMount+":ro" || jobs["environment"] != "X=1" || jobs["command"] != "" {
		t.Fatalf("the jobs container: %v", jobs)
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
	// the jobs container sees the bundle read-only for its config check, nothing else (no library
	// path, no argument: its other tools are not concerned)
	jobs := spec.Containers[1]
	if len(jobs.VolumeMounts) != 1 || !jobs.VolumeMounts[0].ReadOnly || jobs.VolumeMounts[0].MountPath != enginesBundleMount || len(jobs.Env) != 0 || len(jobs.Args) != 0 {
		t.Errorf("the jobs container: %+v", jobs)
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
type bundleScriptRig struct {
	t                       *testing.T
	script                  []byte
	bundle, src, bin, calls string
	release                 string
}

func newBundleScriptRig(t *testing.T) *bundleScriptRig {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	script, err := os.ReadFile("../share/scripts/engines_bundle.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	r := &bundleScriptRig{t: t, script: script, bundle: filepath.Join(dir, "bundle"), src: filepath.Join(dir, "plugin"), bin: filepath.Join(dir, "bin"), calls: filepath.Join(dir, "calls"), release: "1:13.0.2+maria~ubu2604"}
	for _, d := range []string{r.bundle, r.src, r.bin} {
		os.MkdirAll(d, 0755)
	}
	os.WriteFile(filepath.Join(r.src, "auth_ed25519.so"), []byte("std"), 0644)
	stub := func(name, body string) {
		os.WriteFile(filepath.Join(r.bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0755)
	}
	stub("dpkg-query", `printf %s "`+r.release+`"`)
	// apt-get: records its calls; update fails with APT_FAIL; the download writes one .deb per
	// package named, except those the image has (INSTALLED), as apt would
	stub("apt-get", `echo "apt-get $*" >> `+r.calls+`
case "$*" in *update*) [ -n "$APT_FAIL" ] && exit 1; [ -n "$APT_WARN" ] && echo "W: Failed to fetch http://repo/InRelease  Temporary failure resolving 'repo'"; exit 0;; esac
for a in "$@"; do case " $MISSING " in *" $a "*) exit 100;; esac; done
for a in "$@"; do case "$a" in Dir::Cache::archives=*) d="${a#Dir::Cache::archives=}";; esac; done
for a in "$@"; do case "$a" in -*|Dir::*|install) ;; *) case " $INSTALLED " in *" $a "*) ;; *) touch "$d/${a}_${PKG_VERSION:-1}_amd64.deb";; esac;; esac; done`)
	// dpkg-deb -f <deb> Depends: DEPENDS; -x <deb> <root>: the engine's library, or a library
	stub("dpkg-deb", `if [ "$1" = -f ]; then printf %s "$DEPENDS"; exit 0; fi
n=$(basename "$2"); n="${n%%_*}"
case "$n" in mariadb-plugin-*) e="${n#mariadb-plugin-}"; mkdir -p "$3`+r.src+`" && echo engine > "$3`+r.src+`/ha_$e.so";;
*) mkdir -p "$3/usr/lib/x86_64-linux-gnu" && echo lib > "$3/usr/lib/x86_64-linux-gnu/$n.so.1";; esac
case "$n" in mariadb-plugin-columnstore) mkdir -p "$3/usr/bin" && printf '#!/bin/sh\n' > "$3/usr/bin/PrimProc" && chmod +x "$3/usr/bin/PrimProc" && echo udf > "$3`+r.src+`/libudf_mysql.so";;
mariadb-columnstore-cmapi) mkdir -p "$3/usr/share/columnstore/cmapi";; esac`)
	// apt-helper download-file <url> <file> SHA256:<sum>: records its call, fails with CMAPI_FAIL
	stub("apt-helper", `echo "apt-helper $*" >> `+r.calls+`
[ -n "$CMAPI_FAIL" ] && exit 100
touch "$3"`)
	return r
}

func (r *bundleScriptRig) run(engines string, env ...string) {
	r.t.Helper()
	cmd := exec.Command("sh", "-c", string(r.script))
	base := []string{"PATH=" + r.bin + ":" + os.Getenv("PATH"), "ENGINES_BUNDLE_DIR=" + r.bundle, "ENGINES_PLUGIN_SRC=" + r.src, "ENGINES=" + engines,
		"DEPENDS=mariadb-server (= " + r.release + "), libc6 (>= 2.38)"}
	cmd.Env = append(append(os.Environ(), base...), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("the script must never fail the init container: %v %s", err, out)
	}
}

func (r *bundleScriptRig) read(p string) string {
	b, _ := os.ReadFile(filepath.Join(r.bundle, p))
	return strings.TrimSpace(string(b))
}

func (r *bundleScriptRig) apt() string {
	b, _ := os.ReadFile(r.calls)
	os.Remove(r.calls)
	return string(b)
}

func TestEnginesBundleScript(t *testing.T) {
	r := newBundleScriptRig(t)
	// a failed download: a status, the standard plugins linked
	r.run("s3", "APT_FAIL=1")
	if st := r.read("status"); !strings.HasPrefix(st, "failed apt-get update failed") {
		t.Fatalf("status %q", st)
	}
	if l, err := os.Readlink(filepath.Join(r.bundle, "plugin", "auth_ed25519.so")); err != nil || l != filepath.Join(r.src, "auth_ed25519.so") {
		t.Fatalf("the image's plugins must always be linked: %q %v", l, err)
	}
	// the fetch, unpinned, kept because it depends on the exact release
	r.apt()
	r.run("s3")
	if st := r.read("status"); st != "ok "+r.release+" s3" {
		t.Fatalf("status %q", st)
	}
	if r.read("plugin/ha_s3.so") != "engine" || r.read("s3.release") != r.release {
		t.Fatal("the engine and its release marker")
	}
	if c := r.apt(); !strings.Contains(c, "--download-only") || !strings.Contains(c, " mariadb-plugin-s3") || strings.Contains(c, "mariadb-plugin-s3=") {
		t.Fatalf("downloaded only, unpinned: %s", c)
	}
	// a second run with the same release: no network
	r.run("s3")
	if c := r.apt(); c != "" {
		t.Fatalf("a second run called apt-get: %s", c)
	}
	if r.read("plugin/ha_s3.so") != "engine" {
		t.Fatal("the fetched engine must survive the relinking")
	}
}

// TidesDB's package version is <release>-<engine version>: fetched unpinned, kept because its
// Depends names the server's exact release; its undeclared library comes as an extra.
func TestEnginesBundleScriptTidesDB(t *testing.T) {
	r := newBundleScriptRig(t)
	r.run("tidesdb:libsnappy1v5", "PKG_VERSION=1:13.0.2-5.2.1+maria~ubu2604")
	if st := r.read("status"); st != "ok "+r.release+" tidesdb" {
		t.Fatalf("status %q", st)
	}
	if r.read("plugin/ha_tidesdb.so") != "engine" || r.read("lib/libsnappy1v5.so.1") != "lib" {
		t.Fatal("the engine and its undeclared library")
	}
	if c := r.apt(); !strings.Contains(c, "mariadb-plugin-tidesdb libsnappy1v5") {
		t.Fatalf("the extra is downloaded with the package: %s", c)
	}
}

// A package built for another release is refused, whatever apt found: a failed status.
func TestEnginesBundleScriptOtherRelease(t *testing.T) {
	r := newBundleScriptRig(t)
	r.run("s3", "DEPENDS=mariadb-server (= 1:13.0.1+maria~ubu2604), libcurl4t64")
	if st := r.read("status"); !strings.Contains(st, "failed s3: mariadb-plugin-s3 is not built for "+r.release) {
		t.Fatalf("status %q", st)
	}
	if _, err := os.Stat(filepath.Join(r.bundle, "plugin", "ha_s3.so")); err == nil {
		t.Fatal("a package of another release must never be installed")
	}
}

// An extra the image already has is not downloaded: only what is missing comes.
func TestEnginesBundleScriptExtraOnlyWhenMissing(t *testing.T) {
	r := newBundleScriptRig(t)
	r.run("tidesdb:libsnappy1v5", "INSTALLED=libsnappy1v5")
	if st := r.read("status"); st != "ok "+r.release+" tidesdb" {
		t.Fatalf("status %q", st)
	}
	if _, err := os.Stat(filepath.Join(r.bundle, "lib", "libsnappy1v5.so.1")); err == nil {
		t.Fatal("an extra the image has must not be copied")
	}
}

// The ENGINES value carries each engine's extra packages.
func TestEnginesBundleSpec(t *testing.T) {
	if got := enginesBundleSpec([]string{"s3", "duckdb", "tidesdb"}); got != "s3 duckdb tidesdb:libsnappy1v5" {
		t.Fatalf("spec %q", got)
	}
	c := newEnginesBundleCluster("mariadb:13.1.2", "tidesdb")
	if got := strings.Join(c.enginesBundleEngines(), " "); got != "tidesdb" {
		t.Fatalf("the tidesdb tag: %q", got)
	}
}

// The Spider shard proxy: Spider from MariaDB's own package on an official image, no tag needed;
// the same init container, mount, plugin directory and library path as a database; nothing on
// another image (the former default signal18/mariadb104-spider ships it, a cluster that sets it
// keeps it) or without a volume.
func TestEnginesBundleShardProxy(t *testing.T) {
	c := newEnginesBundleCluster("mariadb:13.0.2")
	c.Conf.ProvProxType, c.Conf.ProvProxDiskType = "docker", "volume"
	c.Conf.ProvProxShardingImg = "signal18/mariadb104-spider"
	if e := c.shardProxyEnginesBundle(); e != nil {
		t.Fatalf("the historical image ships Spider: %v", e)
	}
	c.Conf.ProvProxShardingImg = "mariadb:11.8"
	if e := c.shardProxyEnginesBundle(); len(e) != 1 || e[0] != "spider" {
		t.Fatalf("an official image: %v, want spider", e)
	}
	c.Conf.ProvProxDiskType = "loopback"
	if e := c.shardProxyEnginesBundle(); e != nil {
		t.Fatalf("no volume, no bundle: %v", e)
	}
	c.Conf.ProvProxDiskType = "volume"
	c.Conf.ProvDbDockerEnginesBundle = false
	if e := c.shardProxyEnginesBundle(); e != nil {
		t.Fatalf("the switch off: %v", e)
	}
	c.Conf.ProvDbDockerEnginesBundle = true

	prx := newTestKindProxy(c, config.ConstProxySpider, func(b *Proxy) {
		b.Type, b.Host, b.Port, b.Name, b.ClusterGroup = "shardproxy", "10.0.0.5", "3307", "10.0.0.5", c
	})
	sections := c.OpenSVCGetProxyTemplateSectionMap("", prx)
	init := sections["container#04"]
	if init["image"] != "{env.shardproxy_img}" || init["volume_mounts"] != "/etc/localtime:/etc/localtime:ro {name}/engines:/bundle" || !strings.HasSuffix(init["command"], ` | base64 -d | ENGINES='spider' sh"`) {
		t.Fatalf("the shard proxy's init container: %v", init)
	}
	p := sections["container#prx"]
	if !strings.Contains(p["volume_mounts"], "{name}/engines:"+enginesBundleMount+":ro") || !strings.Contains(p["environment"], "LD_LIBRARY_PATH="+enginesBundleMount+"/lib") ||
		p["command"] != "--plugin-dir="+enginesBundleMount+"/plugin" {
		t.Fatalf("the shard proxy container: %v", p)
	}
	if !strings.Contains(sections["volume#01"]["directories"], "engines") {
		t.Fatalf("the volume directory: %v", sections["volume#01"])
	}
	c.Conf.ProvProxShardingImg = "signal18/mariadb104-spider"
	sections = c.OpenSVCGetProxyTemplateSectionMap("", prx)
	if _, ok := sections["container#04"]; ok || sections["container#prx"]["command"] != "" {
		t.Fatalf("the historical image: nothing rendered, got %v", sections["container#prx"])
	}
}

// Spider through the same script: no extra package, the same release rule.
func TestEnginesBundleScriptSpider(t *testing.T) {
	r := newBundleScriptRig(t)
	r.run("spider")
	if st := r.read("status"); st != "ok "+r.release+" spider" || r.read("plugin/ha_spider.so") != "engine" {
		t.Fatalf("status %q", st)
	}
}

// One engine the release's repository lacks (no DuckDB package for 13.0.2) is a failure of its own:
// the others are fetched all the same, the status says both (dev4-dwh 30/11).
func TestEnginesBundleScriptOneEngineMissing(t *testing.T) {
	r := newBundleScriptRig(t)
	r.run("duckdb rocksdb", "MISSING=mariadb-plugin-duckdb")
	st := r.read("status")
	if !strings.HasPrefix(st, "failed duckdb: cannot download mariadb-plugin-duckdb") || !strings.HasSuffix(st, "ok "+r.release+" rocksdb") {
		t.Fatalf("status %q", st)
	}
	if r.read("plugin/ha_rocksdb.so") != "engine" || r.read("plugin/ha_duckdb.so") != "" {
		t.Fatal("RocksDB must be fetched, DuckDB not")
	}
}

// An update that fetched nothing (no network: apt-get update exits 0 with warnings) is the reason a
// download then fails, given in the status; and the bundle's container joins the service's network.
func TestEnginesBundleScriptNoNetwork(t *testing.T) {
	r := newBundleScriptRig(t)
	r.run("rocksdb", "APT_WARN=1", "MISSING=mariadb-plugin-rocksdb")
	if st := r.read("status"); !strings.Contains(st, "rocksdb: cannot download mariadb-plugin-rocksdb") || !strings.Contains(st, "Temporary failure resolving") {
		t.Fatalf("status %q", st)
	}
	c := newIdentityCluster("mariadb:13.0.2", "", "")
	c.Conf.ProvType = "docker"
	if s := c.openSVCGetEnginesBundleContainerSection([]string{"rocksdb"}, "{env.docker_image}"); s["netns"] != "container#01" {
		t.Fatalf("the bundle container must join the service's network: %v", s["netns"])
	}
}

// ColumnStore (the mcs tag): the package with the tools the entrypoint needs, and CMAPI from its
// pinned URL checked against its SHA256, kept whole as columnstore/root; the engine and its UDF
// library in the plugin directory; a second run fetches nothing; a CMAPI that cannot be fetched is
// a failure of ColumnStore alone.
func TestEnginesBundleScriptColumnstore(t *testing.T) {
	r := newBundleScriptRig(t)
	helper := "APT_HELPER=" + filepath.Join(r.bin, "apt-helper")
	cmapi := []string{"CMAPI_PACKAGE_URL=https://repo/cmapi.deb", "CMAPI_PACKAGE_SHA256=abc"}
	r.run("duckdb columnstore:curl,iproute2", append(cmapi, helper, "CMAPI_FAIL=1")...)
	if st := r.read("status"); !strings.HasPrefix(st, "failed columnstore: cannot download CMAPI") || !strings.HasSuffix(st, "ok "+r.release+" duckdb") {
		t.Fatalf("status %q", st)
	}
	if _, err := os.Stat(filepath.Join(r.bundle, "columnstore")); err == nil {
		t.Fatal("no tree without CMAPI")
	}
	r.apt()
	r.run("columnstore:curl,iproute2", append(cmapi, helper)...)
	if st := r.read("status"); st != "ok "+r.release+" columnstore" {
		t.Fatalf("status %q", st)
	}
	c := r.apt()
	if !strings.Contains(c, " mariadb-plugin-columnstore curl iproute2") || !strings.Contains(c, "apt-helper download-file https://repo/cmapi.deb ") || !strings.Contains(c, " SHA256:abc") {
		t.Fatalf("the package, its extras and CMAPI checked: %s", c)
	}
	if r.read("plugin/ha_columnstore.so") != "engine" || r.read("plugin/libudf_mysql.so") != "udf" {
		t.Fatal("the engine and its UDF library")
	}
	for _, p := range []string{"columnstore/root/usr/bin/PrimProc", "columnstore/root/usr/share/columnstore/cmapi"} {
		if _, err := os.Stat(filepath.Join(r.bundle, p)); err != nil {
			t.Fatalf("the tree: %v", err)
		}
	}
	r.run("columnstore:curl,iproute2", append(cmapi, helper)...)
	if c := r.apt(); c != "" {
		t.Fatalf("a second run fetched again: %s", c)
	}
}

// OpenSVC with ColumnStore from the bundle: CMAPI's pinned package in the init command, the
// database container runs the ColumnStore entrypoint with the server's arguments, ColumnStore's
// volume directories, /dev/shm and the stop timeout of the BRM save. Our ColumnStore image keeps
// its own entrypoint; Kubernetes is not given ColumnStore.
func TestEnginesBundleColumnstoreOpenSVC(t *testing.T) {
	c := newEnginesBundleCluster("mariadb:12.3.4", "mcs", "duckdb")
	engines := c.enginesBundleEngines()
	if !enginesBundleHasColumnstore(engines) || !c.HasColumnstore() {
		t.Fatalf("engines %v", engines)
	}
	cmd := c.openSVCGetEnginesBundleContainerSection(engines, "{env.docker_image}")["command"]
	if !strings.HasSuffix(cmd, ` | base64 -d | ENGINES='duckdb columnstore:curl,iproute2' CMAPI_PACKAGE_URL='`+columnstoreCMAPIURL+`' CMAPI_PACKAGE_SHA256='`+columnstoreCMAPISHA256+`' sh"`) {
		t.Fatalf("init command: %s", cmd[max(0, len(cmd)-300):])
	}
	db := map[string]string{"volume_mounts": "a:b", "environment": "X=1"}
	openSVCAddEnginesBundleToDBContainer(db, engines)
	if db["entrypoint"] != "/bin/bash" || db["command"] != columnstoreEntrypoint+" --plugin-dir="+enginesBundleMount+"/plugin" {
		t.Fatalf("the database container: %v", db)
	}
	if got := c.OpenSVCGetVolumeDataSection()["directories"]; !strings.Contains(got, " "+columnstoreVolumeDir+" "+columnstoreEtcVolumeDir) {
		t.Errorf("volume directories %q", got)
	}
	s := &ServerMonitor{Name: "db1", URL: "db1:3306", Host: "db1", ClusterGroup: c}
	if sec := s.OpenSVCGetDBContainerSection(); !strings.Contains(sec["volume_mounts"], ":/var/lib/columnstore:rw") || sec["stop_timeout"] != "5m" {
		t.Errorf("container#db: %v", sec)
	}

	// unprovisioned with its /dev/shm volume, as the columnstore topology's
	if got := strings.Join(osvcbackend.Objects(c.describeOpenSVCUnprovision(&ServerMonitor{ServiceName: "dwh/svc/db1", Name: "db1"})), " "); !strings.HasSuffix(got, "/vol/db1-shm") {
		t.Errorf("unprovisioned objects: %s", got)
	}

	img := newEnginesBundleCluster("signal18/mariadb-columnstore:11.8", "mcs", "duckdb")
	plain := map[string]string{"volume_mounts": "a:b"}
	openSVCAddEnginesBundleToDBContainer(plain, img.enginesBundleEngines())
	if plain["entrypoint"] != "" || img.HasColumnstore() {
		t.Fatalf("our image keeps its entrypoint: %v", plain)
	}
	if tag, ok := EnginesBundleLoads(img.Conf, img.Conf.ProvDbImg, "columnstore"); tag != "mcs" || ok {
		t.Fatalf("our image: ColumnStore not from the bundle, got %q %v", tag, ok)
	}

	dep := &appsv1.Deployment{}
	dep.Spec.Template.Spec.Containers = []apiv1.Container{{Name: "db1"}}
	c.k8sAddEnginesBundle(dep, s)
	if cmd := dep.Spec.Template.Spec.InitContainers[0].Command[2]; !strings.Contains(cmd, "ENGINES='duckdb'") {
		t.Fatalf("Kubernetes: no ColumnStore, got %.200s", cmd[max(0, len(cmd)-120):])
	}
}

// The ColumnStore entrypoint is valid bash (it runs as the container's entrypoint).
func TestColumnstoreEntrypointSyntax(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	if out, err := exec.Command("bash", "-n", "../share/scripts/columnstore_entrypoint.sh").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}

// The entrypoint's process lookup: a zombie never counts as running (a stop waited 900 s on
// "[DMLProc] <defunct>"), a name over 15 characters (WriteEngineServer) is found by its executable.
func TestColumnstoreEntrypointProcPids(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	bin := t.TempDir()
	ps := "#!/bin/sh\nprintf '%s\\n' '  450 Z    [DMLProc] <defunct>' '  456 Sl   /usr/bin/DMLProc' '  446 Sl   /usr/bin/WriteEngineServer' '  452 Z    [DDLProc] <defunct>'\n"
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(ps), 0755); err != nil {
		t.Fatal(err)
	}
	script := `eval "$(sed -n '/^proc_pids()/,/^}/p;/^proc_alive()/,/^}/p' ../share/scripts/columnstore_entrypoint.sh)"
echo "dml=$(proc_pids DMLProc) wes=$(proc_pids WriteEngineServer)"; proc_alive DDLProc && echo ddl-alive || echo ddl-dead`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "dml=456 wes=446\nddl-dead" {
		t.Fatalf("%v %q", err, out)
	}
}

// ColumnStore's thread keys: the entrypoint records what replication-manager set from its thread
// file; with the file gone (prov-db-columnstore-threads off) it removes only the keys that still
// hold replication-manager's value, each logged with its command; a key the client changed stays.
func TestColumnstoreEntrypointRepmanThreads(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	threads := filepath.Join(dir, "threads.settings")
	os.WriteFile(threads, []byte("# test\nDBBC NumThreads 16\nRowAggregation RowAggrThreads 16\nRowAggregation RowAggrBuckets 64\n"), 0644)
	script := `eval "$(sed -n '/^log()/p;/^apply_settings()/,/^}/p;/^apply_settings_file()/,/^}/p;/^record_repman_threads()/,/^}/p;/^remove_repman_threads()/,/^}/p' ../share/scripts/columnstore_entrypoint.sh)"
store="$DIR/xml"; : >"$store"
mcsGetConfig() { grep "^$1/$2=" "$store" | cut -d= -f2; }
mcsSetConfig() { if [ "$1" = -x ]; then grep -v "^$2/$3=" "$store" >"$store.n"; mv "$store.n" "$store"; else grep -v "^$1/$2=" "$store" >"$store.n"; echo "$1/$2=$3" >>"$store.n"; mv "$store.n" "$store"; fi; }
gosu() { shift; local c; c="$(basename "$1")"; shift; "$c" "$@"; }
CS_SETTINGS="$DIR/none" CS_THREADS="$DIR/threads.settings" CS_THREADS_MARK="$DIR/mark"
apply_settings >/dev/null
echo "set: $(sort "$store" | tr '\n' ' ')"
mcsSetConfig RowAggregation RowAggrBuckets 128   # the client's own value since
CS_THREADS="$DIR/gone"
apply_settings | sed 's/^.*columnstore-entrypoint: //'
echo "left: $(sort "$store" | tr '\n' ' ') mark=$( [ -e "$DIR/mark" ] && echo yes || echo no)"`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "DIR="+dir)
	out, err := cmd.CombinedOutput()
	got := string(out)
	for _, want := range []string{
		"set: DBBC/NumThreads=16 RowAggregation/RowAggrBuckets=64 RowAggregation/RowAggrThreads=16",
		"Columnstore.xml DBBC/NumThreads removed (replication-manager's 16, its switch off): mcsSetConfig -x DBBC NumThreads 16",
		"Columnstore.xml RowAggregation/RowAggrBuckets kept: 128 is not the value replication-manager set (64)",
		"left: RowAggregation/RowAggrBuckets=128  mark=no",
	} {
		if err != nil || !strings.Contains(got, want) {
			t.Fatalf("%v: want %q in\n%s", err, want, got)
		}
	}
}

// ColumnStore's disk aggregation and join: the temporary file directory (a path) is set and its
// directory made; one switch off while the file stays (threads on), only its key is removed.
func TestColumnstoreEntrypointRepmanDiskSettings(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "s.settings"), []byte("DBBC NumThreads 16\nRowAggregation AllowDiskBasedAggregation Y\nHashJoin AllowDiskBasedJoin Y\nSystemConfig SystemTempFileDir "+dir+"/cstmp\n"), 0644)
	script := `eval "$(sed -n '/^log()/p;/^make_temp_dir()/,/^}/p;/^apply_settings()/,/^}/p;/^apply_settings_file()/,/^}/p;/^record_repman_threads()/,/^}/p;/^remove_repman_threads()/,/^}/p' ../share/scripts/columnstore_entrypoint.sh | sed 's#/usr/bin/mcsGetConfig#mcsGetConfig#')"
store="$DIR/xml"; : >"$store"
mcsGetConfig() { grep "^$1/$2=" "$store" | cut -d= -f2; }
mcsSetConfig() { if [ "$1" = -x ]; then grep -v "^$2/$3=" "$store" >"$store.n"; mv "$store.n" "$store"; else grep -v "^$1/$2=" "$store" >"$store.n"; echo "$1/$2=$3" >>"$store.n"; mv "$store.n" "$store"; fi; }
gosu() { shift; local c; c="$(basename "$1")"; shift; "$c" "$@"; }
CS_SETTINGS="$DIR/none" CS_THREADS="$DIR/s.settings" CS_THREADS_MARK="$DIR/mark"
apply_settings >/dev/null
echo "set: $(sort "$store" | tr '\n' ' ') tmpdir=$( [ -d "$DIR/cstmp" ] && echo yes || echo no)"
grep -v AllowDiskBasedJoin "$DIR/s.settings" >"$DIR/s.n"; mv "$DIR/s.n" "$DIR/s.settings"
apply_settings | sed 's/^.*columnstore-entrypoint: //'
echo "left: $(sort "$store" | tr '\n' ' ')"`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "DIR="+dir)
	out, err := cmd.CombinedOutput()
	got := string(out)
	for _, want := range []string{
		"set: DBBC/NumThreads=16 HashJoin/AllowDiskBasedJoin=Y RowAggregation/AllowDiskBasedAggregation=Y SystemConfig/SystemTempFileDir=" + dir + "/cstmp  tmpdir=yes",
		"Columnstore.xml HashJoin/AllowDiskBasedJoin removed (replication-manager's Y, its switch off): mcsSetConfig -x HashJoin AllowDiskBasedJoin Y",
		"left: DBBC/NumThreads=16 RowAggregation/AllowDiskBasedAggregation=Y SystemConfig/SystemTempFileDir=" + dir + "/cstmp ",
	} {
		if err != nil || !strings.Contains(got, want) {
			t.Fatalf("%v: want %q in\n%s", err, want, got)
		}
	}
}

// The jobs launcher's TERM handler, as PID 1 of the jobs container: it stops the job in flight
// and exits, never signals PID 1 (itself: the handler re-entered until bash overflowed its stack).
func TestDbjobsLauncherSigtermHandler(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	script := `eval "$(sed -n '/^function sigterm_handler()/,/^}/p' ../share/scripts/dbjobs_launcher_with_sigterm.sh)"
kill() { echo "kill $*"; }
job_pid=4242 LAUNCHER_PID=1
( sigterm_handler ); echo "exit=$?"
job_pid="" LAUNCHER_PID=77
( sigterm_handler ); echo "exit=$?"`
	out, err := exec.Command("bash", "-c", script).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "kill -TERM 4242\nexit=0\nkill -TERM 1\nexit=0" {
		t.Fatalf("%v %q", err, out)
	}
}

// ColumnStore's core count on cgroup v2: the container's own cgroup has an empty cpuset.cpus,
// which ColumnStore counts as one core (2 PrimProc threads on a 16-core server). The entrypoint
// sets PrimitiveServers/NumCores to the CPU quota then, and only then: a filled cpuset, no
// CGroup, or a NumCores already set are left alone.
func TestColumnstoreEntrypointNumCores(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	script := `eval "$(sed -n '/^log()/p;/^configure_cores()/,/^}/p' ../share/scripts/columnstore_entrypoint.sh)"
store="$DIR/xml"; : >"$store"
mcsGetConfig() { grep "^$1/$2=" "$store" | cut -d= -f2; }
mcsSetConfig() { grep -v "^$1/$2=" "$store" >"$store.n"; echo "$1/$2=$3" >>"$store.n"; mv "$store.n" "$store"; }
gosu() { shift; local c; c="$(basename "$1")"; shift; "$c" "$@"; }
export CS_CGROUP_ROOT="$DIR/cg"; mkdir -p "$DIR/cg"
: >"$DIR/cg/cgroup.controllers"; : >"$DIR/cg/cpuset.cpus"; echo "1600000 100000" >"$DIR/cg/cpu.max"
configure_cores >/dev/null; echo "no group: $(cat "$store")"
mcsSetConfig SystemConfig CGroup .
configure_cores | sed 's/^.*columnstore-entrypoint: //'
echo "quota: $(grep NumCores "$store")"
configure_cores | sed 's/^.*columnstore-entrypoint: //'
grep -v NumCores "$store" >"$store.n"; mv "$store.n" "$store"; echo "0-7" >"$DIR/cg/cpuset.cpus"
configure_cores; echo "cpuset: $(grep -c NumCores "$store")"`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "DIR="+t.TempDir())
	out, err := cmd.CombinedOutput()
	got := string(out)
	for _, want := range []string{
		"no group: \n",
		"Columnstore.xml PrimitiveServers/NumCores = 16 (cgroup v2 cpuset.cpus empty: ColumnStore would count 1 core): mcsSetConfig PrimitiveServers NumCores 16",
		"quota: PrimitiveServers/NumCores=16",
		"Columnstore.xml PrimitiveServers/NumCores kept (set already)",
		"cpuset: 0",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s (%v)", want, got, err)
		}
	}
}
