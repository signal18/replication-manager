package cluster

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
// the script backend and on Proxmox.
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

// The packages script installs only what is missing, per kind, and is valid shell.
func TestGuestPackagesScript(t *testing.T) {
	for kind, want := range map[string]string{
		hostKindDatabase:          "mariadb-server",
		config.ConstProxySqlproxy: proxysqlAptRepository,
		config.ConstProxyHaproxy:  "haproxy",
	} {
		k, typ := kind, ""
		if kind != hostKindDatabase {
			k, typ = hostKindProxy, kind
		}
		script := guestPackagesScript(k, typ, "/run/m.rc")
		if !strings.Contains(script, want) || !strings.Contains(script, "command -v wget") || !strings.Contains(script, "/run/m.rc") {
			t.Errorf("%s: %s", kind, script)
		}
		inner := script[strings.Index(script, "sh -c '")+len("sh -c '") : strings.LastIndex(script, "' >")]
		if out, err := exec.Command("sh", "-n", "-c", inner).CombinedOutput(); err != nil {
			t.Errorf("%s: not valid shell: %v %s", kind, err, out)
		}
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s: the command is not valid shell: %v %s", kind, err, out)
		}
	}
}

// The settings of the template build are checked when set: a template is node/vmid on Proxmox,
// the image an http(s) URL, the checksum a SHA-512.
func TestProxmoxImageSettings(t *testing.T) {
	cl, _ := hostContractCluster(t, config.ConstOrchestratorProxmox)
	if err := cl.SetProxmoxSetting("prov-proxy-host-template", "debian"); err == nil {
		t.Fatal("a proxy template that is not node/vmid")
	}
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
