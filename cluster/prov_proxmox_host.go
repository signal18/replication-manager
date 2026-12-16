// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/proxmox"
	"golang.org/x/crypto/ssh"
)

// The VM of a database server, created by the proxmox orchestrator at the provisioning of the
// server and destroyed at its unprovisioning (doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md,
// section 10.6). The VM is a full clone of prov-db-host-template, a Proxmox template with a
// cloud-init drive made once by the operator from our Debian cloud image, on the SDN VNet of
// prov-net-cni-cluster: the VNet's IPAM gives its address by DHCP and its DNS publishes its
// name, as OpenSVC's CNI and cluster DNS do; cloud-init gives the guest repman's SSH public key
// and the upgrade of its packages; the existing on-premise provisioning then installs the
// database over SSH. A created VM is recorded in
// prov-db-host-vmids and tagged repman-<cluster>: the unprovisioning destroys only a VM that
// carries that tag, never one the operator named.

// hostVMTag is the Proxmox tag every VM created for the servers of a cluster carries, the
// mark the unprovisioning checks before it destroys a VM. Proxmox tags are lower case
// letters, digits, and - _ + .
func (cluster *Cluster) hostVMTag() string {
	label := proxmoxLabel(cluster.Name, 50)
	if label != cluster.Name {
		// a name the tag cannot carry as is (case, other characters, length) gets a short hash
		// of the real name, so two clusters never share a tag (a_b and a.b, long prefixes)
		sum := sha256.Sum256([]byte(cluster.Name))
		label = strings.Trim(proxmoxLabel(cluster.Name, 40), "-") + "-" + hex.EncodeToString(sum[:4])
	}
	return "repman-" + label
}

var proxmoxLabelInvalid = regexp.MustCompile(`[^a-z0-9-]+`)

// proxmoxLabel turns s into a DNS label of at most max characters (a VM name, the guest's
// hostname, a tag): lower case letters, digits and dashes, no dash at either end.
func proxmoxLabel(s string, max int) string {
	l := proxmoxLabelInvalid.ReplaceAllString(strings.ToLower(s), "-")
	if len(l) > max {
		l = l[:max]
	}
	l = strings.Trim(l, "-")
	if l == "" {
		l = "db"
	}
	return l
}

// hostVMSpec is what the clone of a server's VM gets: its name, its network, its size and its
// access.
type hostVMSpec struct {
	Name      string // <server>.<cluster>: the VM's name, the guest's hostname, its DNS record
	VNet      string // prov-net-cni-cluster: the SDN VNet of its network card
	Cores     int
	MemoryMB  int
	DiskGB    int
	User      string
	PublicKey string
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// proxmoxNetworkDomain is the DNS suffix of the database servers of a cluster whose VMs
// repman creates on the Proxmox SDN (prov-db-host-template and prov-net-cni set):
// .<cluster>.<prov-orchestrator-cluster>, where prov-orchestrator-cluster is the DNS domain
// the VNet's subnet publishes its VMs under (its dnszoneprefix and its zone's dnszone, checked
// at each creation). The formula of OpenSVC's CNI (.<cluster>.svc.<prov-orchestrator-cluster>)
// with the subnet's prefix in place of svc. "" otherwise: the servers keep their names.
func (cluster *Cluster) proxmoxNetworkDomain() string {
	conf := cluster.Conf
	if conf == nil || !conf.ProvNetCNI || strings.TrimSpace(conf.ProvDbHostTemplate) == "" {
		return ""
	}
	zone := strings.Trim(strings.TrimSpace(conf.ProvOrchestratorCluster), ".")
	if zone == "" {
		return ""
	}
	return "." + cluster.Name + "." + zone
}

// hostVMSpecFor builds the VM of server from the cluster's settings: prov-net-cni and
// prov-net-cni-cluster (the SDN VNet), prov-orchestrator-cluster (the DNS domain), the server's
// short name, prov-db-cpu-cores, prov-db-memory, prov-db-disk-size, the user of
// onpremise-ssh-credential and the public half of the on-premise SSH key.
func (cluster *Cluster) hostVMSpecFor(server *ServerMonitor) (hostVMSpec, error) {
	conf := cluster.Conf
	var spec hostVMSpec
	if !conf.ProvNetCNI {
		return spec, errors.New("a created VM is on the Proxmox SDN: prov-net-cni must be on, prov-net-cni-cluster naming the VNet")
	}
	spec.VNet = strings.TrimSpace(conf.ProvNetCNICluster)
	if spec.VNet == "" {
		return spec, errors.New("prov-net-cni-cluster must name the SDN VNet of the VMs")
	}
	if cluster.proxmoxNetworkDomain() == "" {
		return spec, errors.New("prov-orchestrator-cluster must be the DNS domain the VNet publishes its VMs under (<dnszoneprefix>.<dnszone>)")
	}
	if want := server.Name + cluster.proxmoxNetworkDomain(); misc.Unbracket(server.Host) != want {
		return spec, fmt.Errorf("the server %s is not named %s: prov-net-cni, prov-net-cni-cluster, prov-orchestrator-cluster and prov-db-host-template are set before the servers are added (or the cluster is reloaded)", server.URL, want)
	}
	if !dnsLabel.MatchString(server.Name) || !dnsLabel.MatchString(cluster.Name) {
		return spec, fmt.Errorf("a created VM is named <server>.<cluster> in DNS: %q and %q must be DNS labels (db-servers-hosts holds short names such as db1)", server.Name, cluster.Name)
	}
	spec.Name = server.Name + "." + cluster.Name
	var err error
	spec.Cores, err = strconv.Atoi(strings.TrimSpace(conf.ProvCores))
	if err != nil || spec.Cores < 1 {
		return spec, fmt.Errorf("prov-db-cpu-cores %q is not a number of cores", conf.ProvCores)
	}
	spec.MemoryMB, err = config.ParseUnitMeasurementToInt("M,bytes,required", conf.ProvMem, true)
	if err != nil || spec.MemoryMB < 256 {
		return spec, fmt.Errorf("prov-db-memory %q is not a memory size of at least 256M", conf.ProvMem)
	}
	spec.DiskGB, err = config.ParseUnitMeasurementToInt("G,bytes,required", conf.ProvDisk, true)
	if err != nil || spec.DiskGB < 1 {
		return spec, fmt.Errorf("prov-db-disk-size %q is not a disk size of at least 1G", conf.ProvDisk)
	}
	user, password := misc.SplitPair(conf.GetDecryptedValue("onpremise-ssh-credential"))
	if strings.TrimSpace(user) == "" {
		user = "root"
	}
	if password != "" {
		return spec, errors.New("a created VM is reached with the on-premise SSH key: onpremise-ssh-credential must carry no password (user: only)")
	}
	spec.User = user
	spec.PublicKey, err = sshPublicKeyOf(cluster.OnPremiseGetSSHKey())
	if err != nil {
		return spec, err
	}
	return spec, nil
}

// hostVMNetwork is the SDN network of a VNet as the VM creation needs it: its zone (whose IPAM
// gives the address by DHCP and whose DNS publishes the name) and its DNS domain.
type hostVMNetwork struct {
	VNet   string
	Zone   proxmox.SDNZone
	Domain string // <dnszoneprefix>.<dnszone>
}

// hostVMNetworkOf reads the VNet from Proxmox and checks what the creation relies on (F5): a
// zone with an IPAM, DHCP (a Simple zone on Proxmox VE 8) and a DNS with its zone, and a subnet
// publishing under prov-orchestrator-cluster.
func (cluster *Cluster) hostVMNetworkOf(ctx context.Context, client *proxmox.Client, vnet string) (hostVMNetwork, error) {
	n := hostVMNetwork{VNet: vnet}
	vnets, err := client.SDNVNets(ctx)
	if err != nil {
		return n, fmt.Errorf("the SDN VNets: %w", err)
	}
	zoneID := ""
	for _, v := range vnets {
		if v.VNet == vnet {
			zoneID = v.Zone
		}
	}
	if zoneID == "" {
		return n, fmt.Errorf("prov-net-cni-cluster: no SDN VNet %q (or the token lacks SDN.Audit on it)", vnet)
	}
	zones, err := client.SDNZones(ctx)
	if err != nil {
		return n, fmt.Errorf("the SDN zones: %w", err)
	}
	found := false
	for _, z := range zones {
		if z.Zone == zoneID {
			n.Zone, found = z, true
		}
	}
	switch {
	case !found:
		return n, fmt.Errorf("the SDN zone %q of the VNet %q is not readable (the token needs SDN.Audit on /sdn/zones/%s)", zoneID, vnet, zoneID)
	case n.Zone.IPAM == "" || n.Zone.DHCP == "":
		return n, fmt.Errorf("the SDN zone %q of the VNet %q gives no address: it needs an IPAM and DHCP (a Simple zone with dhcp=dnsmasq)", zoneID, vnet)
	case n.Zone.DNS == "" || n.Zone.DNSZone == "":
		return n, fmt.Errorf("the SDN zone %q of the VNet %q publishes no name: it needs a DNS server and a dnszone", zoneID, vnet)
	}
	subnets, err := client.SDNSubnets(ctx, vnet)
	if err != nil {
		return n, fmt.Errorf("the subnets of the VNet %q: %w", vnet, err)
	}
	want := strings.Trim(strings.TrimSpace(cluster.Conf.ProvOrchestratorCluster), ".")
	var seen []string
	for _, sub := range subnets {
		domain := n.Zone.DNSZone
		if sub.DNSZonePrefix != "" {
			domain = sub.DNSZonePrefix + "." + domain
		}
		if domain == want {
			n.Domain = domain
			return n, nil
		}
		seen = append(seen, domain)
	}
	return n, fmt.Errorf("the VNet %q publishes its VMs under %v, not under prov-orchestrator-cluster %q", vnet, seen, want)
}

// withBridge is a network device value (virtio=<mac>,bridge=vmbr0,firewall=1) on another bridge,
// its model and MAC kept.
func withBridge(net0 string, bridge string) string {
	if strings.TrimSpace(net0) == "" {
		return "virtio,bridge=" + bridge
	}
	parts := strings.Split(net0, ",")
	out := make([]string, 0, len(parts)+1)
	set := false
	for _, p := range parts {
		if strings.HasPrefix(p, "bridge=") {
			p, set = "bridge="+bridge, true
		}
		if strings.HasPrefix(p, "tag=") {
			continue // a VLAN tag of the template's bridge means nothing on the VNet
		}
		out = append(out, p)
	}
	if !set {
		out = append(out, "bridge="+bridge)
	}
	return strings.Join(out, ",")
}

// sshPublicKeyOf is the public half of the private key file path, in the authorized_keys form.
func sshPublicKeyOf(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("the on-premise SSH key %s, whose public half a created VM gets: %w", path, err)
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return "", fmt.Errorf("the on-premise SSH key %s, whose public half a created VM gets: %w", path, err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), nil
}

// proxmoxSSHKeysParam encodes an authorized_keys value as the API's sshkeys parameter wants
// it: percent-encoded (spaces as %20), and then form-encoded like any parameter.
func proxmoxSSHKeysParam(keys string) string {
	return strings.ReplaceAll(url.QueryEscape(keys), "+", "%20")
}

// configString is a value of a VM configuration as a string.
func configString(cfg map[string]interface{}, key string) string {
	switch v := cfg[key].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

var proxmoxDiskKey = regexp.MustCompile(`^(scsi|virtio|sata|ide)[0-9]+$`)

// cloudInitDrive tells whether the VM configuration has a cloud-init drive.
func cloudInitDrive(cfg map[string]interface{}) bool {
	for k := range cfg {
		if proxmoxDiskKey.MatchString(k) && strings.Contains(configString(cfg, k), "cloudinit") {
			return true
		}
	}
	return false
}

// bootDisk is the disk the VM boots from: the first disk of its boot order that is neither a
// CD-ROM nor the cloud-init drive, and its size in GiB (0 when not stated).
func bootDisk(cfg map[string]interface{}) (string, int, error) {
	var order []string
	if b := configString(cfg, "boot"); strings.HasPrefix(b, "order=") {
		order = strings.Split(strings.TrimPrefix(b, "order="), ";")
	}
	order = append(order, "scsi0", "virtio0", "sata0", "ide0")
	for _, k := range order {
		v := configString(cfg, k)
		if !proxmoxDiskKey.MatchString(k) || v == "" || strings.Contains(v, "media=cdrom") || strings.Contains(v, "cloudinit") {
			continue
		}
		return k, diskSizeGiB(v), nil
	}
	return "", 0, errors.New("the template has no boot disk")
}

// diskSizeGiB reads the size= of a disk value (2G, 2252M, 10T), in GiB rounded up.
func diskSizeGiB(v string) int {
	for _, part := range strings.Split(v, ",") {
		s, ok := strings.CutPrefix(part, "size=")
		if !ok || s == "" {
			continue
		}
		unit := s[len(s)-1]
		n, err := strconv.ParseFloat(strings.TrimRight(s, "KMGT"), 64)
		if err != nil {
			return 0
		}
		switch unit {
		case 'K':
			n /= 1024 * 1024
		case 'M':
			n /= 1024
		case 'T':
			n *= 1024
		case 'G':
		default:
			n /= 1024 * 1024 * 1024 // bytes
		}
		g := int(n)
		if float64(g) < n {
			g++
		}
		return g
	}
	return 0
}

// hasTag tells whether the semicolon (or comma, space) separated tags hold tag.
func hasTag(tags string, tag string) bool {
	for _, t := range strings.FieldsFunc(tags, func(r rune) bool { return r == ';' || r == ',' || r == ' ' }) {
		if t == tag {
			return true
		}
	}
	return false
}

// recordHostVM writes server=node/vmid into prov-db-host-vmids (the server's URL, host:port) and
// saves the configuration, so the host facet, the rolling upgrade and the unprovisioning find
// the VM; forget (vm empty) removes the server's entry.
func (cluster *Cluster) recordHostVM(server *ServerMonitor, vm *proxmoxVM) error {
	cluster.hostVMsMutex.Lock()
	defer cluster.hostVMsMutex.Unlock()
	if _, err := parseHostVMIDs(cluster.Conf.ProvDbHostVmids); err != nil {
		return err
	}
	// the entry repman wrote (the URL) or its host:port form, never a bare name another
	// server's entry may use
	keys := map[string]bool{server.URL: true}
	if vm == nil {
		keys[misc.Unbracket(server.Host)+":"+server.Port] = true
	}
	var pairs []string
	for _, pair := range strings.Split(cluster.Conf.ProvDbHostVmids, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		host, _, _ := strings.Cut(pair, "=")
		if keys[strings.TrimSpace(host)] {
			continue
		}
		pairs = append(pairs, pair)
	}
	if vm != nil {
		pairs = append(pairs, server.URL+"="+vm.Node+"/"+vm.VMID)
	}
	cluster.Conf.ProvDbHostVmids = strings.Join(pairs, ",")
	if cluster.ConfigManager != nil {
		cluster.ConfigManager.SaveConfig(cluster, false)
	}
	return nil
}

// logHostVM logs one step of the creation or destruction of a VM with the pvesh command that
// reproduces it (F11); never the token (F10).
func (cluster *Cluster) logHostVM(level string, format string, args ...interface{}) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, "Proxmox: "+format, args...)
}

// provisionHostVM creates the VM of server from prov-db-host-template, when the template is
// set and the server has no VM in prov-db-host-vmids: a full clone on the SDN VNet of
// prov-net-cni-cluster, named <server>.<cluster>; Proxmox gives it its address by DHCP from the
// VNet's IPAM and publishes <server>.<cluster>.<prov-orchestrator-cluster> in its DNS. It waits
// until the guest answers on SSH with cloud-init done and the server's name resolves to the
// address. The whole creation (clone, configuration, start, first boot with the package
// upgrade, cloud-init, the DNS record) is bounded by prov-db-host-reboot-timeout. A VM created
// and then failed stays recorded and tagged: the unprovisioning destroys it; nothing is deleted
// half-way.
func (cluster *Cluster) provisionHostVM(o *proxmoxOrchestrator, server *ServerMonitor) error {
	if server == nil {
		return errors.New("no server")
	}
	template := strings.TrimSpace(cluster.Conf.ProvDbHostTemplate)
	if template == "" {
		return nil // the creation is off (T14)
	}
	if vm, ok, err := cluster.hostVM(server); err != nil {
		return err
	} else if ok {
		// F5: the entry is checked against Proxmox. One left behind by an unprovisioning whose
		// configuration save did not land (repman stopped right after) names a VM that no longer
		// exists: it is dropped and a VM created, instead of an SSH bootstrap against nothing.
		gone, err := o.hostVMGone(vm)
		if err != nil || !gone {
			cluster.logHostVM(config.LvlInfo, "%s has the VM %s/%s in prov-db-host-vmids, no VM created", server.URL, vm.Node, vm.VMID)
			return nil
		}
		cluster.logHostVM(config.LvlWarn, "the VM %s/%s of %s in prov-db-host-vmids no longer exists in Proxmox: its entry is removed and a VM is created", vm.Node, vm.VMID, server.URL)
		if err := cluster.recordHostVM(server, nil); err != nil {
			return err
		}
	}
	tpl, err := parseHostTemplate(template)
	if err != nil {
		return err
	}
	if cluster.Conf.IsVariableImmutable("prov-db-host-vmids") {
		return fmt.Errorf("no VM created for %s: prov-db-host-vmids is set in a file under /etc, repman cannot record the VM it would create", server.URL)
	}
	spec, err := cluster.hostVMSpecFor(server)
	if err != nil {
		return fmt.Errorf("no VM created for %s: %w", server.URL, err)
	}
	host := misc.Unbracket(server.Host)
	// the checks have their own bound; the creation's starts once this server holds the
	// creation lock, so a server queued behind others is not charged their clones and starts
	checks, cancelChecks := context.WithTimeout(context.Background(), proxmox.DefaultTimeout*2)
	defer cancelChecks()
	// F5: a name already published is a host that exists, not ours to duplicate
	if addrs, err := hostResolve(checks, host); err == nil && len(addrs) > 0 {
		return fmt.Errorf("no VM created for %s: %s already resolves to %v; name its VM in prov-db-host-vmids if it is one", server.URL, host, addrs)
	}
	client, err := o.client()
	if err != nil {
		return err
	}
	network, err := cluster.hostVMNetworkOf(checks, client, spec.VNet)
	if err != nil {
		return fmt.Errorf("no VM created for %s: %w", server.URL, err)
	}
	tcfg, err := client.VMConfig(checks, tpl.Node, tpl.VMID)
	if err != nil {
		return fmt.Errorf("prov-db-host-template %s/%s: %w", tpl.Node, tpl.VMID, err)
	}
	if configString(tcfg, "template") != "1" {
		return fmt.Errorf("prov-db-host-template %s/%s is not a template (convert it in Proxmox: qm template %s)", tpl.Node, tpl.VMID, tpl.VMID)
	}
	if !cloudInitDrive(tcfg) {
		return fmt.Errorf("prov-db-host-template %s/%s has no cloud-init drive (qm set %s --scsi1 <storage>:cloudinit)", tpl.Node, tpl.VMID, tpl.VMID)
	}
	disk, diskGiB, err := bootDisk(tcfg)
	if err != nil {
		return fmt.Errorf("prov-db-host-template %s/%s: %w", tpl.Node, tpl.VMID, err)
	}

	// clone, configuration and start one VM at a time: the next free id is the same for two
	// clones asked at once, and two starts at once on the VNet contend for its IPAM and DHCP
	// (on the lab the second start timed out)
	var ctx context.Context
	cancel := context.CancelFunc(func() {})
	defer func() { cancel() }()
	vm, err := func() (proxmoxVM, error) {
		cluster.hostVMCreateMutex.Lock()
		defer cluster.hostVMCreateMutex.Unlock()
		ctx, cancel = context.WithTimeout(context.Background(), cluster.hostRebootTimeout())
		vm, err := cluster.cloneHostVM(ctx, client, server, tpl, spec.Name)
		if err != nil {
			return vm, err
		}
		keep := hostVMKept(vm, server)
		vcfg, err := client.VMConfig(ctx, vm.Node, vm.VMID)
		if err != nil {
			return vm, fmt.Errorf("%s: %w", keep, err)
		}
		net0 := withBridge(configString(vcfg, "net0"), network.VNet)
		params := url.Values{}
		params.Set("cores", strconv.Itoa(spec.Cores))
		params.Set("memory", strconv.Itoa(spec.MemoryMB))
		params.Set("net0", net0)
		params.Set("ipconfig0", "ip=dhcp")
		params.Set("ciuser", spec.User)
		params.Set("sshkeys", proxmoxSSHKeysParam(spec.PublicKey))
		params.Set("onboot", "1")
		if configString(tcfg, "ciupgrade") == "0" {
			// the packages are upgraded at the first boot (the Proxmox default, which the template turned off)
			params.Set("ciupgrade", "1")
		}
		cluster.logHostVM(config.LvlInfo, "configuring the VM %s/%s of %s: pvesh set /nodes/%s/qemu/%s/config --cores %d --memory %d --net0 %s --ipconfig0 ip=dhcp --ciuser %s --sshkeys <repman's public key> --onboot 1",
			vm.Node, vm.VMID, server.URL, vm.Node, vm.VMID, spec.Cores, spec.MemoryMB, net0, spec.User)
		if err := client.SetVMConfig(ctx, vm.Node, vm.VMID, params); err != nil {
			return vm, fmt.Errorf("configuration of %s: %w", keep, err)
		}
		if spec.DiskGB > diskGiB {
			size := strconv.Itoa(spec.DiskGB) + "G"
			cluster.logHostVM(config.LvlInfo, "growing the disk %s of the VM %s/%s of %s to %s: pvesh set /nodes/%s/qemu/%s/resize --disk %s --size %s",
				disk, vm.Node, vm.VMID, server.URL, size, vm.Node, vm.VMID, disk, size)
			upid, err := client.ResizeDisk(ctx, vm.Node, vm.VMID, disk, size)
			if err == nil && upid != "" {
				err = client.WaitTask(ctx, vm.Node, upid, 2*time.Second)
			}
			if err != nil {
				return vm, fmt.Errorf("disk resize of %s: %w", keep, err)
			}
		}
		cluster.logHostVM(config.LvlInfo, "starting the VM %s/%s of %s: pvesh create /nodes/%s/qemu/%s/status/start", vm.Node, vm.VMID, server.URL, vm.Node, vm.VMID)
		upid, err := client.StartVM(ctx, vm.Node, vm.VMID)
		if err == nil {
			err = client.WaitTask(ctx, vm.Node, upid, 2*time.Second)
		}
		if err != nil {
			return vm, fmt.Errorf("start of %s (no free address left in the VNet %s's subnet makes the start fail too): %w", keep, network.VNet, err)
		}
		return vm, nil
	}()
	if err != nil {
		return err
	}
	keep := hostVMKept(vm, server)
	ip, err := cluster.waitHostVMAddress(ctx, client, network, vm)
	if err != nil {
		return fmt.Errorf("%s: %w", keep, err)
	}
	cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s got the address %s from the IPAM %s of the VNet %s", vm.Node, vm.VMID, server.URL, ip, network.Zone.IPAM, network.VNet)
	if err := cluster.waitGuestSSH(ctx, ip); err != nil {
		return fmt.Errorf("%s: %w", keep, err)
	}
	if err := cluster.waitGuestCloudInit(ctx, server, ip); err != nil {
		return fmt.Errorf("%s: %w", keep, err)
	}
	if err := cluster.waitHostName(ctx, host, ip); err != nil {
		return fmt.Errorf("%s: %w", keep, err)
	}
	cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s is up at %s (%s), cloud-init done: provisioning the database in it", vm.Node, vm.VMID, server.URL, host, ip)
	return nil
}

// hostVMPollInterval is the poll interval of the waits of the VM creation; a variable for the tests.
var hostVMPollInterval = 3 * time.Second

// hostResolve resolves a host name; a variable for the tests.
var hostResolve = func(ctx context.Context, host string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, host)
}

// waitHostVMAddress waits, until ctx ends, for the IPAM of the VNet's zone to hold the address
// Proxmox gave the VM at its start.
func (cluster *Cluster) waitHostVMAddress(ctx context.Context, client *proxmox.Client, network hostVMNetwork, vm proxmoxVM) (string, error) {
	last := "no entry yet"
	for {
		entries, err := client.IPAMStatus(ctx, network.Zone.IPAM)
		if err != nil {
			last = err.Error()
		} else {
			for _, e := range entries {
				if e.VMID == vm.VMID && e.VNet == network.VNet && e.IP != "" {
					ip, _, _ := strings.Cut(e.IP, "/")
					return ip, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("no address in the IPAM %s for the VNet %s within %s (prov-db-host-reboot-timeout): %s", network.Zone.IPAM, network.VNet, cluster.hostRebootTimeout(), last)
		case <-time.After(hostVMPollInterval):
		}
	}
}

// waitGuestSSH waits, until ctx ends, for the guest to answer on its SSH port at ip.
func (cluster *Cluster) waitGuestSSH(ctx context.Context, ip string) error {
	address := net.JoinHostPort(ip, strconv.Itoa(cluster.Conf.OnPremiseSSHPort))
	for {
		err := hostGuestReachable(address, 5*time.Second)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the guest does not answer on %s within %s (prov-db-host-reboot-timeout): %w", address, cluster.hostRebootTimeout(), err)
		case <-time.After(hostVMPollInterval):
		}
	}
}

// waitHostName waits, until ctx ends, for the server's name to resolve to the VM's address:
// the record the SDN's DNS writes at the allocation, as repman and the other servers read it.
func (cluster *Cluster) waitHostName(ctx context.Context, host string, ip string) error {
	last := "no answer yet"
	for {
		addrs, err := hostResolve(ctx, host)
		switch {
		case err != nil:
			last = err.Error()
		default:
			for _, a := range addrs {
				if a == ip {
					return nil
				}
			}
			last = fmt.Sprintf("resolves to %v", addrs)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s does not resolve to %s within %s (prov-db-host-reboot-timeout; a negative answer cached by the resolver lasts the zone's SOA minimum): %s", host, ip, cluster.hostRebootTimeout(), last)
		case <-time.After(hostVMPollInterval):
		}
	}
}

// hostVMKept names a VM whose creation failed: it stays for the unprovisioning to destroy.
func hostVMKept(vm proxmoxVM, server *ServerMonitor) string {
	return fmt.Sprintf("the VM %s/%s of %s (left for the unprovisioning to destroy)", vm.Node, vm.VMID, server.URL)
}

// cloneHostVM takes the next free id and clones the template into it (the caller holds
// hostVMCreateMutex), and records the VM in prov-db-host-vmids as soon as it exists.
func (cluster *Cluster) cloneHostVM(ctx context.Context, client *proxmox.Client, server *ServerMonitor, tpl proxmoxVM, name string) (proxmoxVM, error) {
	vmid, err := client.NextID(ctx)
	if err != nil {
		return proxmoxVM{}, fmt.Errorf("no VM created for %s: the next free id: %w", server.URL, err)
	}
	vm := proxmoxVM{Node: tpl.Node, VMID: vmid}
	cluster.logHostVM(config.LvlInfo, "creating the VM of %s: pvesh create /nodes/%s/qemu/%s/clone --newid %s --name %s --full 1",
		server.URL, tpl.Node, tpl.VMID, vmid, name)
	upid, err := client.CloneVM(ctx, tpl.Node, tpl.VMID, vmid, name)
	if err != nil {
		return vm, fmt.Errorf("no VM created for %s: clone of %s/%s: %w", server.URL, tpl.Node, tpl.VMID, err)
	}
	// the VM exists from the clone's start: record it now, so a failed clone is destroyed by
	// the unprovisioning too
	if err := cluster.recordHostVM(server, &vm); err != nil {
		return vm, err
	}
	if err := client.WaitTask(ctx, tpl.Node, upid, 2*time.Second); err != nil {
		return vm, fmt.Errorf("clone of %s/%s into %s for %s (left for the unprovisioning to destroy if Proxmox kept it; it has no %s tag yet: check it in Proxmox): %w",
			tpl.Node, tpl.VMID, vmid, server.URL, cluster.hostVMTag(), err)
	}
	// the mark first, before anything else can fail: the unprovisioning destroys only a VM
	// with the cluster's tag
	cluster.logHostVM(config.LvlInfo, "tagging the VM %s/%s of %s: pvesh set /nodes/%s/qemu/%s/config --tags 'repman;%s'",
		vm.Node, vm.VMID, server.URL, vm.Node, vm.VMID, cluster.hostVMTag())
	mark := url.Values{}
	mark.Set("tags", "repman;"+cluster.hostVMTag())
	mark.Set("description", fmt.Sprintf("Created by replication-manager for the database server %s of the cluster %s; destroyed by its unprovisioning.", server.URL, cluster.Name))
	if err := client.SetVMConfig(ctx, vm.Node, vm.VMID, mark); err != nil {
		return vm, fmt.Errorf("tag of the VM %s/%s of %s (recorded, but without the %s tag the unprovisioning keeps it: tag or remove it in Proxmox): %w",
			vm.Node, vm.VMID, server.URL, cluster.hostVMTag(), err)
	}
	return vm, nil
}

// guestCloudInitStatus reads cloud-init's status in the guest at address; a variable for the tests.
var guestCloudInitStatus = func(cluster *Cluster, address string) (string, error) {
	outs, err := cluster.OnPremiseSSHRun(address, "cloud-init status 2>/dev/null || true")
	if err != nil {
		return "", err
	}
	if len(outs) == 0 {
		return "", nil
	}
	return outs[0], nil
}

// waitGuestCloudInit waits, until ctx ends, for the guest to accept repman's SSH key and for
// cloud-init to end its first boot (the package upgrade among it): the on-premise provisioning
// installs packages and would collide with the upgrade. A cloud-init that ended in error is a
// warning: the guest answers, the provisioning goes on.
func (cluster *Cluster) waitGuestCloudInit(ctx context.Context, server *ServerMonitor, address string) error {
	last := "no answer yet"
	for {
		out, err := guestCloudInitStatus(cluster, address)
		status := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(out), "status:"))
		switch {
		case err != nil:
			last = "SSH: " + err.Error()
		case status == "" || strings.HasPrefix(status, "done") || strings.HasPrefix(status, "disabled"):
			return nil
		case strings.HasPrefix(status, "error"), strings.HasPrefix(status, "degraded"):
			cluster.logHostVM(config.LvlWarn, "cloud-init ended with %q in the guest of %s (cloud-init status --long tells why): provisioning goes on", status, server.URL)
			return nil
		default:
			last = "cloud-init is " + status
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the guest is not ready within %s (prov-db-host-reboot-timeout, the first boot and its package upgrade included): %s", cluster.hostRebootTimeout(), last)
		case <-time.After(hostVMPollInterval):
		}
	}
}

// unprovisionHostVM destroys the VM of server when repman created it: the VM in
// prov-db-host-vmids carries the cluster's tag (read from Proxmox now, F5). A clean shutdown
// first, the hard stop only if the guest does not go down in time (the VM is being destroyed),
// then the deletion with its disks, then the entry is removed. A VM without the tag is the
// operator's: kept, with its entry. A VM already gone only loses its entry.
func (cluster *Cluster) unprovisionHostVM(o *proxmoxOrchestrator, server *ServerMonitor) error {
	vm, ok, err := cluster.hostVM(server)
	if err != nil || !ok {
		return err
	}
	client, err := o.client()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cluster.hostRebootTimeout())
	defer cancel()
	cfg, err := client.VMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		if vmGone(err) {
			cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s no longer exists: its entry is removed from prov-db-host-vmids", vm.Node, vm.VMID, server.URL)
			return cluster.recordHostVM(server, nil)
		}
		return fmt.Errorf("the VM %s/%s of %s: %w", vm.Node, vm.VMID, server.URL, err)
	}
	if !hasTag(configString(cfg, "tags"), cluster.hostVMTag()) {
		cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s has no tag %s: not created by replication-manager, kept", vm.Node, vm.VMID, server.URL, cluster.hostVMTag())
		return nil
	}
	if configString(cfg, "template") == "1" {
		return fmt.Errorf("the VM %s/%s of %s is a template: never destroyed", vm.Node, vm.VMID, server.URL)
	}
	st, err := client.VMStatus(ctx, vm.Node, vm.VMID)
	if err != nil {
		return fmt.Errorf("the VM %s/%s of %s: %w", vm.Node, vm.VMID, server.URL, err)
	}
	if st.Status != "stopped" {
		cluster.logHostVM(config.LvlInfo, "shutting down the VM %s/%s of %s before its destruction: pvesh create /nodes/%s/qemu/%s/status/shutdown", vm.Node, vm.VMID, server.URL, vm.Node, vm.VMID)
		sctx, scancel := context.WithTimeout(ctx, 120*time.Second)
		upid, err := client.ShutdownVM(sctx, vm.Node, vm.VMID)
		if err == nil {
			err = client.WaitTask(sctx, vm.Node, upid, 2*time.Second)
		}
		scancel()
		if err != nil {
			cluster.logHostVM(config.LvlWarn, "the clean shutdown of the VM %s/%s of %s did not end (%s): powering it off before its destruction: pvesh create /nodes/%s/qemu/%s/status/stop",
				vm.Node, vm.VMID, server.URL, err, vm.Node, vm.VMID)
			upid, err := client.StopVM(ctx, vm.Node, vm.VMID)
			if err == nil {
				err = client.WaitTask(ctx, vm.Node, upid, 2*time.Second)
			}
			if err != nil {
				return fmt.Errorf("stop of the VM %s/%s of %s: %w", vm.Node, vm.VMID, server.URL, err)
			}
		}
	}
	cluster.logHostVM(config.LvlInfo, "destroying the VM %s/%s of %s: pvesh delete /nodes/%s/qemu/%s --purge 1 --destroy-unreferenced-disks 1", vm.Node, vm.VMID, server.URL, vm.Node, vm.VMID)
	// one destruction at a time, like the creations: two at once make the SDN's DNS remove two
	// records at once, and on the lab PowerDNS (SQLite) answered 500 to one of them, which
	// Proxmox only logs: the record stayed and the name kept resolving
	err = func() error {
		cluster.hostVMCreateMutex.Lock()
		defer cluster.hostVMCreateMutex.Unlock()
		// its own bound from when the lock is held: a deletion queued behind others (or behind
		// a creation) is not charged their time
		dctx, dcancel := context.WithTimeout(context.Background(), cluster.hostRebootTimeout())
		defer dcancel()
		upid, err := client.DeleteVM(dctx, vm.Node, vm.VMID)
		if err == nil {
			err = client.WaitTask(dctx, vm.Node, upid, 2*time.Second)
		}
		return err
	}()
	if err != nil {
		return fmt.Errorf("destruction of the VM %s/%s of %s: %w", vm.Node, vm.VMID, server.URL, err)
	}
	cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s is destroyed", vm.Node, vm.VMID, server.URL)
	return cluster.recordHostVM(server, nil)
}

// hostVMGone tells whether Proxmox says the VM does not exist; an error when it cannot tell.
func (o *proxmoxOrchestrator) hostVMGone(vm proxmoxVM) (bool, error) {
	client, err := o.client()
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), proxmox.DefaultTimeout)
	defer cancel()
	if _, err := client.VMConfig(ctx, vm.Node, vm.VMID); err != nil {
		if vmGone(err) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// vmGone tells whether the API says the VM does not exist (a 500 "does not exist" on the
// versions of today, a 404 on others).
func vmGone(err error) bool {
	var apiErr *proxmox.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == 404 || strings.Contains(apiErr.Message, "does not exist")
}

// provisionHostFirst creates the VM of server before its on-premise provisioning, on a backend
// that drives the hosts (ProvisionHost: nil when there is nothing to create).
func (cluster *Cluster) provisionHostFirst(server *ServerMonitor) error {
	orch := cluster.orchestrator(server)
	if !orch.Traits().HasHost {
		return nil
	}
	if err := orch.ProvisionHost(server); err != nil {
		cluster.logHostVM(config.LvlErr, "%s", err)
		return err
	}
	return nil
}

// unprovisionHostAfter destroys the VM the backend created for server, after its on-premise
// unprovisioning, on a backend that drives the hosts (UnprovisionHost).
func (cluster *Cluster) unprovisionHostAfter(server *ServerMonitor) error {
	orch := cluster.orchestrator(server)
	if !orch.Traits().HasHost {
		return nil
	}
	if err := orch.UnprovisionHost(server); err != nil {
		cluster.logHostVM(config.LvlErr, "%s", err)
		return err
	}
	return nil
}
