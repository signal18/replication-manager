package cluster

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/manager"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"golang.org/x/crypto/ssh"
)

// The tag carries the cluster's name as is when it can; otherwise a hash of the real name keeps
// two clusters apart (the unprovisioning destroys only a VM with its own cluster's tag).
func TestHostVMTagDistinct(t *testing.T) {
	tag := func(name string) string { return (&Cluster{Name: name}).hostVMTag() }
	if got := tag("rmc1"); got != "repman-rmc1" {
		t.Fatalf("%q", got)
	}
	if tag("a_b") == tag("a.b") {
		t.Fatal("a_b and a.b share a tag")
	}
	long := strings.Repeat("x", 60)
	if tag(long+"1") == tag(long+"2") {
		t.Fatal("two long names share a tag")
	}
	if !hasTag("repman;repman-c1", "repman-c1") || hasTag("repman;repman-c10", "repman-c1") {
		t.Error("hasTag")
	}
}

func hostContractCluster(t *testing.T, typ string) (*Cluster, *ServerMonitor) {
	t.Helper()
	cl, server := newTestClusterServer(t)
	cl.ConfigManager = &manager.ConfigManager{}
	cl.Conf.ProvOrchestrator = typ
	cl.Conf.ProvDbHostTemplate = "pve1/9000"
	cl.Conf.ProvCores, cl.Conf.ProvMem, cl.Conf.ProvDisk = "2", "1024", "10G"
	cl.Conf.ImmuableFlagMap = map[string]interface{}{}
	cl.Conf.DynamicFlagMap = map[string]interface{}{}
	server.Name, server.Host, server.URL = "db1", "10.0.0.9", "10.0.0.9:3306"
	server.SensitiveVariables = config.NewStringsMap() // as NewServerMonitor: the layout reads it
	return cl, server
}

// Proxmox VM creation is the delivered orchestrator-proxmox's: without it, a cluster that asks
// for a VM (a template set) stops its provisioning and says why; without a template nothing is
// asked; a recorded VM is kept at the unprovisioning.
func TestProxmoxVMCreationNeedsDeliveredExecutable(t *testing.T) {
	cl, server := hostContractCluster(t, config.ConstOrchestratorProxmox)
	o := cl.rawOrchestrator().(*scriptOrchestrator)
	err := o.Provision(o.cluster.describeHostIdentity(DatabaseHost(server)))
	if err == nil || !strings.Contains(err.Error(), "orchestrator-proxmox") {
		t.Fatalf("no executable: %v", err)
	}
	cl.Conf.ProvDbHostTemplate = ""
	// no template: the delivered executable is not asked (an installed one would answer 3),
	// nothing to create, whatever the host's name resolves to
	asked := false
	deliveredOrchestratorExecutableHook = func(*Cluster, string) (string, error) { asked = true; return "", errors.New("asked") }
	err = o.Provision(o.cluster.describeHostIdentity(DatabaseHost(server)))
	deliveredOrchestratorExecutableHook = nil
	if err != nil || asked {
		t.Fatalf("no template, nothing to create: %v (executable asked: %v)", err, asked)
	}
	cl.Conf.ProvDbHostVmids = server.URL + "=pve1/101"
	if err := o.Unprovision(o.cluster.describeHostIdentity(DatabaseHost(server))); err != nil || cl.Conf.ProvDbHostVmids == "" {
		t.Fatalf("kept without its executable: %v %q", err, cl.Conf.ProvDbHostVmids)
	}
}

// provision-host through the contract: a VM created then failed stays recorded for the
// unprovisioning; unprovision-host removes the entry only for a VM destroyed or absent.
func TestHostContractRecordAndUnprovision(t *testing.T) {
	cl, server := hostContractCluster(t, config.ConstOrchestratorScript)
	dir := t.TempDir()
	cl.Conf.ProvOrchestratorScript = fakeOrchestratorScript(t, dir, `case "$1" in
provision-host) echo '{"vmid":"205","node":"region1"}'; echo "quota exceeded" >&2; exit 1 ;;
unprovision-host) echo '{"state":"kept"}' ;;
esac
exit 0`)
	o := cl.rawOrchestrator().(*scriptOrchestrator)
	// the spec needs the on-premise SSH key: give the guest spec a key file
	cl.Conf.OnPremiseSSHPrivateKey = writeTestSSHKey(t)
	err := cl.provisionHostThroughContract(o, DatabaseHost(server))
	if err == nil || !strings.Contains(err.Error(), "quota exceeded") || !strings.Contains(err.Error(), "left for the unprovisioning") {
		t.Fatalf("failed creation: %v", err)
	}
	if cl.Conf.ProvDbHostVmids != server.URL+"=region1/205" {
		t.Fatalf("not recorded: %q", cl.Conf.ProvDbHostVmids)
	}
	if err := cl.unprovisionHostThroughContract(o, DatabaseHost(server)); err != nil || cl.Conf.ProvDbHostVmids == "" {
		t.Fatalf("a kept VM keeps its entry: %v %q", err, cl.Conf.ProvDbHostVmids)
	}
	cl.Conf.ProvOrchestratorScript = fakeOrchestratorScript(t, dir, `[ "$1" = unprovision-host ] && echo '{"state":"destroyed"}'; exit 0`)
	if err := cl.unprovisionHostThroughContract(o, DatabaseHost(server)); err != nil || cl.Conf.ProvDbHostVmids != "" {
		t.Fatalf("a destroyed VM loses its entry: %v %q", err, cl.Conf.ProvDbHostVmids)
	}
	// /etc pins prov-db-host-vmids: no VM created
	cl.Conf.ImmuableFlagMap = map[string]interface{}{"prov-db-host-vmids": ""}
	if err := cl.provisionHostThroughContract(o, DatabaseHost(server)); err == nil || errors.Is(err, ErrOrchestratorNotSupported) {
		t.Fatalf("immutable entry: %v", err)
	}
}

// writeTestSSHKey writes an ed25519 private key in OpenSSH form and answers its path.
func writeTestSSHKey(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The guest of provision-host carries its data volume's filesystem and mount point and the SSH
// port (a cloud whose guest formats the volume at its first boot and whose security group opens
// the ports: section 14.3).
func TestScriptHostEnvDataVolume(t *testing.T) {
	cl, server := hostContractCluster(t, config.ConstOrchestratorScript)
	cl.Conf.ProvDiskFS, cl.Conf.OnPremiseSSHPort = "xfs", 2222
	env := strings.Join(cl.scriptHostEnv(DatabaseHost(server), hostGuestSpec{Name: "db1.c1"}), "\n")
	for _, want := range []string{"REPLICATION_MANAGER_HOST_DATA_FS=xfs", "REPLICATION_MANAGER_HOST_DATA_DIR=/", "REPLICATION_MANAGER_HOST_SSH_PORT=2222", "REPLICATION_MANAGER_HOST_ADDRESS=10.0.0.9"} {
		if !strings.Contains(env, want) {
			t.Errorf("no %s in\n%s", want, env)
		}
	}
}

// prov-db-host-template is what the executable reads (node/vmid for orchestrator-proxmox, the
// OpenStack image): stored as given, checked by the executable.
func TestHostTemplateSetterByBackend(t *testing.T) {
	// the template is what the executable reads, checked by it at each creation (node/vmid for
	// orchestrator-proxmox): every backend stores it as given
	for _, typ := range []string{config.ConstOrchestratorProxmox, config.ConstOrchestratorScript} {
		cl, _ := hostContractCluster(t, typ)
		if err := cl.SetProxmoxSetting("prov-db-host-template", "debian-12-generic"); err != nil || cl.Conf.ProvDbHostTemplate != "debian-12-generic" {
			t.Fatalf("%s: %v %q", typ, err, cl.Conf.ProvDbHostTemplate)
		}
	}
}

// A delivered type (openstack) whose executable is not installed: with a template set the
// provisioning stops and says why (no SSH bootstrap against a host never created); without a
// template nothing is asked.
func TestDeliveredVMCreationNeedsExecutable(t *testing.T) {
	cl, server := hostContractCluster(t, config.ConstOrchestratorOpenStack)
	cl.Conf.WorkingDir = t.TempDir() // no plugins there
	cl.Conf.OnPremiseSSHPrivateKey = writeTestSSHKey(t)
	o, ok := cl.rawOrchestrator().(*scriptOrchestrator)
	if !ok {
		t.Fatalf("openstack built %T", cl.Orchestrator())
	}
	cl.Conf.ProvDbHostTemplate = "debian-12-generic"
	if err := o.Provision(o.cluster.describeHostIdentity(DatabaseHost(server))); err == nil || !strings.Contains(err.Error(), "orchestrator-openstack") {
		t.Fatalf("no executable: %v", err)
	}
	cl.Conf.ProvDbHostTemplate = ""
	if err := o.Provision(o.cluster.describeHostIdentity(DatabaseHost(server))); err != nil {
		t.Fatalf("no template: %v", err)
	}
}

// A server named by its address (mode B, no DNS zone) gets a VM named after the address as a
// label; a name that is no label and no address is refused.
func TestHostGuestSpecAddressNamedServer(t *testing.T) {
	cl, server := hostContractCluster(t, config.ConstOrchestratorScript)
	cl.Name = "c1"
	cl.Conf.OnPremiseSSHPrivateKey = writeTestSSHKey(t)
	cl.Conf.Secrets.Set("onpremise-ssh-credential", config.Secret{Value: "root:"})
	server.Name, server.Host = "10.0.1.21", "10.0.1.21"
	spec, err := cl.hostGuestSpecFor(DatabaseHost(server))
	if err != nil || spec.Name != "10-0-1-21.c1" {
		t.Fatalf("address-named server: %q %v", spec.Name, err)
	}
	server.Name, server.Host = "db_1", "db_1"
	if _, err := cl.hostGuestSpecFor(DatabaseHost(server)); err == nil {
		t.Fatal("a name that is no DNS label is accepted")
	}
}

// The executable's output is masked for every secret of its environment, by the block's
// secret tags as much as by the name's suffix; the other values are left as they are.
func TestScriptRedactorSecrets(t *testing.T) {
	redact := orchestrators.ScriptRedactor([]string{
		"REPLICATION_MANAGER_DB_PASSWORD=dbpass-1",
		"REPLICATION_MANAGER_PROXMOX_API_TOKEN=root@pam!x=tok-2",
		"REPLICATION_MANAGER_OPENSTACK_APPLICATION_CREDENTIAL=id:appsecret-3",
		"REPLICATION_MANAGER_OPENSVC_P12_SECRET=p12secret-4",
		"REPLICATION_MANAGER_HOST_NAME=db1.c1",
		"OTHER_PASSWORD=not-ours-5",
	})
	line := redact("dbpass-1 root@pam!x=tok-2 id:appsecret-3 p12secret-4 db1.c1 not-ours-5")
	for _, s := range []string{"dbpass-1", "tok-2", "appsecret-3", "p12secret-4"} {
		if strings.Contains(line, s) {
			t.Errorf("%s not masked: %q", s, line)
		}
	}
	if !strings.Contains(line, "db1.c1") || !strings.Contains(line, "not-ours-5") {
		t.Errorf("a value that is no secret masked: %q", line)
	}
}

// Every secret setting of every block type is masked under its environment name.
func TestScriptRedactorEveryBlockSecret(t *testing.T) {
	seen := map[string]bool{}
	for _, typ := range config.OrchestratorTypes() {
		for _, k := range config.OrchestratorBlockKeys(typ) {
			if !config.IsOrchestratorBlockSecret(k) || seen[k] {
				continue
			}
			seen[k] = true
			env := "REPLICATION_MANAGER_" + strings.ToUpper(strings.ReplaceAll(k, "-", "_")) + "=value-of-" + k
			if line := orchestrators.ScriptRedactor([]string{env})("value-of-" + k); line != "*****" {
				t.Errorf("%s not masked: %q", k, line)
			}
		}
	}
	if len(seen) == 0 {
		t.Fatal("no secret setting found")
	}
}
