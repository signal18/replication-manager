package cluster

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
)

// hostInstalledTestProxy is a proxy the on-premise path installs on a host of its own
// (HostInstalledProxy), as ProxySQL (plugins/proxies/proxysql), which this package cannot build.
type hostInstalledTestProxy struct{ Proxy }

func (p *hostInstalledTestProxy) OnPremiseProvisionService() error { return nil }
func (p *hostInstalledTestProxy) OnPremiseUnprovisionService()     {}
func (p *hostInstalledTestProxy) OnPremiseStartService() error     { return nil }
func (p *hostInstalledTestProxy) OnPremiseStopService() error      { return nil }
func (p *hostInstalledTestProxy) OwnHost() bool                    { return true }

func testHostProxy(cl *Cluster) *hostInstalledTestProxy {
	return &hostInstalledTestProxy{Proxy: Proxy{Name: "prx1", Host: "10.0.0.8", Port: "6032", Type: config.ConstProxySqlproxy, ClusterGroup: cl}}
}

// A proxy's VM goes through the same contract as a database server's: kind proxy, the proxy
// template and size, the image to build a missing template from; recorded in prov-db-host-vmids
// under the proxy's host:port, removed with it when destroyed.
func TestHostContractProxyKind(t *testing.T) {
	cl, _ := hostContractCluster(t, config.ConstOrchestratorScript)
	dir := t.TempDir()
	cl.Conf.ProvOrchestratorScript = fakeOrchestratorScript(t, dir, `case "$1" in
provision-host) echo '{"vmid":"301","node":"pve1"}'; echo "stop here" >&2; exit 1 ;;
unprovision-host) echo '{"state":"destroyed"}' ;;
esac
exit 0`)
	cl.Conf.OnPremiseSSHPrivateKey = writeTestSSHKey(t)
	cl.Conf.ProvProxyHostTemplate = "pve1/9100"
	cl.Conf.ProvProxCores, cl.Conf.ProvProxMem, cl.Conf.ProvProxDisk = "1", "512", "6G"
	cl.Conf.ProvDbHostImageURL, cl.Conf.ProvDbHostImageChecksum = "https://example.test/img.qcow2", strings.Repeat("AB", 64)
	o := cl.rawOrchestrator().(*scriptOrchestrator)
	prx := testHostProxy(cl)
	err := o.Provision(o.cluster.describeHostIdentity(ProxyHost(prx)))
	if err == nil || !strings.Contains(err.Error(), "stop here") {
		t.Fatalf("provision: %v", err)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	if !strings.HasPrefix(string(argv), "provision-host proxy 10.0.0.8 6032 ") {
		t.Fatalf("argv %q", argv)
	}
	env, _ := os.ReadFile(filepath.Join(dir, "env"))
	for _, want := range []string{"REPLICATION_MANAGER_HOST_TEMPLATE=pve1/9100", "REPLICATION_MANAGER_HOST_CORES=1",
		"REPLICATION_MANAGER_HOST_MEMORY_MB=512", "REPLICATION_MANAGER_HOST_DISK_GB=6", "REPLICATION_MANAGER_HOST_NAME=prx1.",
		"REPLICATION_MANAGER_HOST_IMAGE_URL=https://example.test/img.qcow2",
		"REPLICATION_MANAGER_HOST_IMAGE_CHECKSUM=" + strings.Repeat("ab", 64), "REPLICATION_MANAGER_KIND=proxy",
		"REPLICATION_MANAGER_HOST_PORTS=6032\n", "REPLICATION_MANAGER_ORCHESTRATOR_WIRE_VERSION=2\n"} {
		if !strings.Contains(string(env), want) {
			t.Errorf("no %s in the environment", want)
		}
	}
	if cl.Conf.ProvDbHostVmids != "10.0.0.8:6032=pve1/301" {
		t.Fatalf("not recorded: %q", cl.Conf.ProvDbHostVmids)
	}
	if err := o.Unprovision(o.cluster.describeHostIdentity(ProxyHost(prx))); err != nil || cl.Conf.ProvDbHostVmids != "" {
		t.Fatalf("unprovision: %v %q", err, cl.Conf.ProvDbHostVmids)
	}
	if argv, _ := os.ReadFile(filepath.Join(dir, "argv")); !strings.HasPrefix(string(argv), "unprovision-host proxy ") {
		t.Fatalf("argv %q", argv)
	}
}

// Without prov-proxy-host-template nothing is asked for a proxy (today's behaviour, T14), on
// the script backend and on Proxmox (the script contract with the delivered executable).
func TestProxyHostOffWithoutTemplate(t *testing.T) {
	cl, _ := hostContractCluster(t, config.ConstOrchestratorScript)
	dir := t.TempDir()
	cl.Conf.ProvOrchestratorScript = fakeOrchestratorScript(t, dir, `exit 1`)
	o := cl.rawOrchestrator().(*scriptOrchestrator)
	if err := o.Provision(o.cluster.describeHostIdentity(ProxyHost(testHostProxy(cl)))); err != nil {
		t.Fatalf("script: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "argv")); err == nil {
		t.Fatal("the executable was run for a proxy without a template")
	}
	cl, _ = hostContractCluster(t, config.ConstOrchestratorProxmox)
	if err := cl.Orchestrator().Provision(cl.describeHostIdentity(ProxyHost(testHostProxy(cl)))); err != nil {
		t.Fatalf("proxmox: %v", err)
	}
	cl.Conf.ProvProxyHostTemplate = "pve1/9100"
	if err := cl.Orchestrator().Provision(cl.describeHostIdentity(ProxyHost(testHostProxy(cl)))); err == nil || !strings.Contains(err.Error(), "prov-proxy-host-template") {
		t.Fatalf("proxmox without its executable: %v", err)
	}
}

// One suffix for the proxies' hosts: the VM's published name on a backend that creates hosts
// when the proxies get VMs, nothing for a host the operator provides, the Service name of the
// container orchestrators otherwise.
func TestProxyHostSuffix(t *testing.T) {
	cl, _ := hostContractCluster(t, config.ConstOrchestratorProxmox)
	cl.Name = "c1"
	cl.Conf.ProvNetCNI, cl.Conf.ProvOrchestratorCluster = true, "svc.lab.test"
	if got := cl.proxyHostSuffix("", true); got != "" {
		t.Fatalf("no proxy template: %q", got)
	}
	cl.Conf.ProvProxyHostTemplate = "pve1/9000"
	if got := cl.proxyHostSuffix("", true); got != ".c1.svc.lab.test" {
		t.Fatalf("proxy template: %q", got)
	}
	// a proxy type that gets no VM (HAProxy, MaxScale) keeps the operator's name
	if got := cl.proxyHostSuffix("", false); got != "" {
		t.Fatalf("a proxy without a VM renamed: %q", got)
	}
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOpenSVC
	cl.Orchestrators = nil
	if got := cl.proxyHostSuffix("", true); got != ".c1.svc.svc.lab.test" {
		t.Fatalf("opensvc: %q", got)
	}
	if got := cl.proxyHostSuffix("", false); got != ".c1.svc.svc.lab.test" {
		t.Fatalf("opensvc keeps its Service name for every proxy type: %q", got)
	}
	if got := cl.proxyHostSuffix("parent", true); got != ".parent.svc.svc.lab.test" {
		t.Fatalf("opensvc child: %q", got)
	}
	cl.Conf.ProvNetCNI = false
	if got := cl.proxyHostSuffix("", true); got != "" {
		t.Fatalf("no cni: %q", got)
	}
}

// guestInstall is the guest installation script of a database server (Proxy nil) or of a proxy
// of type typ, for a cluster with the allocator preload preload and the database tags tags.
func guestInstall(t *testing.T, typ string, preload string, tags ...string) string {
	t.Helper()
	cl := &Cluster{Name: "c1", Conf: &config.Config{ProvDBDockerJemallocPreload: preload, ProvCores: "4"}}
	for _, tag := range tags {
		cl.Configurator.AddTag(configurator.TypeDB, tag)
	}
	target := HostTarget{}
	if typ != "" {
		target.Proxy = newTestKindProxy(cl, typ, func(b *Proxy) { *b = Proxy{Type: typ, Name: "prx1", ClusterGroup: cl} })
	}
	fragment, jemalloc, err := cl.guestInstallFragment(target, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	return guestPackagesScript(fragment, jemalloc, "/run/m.rc")
}

// The packages script installs only what is missing, per product, enables the product at boot,
// and is valid shell; the product part is the tree's install script, the redhat one identical.
func TestGuestPackagesScript(t *testing.T) {
	for typ, want := range map[string][]string{
		"":                        {"mariadb-server", "libjemalloc2", `jemalloc="libjemalloc.so.2"`, "systemctl enable mariadb", "rm -f /etc/mysql/my.cnf"},
		config.ConstProxySqlproxy: {proxysqlAptRepository, `need="$need proxysql"`, "systemctl enable proxysql"},
		config.ConstProxyHaproxy:  {`need="$need haproxy"`, "systemctl enable haproxy"},
	} {
		script := guestInstall(t, typ, "libjemalloc.so.2")
		for _, w := range append(want, "command -v wget", "/run/m.rc", "\nafter_install\n") {
			if !strings.Contains(script, w) {
				t.Errorf("%q lacks %s: %s", typ, w, script)
			}
		}
		inner := script[strings.Index(script, "sh -c '")+len("sh -c '") : strings.LastIndex(script, "' >")]
		if out, err := exec.Command("sh", "-n", "-c", inner).CombinedOutput(); err != nil {
			t.Errorf("%q: not valid shell: %v %s", typ, err, out)
		}
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%q: the command is not valid shell: %v %s", typ, err, out)
		}
		if rpm := guestInstall(t, typ, "libjemalloc.so.2", "rpm"); rpm != script {
			t.Errorf("%q: the redhat install differs from the debian one", typ)
		}
	}
	// Percona's and MySQL's: their repository, their server, the allocator, enabled at boot
	for img, want := range map[string][]string{
		"percona/percona-server:8.4": {"percona-release setup -y ps-84-lts", `need="$need percona-server-server"`},
		"mysql:8.4":                  {"repo.mysql.com/apt/$ID $VERSION_CODENAME mysql-8.4-lts", `need="$need mysql-server"`, `need="$need mysql-community-server"`},
	} {
		cl := &Cluster{Name: "c1", Conf: &config.Config{ProvDBDockerJemallocPreload: "libjemalloc.so.2"}}
		cl.Configurator.ClusterConfig.ProvDbImg = img
		fragment, jemalloc, err := cl.guestInstallFragment(HostTarget{}, "x86_64")
		if err != nil {
			t.Fatal(err)
		}
		script := guestPackagesScript(fragment, jemalloc, "/run/m.rc")
		for _, w := range append(want, "libjemalloc2", "systemctl enable mysql", "\nafter_install\n") {
			if !strings.Contains(script, w) {
				t.Errorf("%s lacks %s: %s", img, w, script)
			}
		}
		inner := script[strings.Index(script, "sh -c '")+len("sh -c '") : strings.LastIndex(script, "' >")]
		if out, err := exec.Command("sh", "-n", "-c", inner).CombinedOutput(); err != nil {
			t.Errorf("%s: not valid shell: %v %s", img, err, out)
		}
		if _, _, err := cl.guestInstallFragment(HostTarget{}, "riscv64"); err == nil {
			t.Errorf("%s: an architecture the overlay has no install script for got one", img)
		}
	}
	if script := guestInstall(t, "", ""); !strings.Contains(script, `jemalloc=""`) {
		t.Errorf("an empty preload still installs the allocator: %s", script)
	}
	if script := guestInstall(t, "", "lib$(reboot).so"); !strings.Contains(script, `jemalloc=""`) {
		t.Errorf("a preload that is no plain library name reaches the script: %s", script)
	}
}

// Run against stub commands, the database server's installation installs mariadb-server and the
// allocator library on a fresh guest, then disables the unit the package started and enables it
// at boot, in that order (a guest replication-manager created comes back after a reboot).
func TestGuestInstallEnablesTheUnit(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	for _, cmd := range []string{"apt-get", "systemctl", "wget", "rm", "ldconfig"} {
		stub := "#!/bin/sh\necho \"" + cmd + " $*\" >> " + calls + "\n"
		if err := os.WriteFile(filepath.Join(bin, cmd), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"grep", "cat", "sh"} {
		if p, err := exec.LookPath(tool); err == nil {
			os.Symlink(p, filepath.Join(bin, tool))
		}
	}
	marker := filepath.Join(t.TempDir(), "rc")
	script := strings.ReplaceAll(guestInstall(t, "", "libjemalloc.so.2"), "/run/m.rc", marker)
	inner := script[strings.Index(script, "sh -c '")+len("sh -c '") : strings.LastIndex(script, "' >")]
	cmd := exec.Command("/bin/sh", "-c", inner)
	cmd.Env = []string{"PATH=" + bin}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if rc, _ := os.ReadFile(marker); strings.TrimSpace(string(rc)) != "0" {
		t.Fatalf("exit code %q in the marker", rc)
	}
	got, _ := os.ReadFile(calls)
	log := string(got)
	install := strings.Index(log, "apt-get install -y -q mariadb-server libjemalloc2")
	disable := strings.Index(log, "systemctl disable --now mariadb")
	enable := strings.Index(log, "systemctl enable mariadb")
	if install < 0 || disable < install || enable < disable || !strings.Contains(log, "rm -f /etc/mysql/my.cnf") {
		t.Errorf("calls:\n%s", log)
	}
}

// The settings of the template build are checked when set: the image an http(s) URL, the
// checksum a SHA-512; a template is what the executable reads (node/vmid for
// orchestrator-proxmox), checked by it at each creation.
func TestProxmoxImageSettings(t *testing.T) {
	cl, _ := hostContractCluster(t, config.ConstOrchestratorProxmox)
	if err := cl.SetProxmoxSetting("prov-proxy-host-template", "pve1/9100"); err != nil || cl.Conf.ProvProxyHostTemplate != "pve1/9100" {
		t.Fatalf("proxy template: %v", err)
	}
	if err := cl.SetProxmoxSetting("prov-db-host-image-url", "ftp://x/img.qcow2"); err == nil {
		t.Fatal("an ftp image URL")
	}
	if err := cl.SetProxmoxSetting("prov-db-host-image-checksum", "abcd"); err == nil {
		t.Fatal("a short checksum")
	}
	if err := cl.SetProxmoxSetting("prov-db-host-image-checksum", strings.Repeat("AB", 64)); err != nil || cl.Conf.ProvDbHostImageChecksum != strings.Repeat("ab", 64) {
		t.Fatalf("checksum: %v %q", err, cl.Conf.ProvDbHostImageChecksum)
	}
	if !isSHA512Hex(config.DefaultProvDbHostImageChecksum) || !strings.HasPrefix(config.DefaultProvDbHostImageURL, "https://") {
		t.Fatal("the defaults")
	}
}

// Only the proxies the on-premise path installs get a VM (TestProxyGetsHost has the table); a
// proxy's VM is looked up by its host:port only, never by a bare host a database server's entry
// may use; an empty target is refused.
func TestProxyHostScope(t *testing.T) {
	cl, _ := hostContractCluster(t, config.ConstOrchestratorScript)
	if !proxyGetsHost(testHostProxy(cl)) {
		t.Fatal("proxyGetsHost")
	}
	cl.Conf.ProvDbHostVmids = "10.0.0.8=pve1/101"
	if _, ok, err := cl.hostVMOf(ProxyHost(testHostProxy(cl))); err != nil || ok {
		t.Fatalf("a proxy took the bare host's entry: %v %v", ok, err)
	}
	cl.Conf.ProvDbHostVmids = "10.0.0.8:6032=pve1/102"
	if vm, ok, _ := cl.hostVMOf(ProxyHost(testHostProxy(cl))); !ok || vm.VMID != "102" {
		t.Fatalf("the proxy's own entry: %+v %v", vm, ok)
	}
	if err := cl.provisionHostFirst(HostTarget{}); err == nil {
		t.Fatal("an empty target is accepted")
	}
	if err := cl.unprovisionHostAfter(HostTarget{}); err == nil {
		t.Fatal("an empty target is accepted")
	}
}
