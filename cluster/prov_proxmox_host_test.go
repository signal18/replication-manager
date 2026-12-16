// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"golang.org/x/crypto/ssh"
)

// fakePVECreate is a Proxmox API with one template (pve1/9000), an SDN VNet rmnet in the zone
// rmzone (IPAM pve, DHCP, DNS, dnszone lab.test, subnet prefix svc), and the VMs it clones;
// the IPAM gives each started VM an address.
type fakePVECreate struct {
	mu       sync.Mutex
	calls    []string
	forms    map[string]url.Values
	vms      map[string]map[string]interface{} // vmid -> config
	status   map[string]string
	ipam     map[string]string // vmid -> address
	nextID   int
	zone     map[string]interface{}
	startErr bool
	tagErr   bool            // the first configuration change of a clone (its tag) fails
	denied   map[string]bool // vmids whose configuration the token may not read (403)
}

func newFakePVECreate() *fakePVECreate {
	return &fakePVECreate{
		forms: map[string]url.Values{},
		vms: map[string]map[string]interface{}{
			"9000": {"template": 1, "name": "debian12", "scsi0": "local:9000/base-9000-disk-0.qcow2,size=3G",
				"scsi1": "local:9000/vm-9000-cloudinit.qcow2,media=cdrom", "boot": "order=scsi0",
				"net0": "virtio=BC:24:11:00:00:00,bridge=vmbr0,firewall=1", "ciupgrade": 0},
		},
		status: map[string]string{},
		ipam:   map[string]string{},
		nextID: 105,
		zone:   map[string]interface{}{"zone": "rmzone", "type": "simple", "ipam": "pve", "dhcp": "dnsmasq", "dns": "pdns", "dnszone": "lab.test"},
	}
}

func (f *fakePVECreate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "PVEAPIToken="+fakeProxmoxToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_ = r.ParseForm()
	p := strings.TrimPrefix(r.URL.Path, "/api2/json")
	key := r.Method + " " + p
	f.calls = append(f.calls, key)
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		f.forms[key] = r.PostForm
	}
	write := func(v interface{}) { json.NewEncoder(w).Encode(map[string]interface{}{"data": v}) }
	parts := strings.Split(p, "/") // "", nodes, pve1, qemu, vmid, ...
	switch {
	case key == "GET /cluster/nextid":
		write(f.nextID)
	case key == "GET /cluster/sdn/vnets":
		write([]map[string]string{{"vnet": "rmnet", "zone": "rmzone"}})
	case key == "GET /cluster/sdn/zones":
		write([]map[string]interface{}{f.zone})
	case key == "GET /cluster/sdn/vnets/rmnet/subnets":
		write([]map[string]string{{"subnet": "rmzone-10.70.0.0-24", "cidr": "10.70.0.0/24", "dnszoneprefix": "svc"}})
	case key == "GET /cluster/sdn/ipams/pve/status":
		var out []map[string]interface{}
		for vmid, ip := range f.ipam {
			out = append(out, map[string]interface{}{"vnet": "rmnet", "zone": "rmzone", "ip": ip, "vmid": vmid})
		}
		write(out)
	case strings.Contains(p, "/tasks/"):
		write(map[string]string{"status": "stopped", "exitstatus": "OK"})
	case len(parts) == 6 && parts[5] == "clone" && r.Method == http.MethodPost:
		newid := r.PostForm.Get("newid")
		cfg := map[string]interface{}{}
		for k, v := range f.vms[parts[4]] {
			cfg[k] = v
		}
		delete(cfg, "template")
		cfg["name"] = r.PostForm.Get("name")
		cfg["net0"] = "virtio=BC:24:11:00:01:05,bridge=vmbr0,firewall=1"
		f.vms[newid] = cfg
		f.status[newid] = "stopped"
		f.nextID++
		write("UPID:pve1:clone:" + newid)
	case len(parts) == 6 && parts[5] == "config" && r.Method == http.MethodGet && f.denied[parts[4]]:
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"message": "Permission check failed (/vms/" + parts[4] + ", VM.Audit)"})
	case len(parts) == 6 && parts[5] == "config" && r.Method == http.MethodGet:
		cfg, ok := f.vms[parts[4]]
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"message": "Configuration file 'nodes/pve1/qemu-server/" + parts[4] + ".conf' does not exist"})
			return
		}
		write(cfg)
	case len(parts) == 6 && parts[5] == "config" && r.Method == http.MethodPut:
		if f.tagErr && r.PostForm.Get("tags") != "" {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"message": "can't lock file '/var/lock/qemu-server/lock-" + parts[4] + ".conf' - got timeout"})
			return
		}
		for k := range r.PostForm {
			f.vms[parts[4]][k] = r.PostForm.Get(k)
		}
		write(nil)
	case len(parts) == 6 && parts[5] == "resize":
		write("UPID:pve1:resize:" + parts[4])
	case len(parts) == 7 && parts[5] == "status" && parts[6] == "current":
		write(map[string]interface{}{"status": f.status[parts[4]], "qmpstatus": f.status[parts[4]], "uptime": 3})
	case len(parts) == 7 && parts[5] == "status" && r.Method == http.MethodPost:
		switch parts[6] {
		case "start":
			if f.startErr {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]string{"message": "can't find free ip in vnet rmnet"})
				return
			}
			f.status[parts[4]] = "running"
			f.ipam[parts[4]] = "10.70.0.1" + parts[4][len(parts[4])-1:]
		case "shutdown", "stop":
			f.status[parts[4]] = "stopped"
		}
		write("UPID:pve1:" + parts[6] + ":" + parts[4])
	case len(parts) == 5 && r.Method == http.MethodDelete:
		delete(f.vms, parts[4])
		delete(f.ipam, parts[4])
		write("UPID:pve1:delete:" + parts[4])
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (f *fakePVECreate) called(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// createTestCluster is a proxmox cluster c1 that creates its VMs from pve1/9000 on the VNet
// rmnet, published under svc.lab.test, with an on-premise SSH key of its own.
func createTestCluster(t *testing.T, apiURL string) *Cluster {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
	cl := proxmoxTestCluster(t, apiURL)
	cl.Name = "c1"
	cl.Conf.ProvDbHostVmids = ""
	cl.Conf.ProvDbHostTemplate = "pve1/9000"
	cl.Conf.ProvNetCNI = true
	cl.Conf.ProvNetCNICluster = "rmnet"
	cl.Conf.ProvOrchestratorCluster = "svc.lab.test"
	cl.Conf.ProvCores = "1"
	cl.Conf.ProvMem = "512M"
	cl.Conf.ProvDisk = "8G"
	cl.Conf.OnPremiseSSH = true
	cl.Conf.OnPremiseSSHPort = 22
	cl.Conf.OnPremiseSSHPrivateKey = keyPath
	cl.Conf.Secrets.Set("onpremise-ssh-credential", config.Secret{Value: "root:"})
	cl.Conf.ProvDbHostRebootTimeout = 5
	return cl
}

func createTestServer(cl *Cluster, name string) *ServerMonitor {
	host := name + cl.GetDomain()
	return &ServerMonitor{Name: name, Host: host, Port: "3306", URL: host + ":3306", ClusterGroup: cl}
}

// stubGuest makes the guest answer: SSH open, cloud-init done, the name resolving to the
// address the IPAM gave once the VM exists (NXDOMAIN before, as a fresh name).
func stubGuest(t *testing.T, f *fakePVECreate) {
	t.Helper()
	oldReach, oldCI, oldResolve, oldPoll := hostGuestReachable, guestCloudInitStatus, hostResolve, hostVMPollInterval
	t.Cleanup(func() {
		hostGuestReachable, guestCloudInitStatus, hostResolve, hostVMPollInterval = oldReach, oldCI, oldResolve, oldPoll
	})
	hostVMPollInterval = 10 * time.Millisecond
	hostGuestReachable = func(string, time.Duration) error { return nil }
	guestCloudInitStatus = func(*Cluster, string) (string, error) { return "status: done\n", nil }
	hostResolve = func(_ context.Context, host string) ([]string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for vmid, cfg := range f.vms {
			if name, _ := cfg["name"].(string); name != "" && strings.HasPrefix(host, name+".") {
				if ip := f.ipam[vmid]; ip != "" {
					return []string{ip}, nil
				}
			}
		}
		return nil, errors.New("no such host")
	}
}

// A server without a VM gets one: cloned from the template, on the VNet with its MAC kept, DHCP,
// repman's key, the cluster's tag, the size of the settings, started, its address read from the
// IPAM, the name resolving to it; the VM is recorded in prov-db-host-vmids. A second
// provisioning creates nothing. The unprovisioning destroys it and removes its entry.
func TestProvisionHostVMOnSDN(t *testing.T) {
	f := newFakePVECreate()
	srv := httptest.NewServer(f)
	defer srv.Close()
	cl := createTestCluster(t, srv.URL)
	stubGuest(t, f)
	if d := cl.GetDomain(); d != ".c1.svc.lab.test" {
		t.Fatalf("GetDomain() = %q", d)
	}
	db1 := createTestServer(cl, "db1")
	orch := cl.Orchestrator()
	if err := orch.ProvisionHost(db1); err != nil {
		t.Fatalf("ProvisionHost: %v", err)
	}
	if cl.Conf.ProvDbHostVmids != "db1.c1.svc.lab.test:3306=pve1/105" {
		t.Fatalf("prov-db-host-vmids = %q", cl.Conf.ProvDbHostVmids)
	}
	form := f.forms["PUT /nodes/pve1/qemu/105/config"]
	for k, want := range map[string]string{
		"net0":      "virtio=BC:24:11:00:01:05,bridge=rmnet,firewall=1",
		"ipconfig0": "ip=dhcp",
		"ciuser":    "root",
		"memory":    "512",
		"cores":     "1",
		"ciupgrade": "1",
	} {
		if form.Get(k) != want {
			t.Errorf("config %s = %q, want %q", k, form.Get(k), want)
		}
	}
	if tags, _ := f.vms["105"]["tags"].(string); tags != "repman;repman-c1" {
		t.Errorf("tags %q", tags)
	}
	if keys, err := url.QueryUnescape(form.Get("sshkeys")); err != nil || !strings.HasPrefix(keys, "ssh-ed25519 ") {
		t.Errorf("sshkeys %q %v", form.Get("sshkeys"), err)
	}
	if got := f.forms["POST /nodes/pve1/qemu/9000/clone"]; got.Get("name") != "db1.c1" || got.Get("full") != "1" {
		t.Errorf("clone form %v", got)
	}
	if got := f.forms["PUT /nodes/pve1/qemu/105/resize"]; got.Get("size") != "8G" || got.Get("disk") != "scsi0" {
		t.Errorf("resize form %v", got)
	}
	// the VM exists: no second one
	if err := orch.ProvisionHost(db1); err != nil {
		t.Fatalf("second ProvisionHost: %v", err)
	}
	if f.nextID != 106 {
		t.Fatalf("a second VM was cloned")
	}
	if err := orch.UnprovisionHost(db1); err != nil {
		t.Fatalf("UnprovisionHost: %v", err)
	}
	if _, ok := f.vms["105"]; ok || cl.Conf.ProvDbHostVmids != "" || !f.called("POST /nodes/pve1/qemu/105/status/shutdown") {
		t.Fatalf("the VM must be shut down and destroyed and its entry removed: vms %v, entry %q", f.vms, cl.Conf.ProvDbHostVmids)
	}
}

// The creation is off without a template, and refused, before any clone, when what it relies
// on is missing.
func TestProvisionHostVMRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*Cluster, *fakePVECreate)
		want  string // "" = nothing created and no error
	}{
		{"no template", func(cl *Cluster, _ *fakePVECreate) { cl.Conf.ProvDbHostTemplate = "" }, ""},
		{"VM already named", func(cl *Cluster, f *fakePVECreate) {
			cl.Conf.ProvDbHostVmids = "db1=pve1/101"
			f.vms["101"] = map[string]interface{}{"name": "db1"}
		}, ""},
		{"no SDN", func(cl *Cluster, _ *fakePVECreate) { cl.Conf.ProvNetCNI = false }, "prov-net-cni"},
		{"no DHCP", func(_ *Cluster, f *fakePVECreate) { f.zone["dhcp"] = "" }, "DHCP"},
		{"no DNS", func(_ *Cluster, f *fakePVECreate) { f.zone["dns"] = "" }, "publishes no name"},
		{"other VNet", func(cl *Cluster, _ *fakePVECreate) { cl.Conf.ProvNetCNICluster = "other" }, "no SDN VNet"},
		{"domain mismatch", func(_ *Cluster, f *fakePVECreate) { f.zone["dnszone"] = "other.test" }, "not under prov-orchestrator-cluster"},
		{"not a template", func(_ *Cluster, f *fakePVECreate) { delete(f.vms["9000"], "template") }, "not a template"},
		{"no cloud-init drive", func(_ *Cluster, f *fakePVECreate) { delete(f.vms["9000"], "scsi1") }, "no cloud-init drive"},
		{"name published", func(_ *Cluster, f *fakePVECreate) {
			hostResolve = func(context.Context, string) ([]string, error) { return []string{"10.70.0.50"}, nil }
		}, "already resolves"},
		{"password credential", func(cl *Cluster, _ *fakePVECreate) {
			cl.Conf.Secrets.Set("onpremise-ssh-credential", config.Secret{Value: "root:secret"})
		}, "no password"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakePVECreate()
			srv := httptest.NewServer(f)
			defer srv.Close()
			cl := createTestCluster(t, srv.URL)
			stubGuest(t, f)
			db1 := createTestServer(cl, "db1")
			tc.setup(cl, f)
			err := cl.Orchestrator().ProvisionHost(db1)
			if tc.want == "" && err != nil {
				t.Fatalf("want no error, got %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("want an error with %q, got %v", tc.want, err)
			}
			if f.called("POST /nodes/pve1/qemu/9000/clone") {
				t.Fatal("no clone may be asked")
			}
		})
	}
}

// A start the IPAM refuses (no free address) leaves the VM recorded for the unprovisioning.
func TestProvisionHostVMStartFailureKeepsRecord(t *testing.T) {
	f := newFakePVECreate()
	f.startErr = true
	srv := httptest.NewServer(f)
	defer srv.Close()
	cl := createTestCluster(t, srv.URL)
	stubGuest(t, f)
	db1 := createTestServer(cl, "db1")
	err := cl.Orchestrator().ProvisionHost(db1)
	if err == nil || !strings.Contains(err.Error(), "free address") || !strings.Contains(err.Error(), "left for the unprovisioning") {
		t.Fatalf("got %v", err)
	}
	if cl.Conf.ProvDbHostVmids != "db1.c1.svc.lab.test:3306=pve1/105" {
		t.Fatalf("the VM must stay recorded: %q", cl.Conf.ProvDbHostVmids)
	}
}

// The unprovisioning never destroys a VM without the cluster's tag (the operator's) and only
// forgets a VM that no longer exists.
func TestUnprovisionHostVMOnlyOwn(t *testing.T) {
	f := newFakePVECreate()
	f.vms["101"] = map[string]interface{}{"name": "db1", "tags": "prod"}
	f.status["101"] = "running"
	srv := httptest.NewServer(f)
	defer srv.Close()
	cl := createTestCluster(t, srv.URL)
	db1 := createTestServer(cl, "db1")
	db2 := createTestServer(cl, "db2")
	cl.Conf.ProvDbHostVmids = db1.URL + "=pve1/101," + db2.URL + "=pve1/150"
	if err := cl.Orchestrator().UnprovisionHost(db1); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.vms["101"]; !ok || f.called("POST /nodes/pve1/qemu/101/status") || f.called("DELETE") {
		t.Fatal("a VM without the cluster's tag must be kept untouched")
	}
	if err := cl.Orchestrator().UnprovisionHost(db2); err != nil {
		t.Fatal(err)
	}
	if cl.Conf.ProvDbHostVmids != db1.URL+"=pve1/101" {
		t.Fatalf("the entry of the VM gone must be removed, the other kept: %q", cl.Conf.ProvDbHostVmids)
	}
}

// The domain applies only to a cluster that creates its VMs on the SDN: an existing proxmox
// cluster, or prov-net-cni inherited without a template, keeps its servers' names.
func TestProxmoxNetworkDomainGate(t *testing.T) {
	cl := createTestCluster(t, "https://pve.invalid:8006")
	if d := cl.GetDomain(); d != ".c1.svc.lab.test" {
		t.Fatalf("%q", d)
	}
	cl.Conf.ProvDbHostTemplate = ""
	if d := cl.GetDomain(); d != "" {
		t.Fatalf("without a template: %q", d)
	}
	cl.Conf.ProvDbHostTemplate = "pve1/9000"
	cl.Conf.ProvNetCNI = false
	if d := cl.GetDomain(); d != "" {
		t.Fatalf("without prov-net-cni: %q", d)
	}
	onprem := &Cluster{Name: "c1", Conf: &config.Config{ProvOrchestrator: config.ConstOrchestratorOnPremise, ProvNetCNI: true,
		ProvDbHostTemplate: "pve1/9000", ProvOrchestratorCluster: "svc.lab.test"}}
	if d := onprem.GetDomain(); d != "" {
		t.Fatalf("an on-premise cluster: %q", d)
	}
}

func TestHostVMHelpers(t *testing.T) {
	if got := withBridge("virtio=BC:24:11:00:00:01,bridge=vmbr0,tag=20,firewall=1", "rmnet"); got != "virtio=BC:24:11:00:00:01,bridge=rmnet,firewall=1" {
		t.Errorf("withBridge %q", got)
	}
	if got := withBridge("", "rmnet"); got != "virtio,bridge=rmnet" {
		t.Errorf("withBridge empty %q", got)
	}
	for v, want := range map[string]int{"local:1/a.raw,size=3G": 3, "x,size=2252M": 3, "x,size=1T": 1024, "x": 0} {
		if got := diskSizeGiB(v); got != want {
			t.Errorf("diskSizeGiB(%q) = %d, want %d", v, got, want)
		}
	}
	disk, size, err := bootDisk(map[string]interface{}{"boot": "order=ide2;virtio0", "ide2": "none,media=cdrom", "virtio0": "local:1/d.raw,size=4G"})
	if err != nil || disk != "virtio0" || size != 4 {
		t.Errorf("bootDisk %s %d %v", disk, size, err)
	}
	if !hasTag("repman;repman-c1", "repman-c1") || hasTag("repman;repman-c10", "repman-c1") {
		t.Error("hasTag")
	}
	if got := proxmoxSSHKeysParam("ssh-ed25519 AAA+/= x@y"); got != "ssh-ed25519%20AAA%2B%2F%3D%20x%40y" {
		t.Errorf("sshkeys %q", got)
	}
	for _, bad := range []string{"pve1", "pve1/", "/9000", "pve1/90a0", "pve1/9/0"} {
		if _, err := parseHostTemplate(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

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
}

// The tag is the clone's first change: when it fails, nothing else is changed or started, the
// VM stays recorded and the error says it has no tag (the unprovisioning keeps an untagged VM:
// the operator tags or removes it in Proxmox).
func TestProvisionHostVMTagFailure(t *testing.T) {
	f := newFakePVECreate()
	f.tagErr = true
	srv := httptest.NewServer(f)
	defer srv.Close()
	cl := createTestCluster(t, srv.URL)
	stubGuest(t, f)
	db1 := createTestServer(cl, "db1")
	err := cl.Orchestrator().ProvisionHost(db1)
	if err == nil || !strings.Contains(err.Error(), "without the repman-c1 tag") {
		t.Fatalf("got %v", err)
	}
	if cl.Conf.ProvDbHostVmids != "db1.c1.svc.lab.test:3306=pve1/105" {
		t.Fatalf("the clone must stay recorded: %q", cl.Conf.ProvDbHostVmids)
	}
	if f.called("PUT /nodes/pve1/qemu/105/resize") || f.called("POST /nodes/pve1/qemu/105/status/start") {
		t.Fatal("nothing may follow a failed tag")
	}
	// the unprovisioning keeps the untagged VM and its entry
	if err := cl.Orchestrator().UnprovisionHost(db1); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.vms["105"]; !ok || cl.Conf.ProvDbHostVmids == "" {
		t.Fatal("an untagged VM must be kept with its entry")
	}
}

// F5: an entry naming a VM Proxmox no longer has (an unprovisioning whose save did not land) is
// dropped and the VM created.
func TestProvisionHostVMStaleEntry(t *testing.T) {
	f := newFakePVECreate()
	srv := httptest.NewServer(f)
	defer srv.Close()
	cl := createTestCluster(t, srv.URL)
	stubGuest(t, f)
	db1 := createTestServer(cl, "db1")
	cl.Conf.ProvDbHostVmids = db1.URL + "=pve1/100"
	if err := cl.Orchestrator().ProvisionHost(db1); err != nil {
		t.Fatal(err)
	}
	if cl.Conf.ProvDbHostVmids != db1.URL+"=pve1/105" || !f.called("POST /nodes/pve1/qemu/9000/clone") {
		t.Fatalf("the stale entry must be replaced by the created VM: %q", cl.Conf.ProvDbHostVmids)
	}
}

// F5, the other side: when Proxmox cannot say whether the recorded VM exists (here a refused
// read), the entry is kept and nothing is created.
func TestProvisionHostVMEntryUnknownKept(t *testing.T) {
	f := newFakePVECreate()
	f.denied = map[string]bool{"100": true}
	srv := httptest.NewServer(f)
	defer srv.Close()
	cl := createTestCluster(t, srv.URL)
	stubGuest(t, f)
	db1 := createTestServer(cl, "db1")
	cl.Conf.ProvDbHostVmids = db1.URL + "=pve1/100"
	if err := cl.Orchestrator().ProvisionHost(db1); err != nil {
		t.Fatal(err)
	}
	if cl.Conf.ProvDbHostVmids != db1.URL+"=pve1/100" || f.called("POST /nodes/pve1/qemu/9000/clone") {
		t.Fatalf("an entry Proxmox cannot confirm gone must be kept: %q", cl.Conf.ProvDbHostVmids)
	}
}
