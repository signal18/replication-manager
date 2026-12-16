// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/proxmox"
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

// hostVMSpec is what the clone of a server's VM gets: the common spec and its SDN VNet.
type hostVMSpec struct {
	hostGuestSpec
	VNet string // prov-net-cni-cluster: the SDN VNet of its network card
}

// hostVMSpecFor builds the VM of server from the cluster's settings: prov-net-cni and
// prov-net-cni-cluster (the SDN VNet), prov-orchestrator-cluster (the DNS domain), then the
// common spec (hostGuestSpecFor).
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
	if cluster.hostNetworkDomain() == "" {
		return spec, errors.New("prov-orchestrator-cluster must be the DNS domain the VNet publishes its VMs under (<dnszoneprefix>.<dnszone>)")
	}
	if want := server.Name + cluster.hostNetworkDomain(); misc.Unbracket(server.Host) != want {
		return spec, fmt.Errorf("the server %s is not named %s: prov-net-cni, prov-net-cni-cluster, prov-orchestrator-cluster and prov-db-host-template are set before the servers are added (or the cluster is reloaded)", server.URL, want)
	}
	guest, err := cluster.hostGuestSpecFor(server)
	spec.hostGuestSpec = guest
	return spec, err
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
	vm, err := func() (hostVMRef, error) {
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

// waitHostVMAddress waits, until ctx ends, for the IPAM of the VNet's zone to hold the address
// Proxmox gave the VM at its start.
func (cluster *Cluster) waitHostVMAddress(ctx context.Context, client *proxmox.Client, network hostVMNetwork, vm hostVMRef) (string, error) {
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

// cloneHostVM takes the next free id and clones the template into it (the caller holds
// hostVMCreateMutex), and records the VM in prov-db-host-vmids as soon as it exists.
func (cluster *Cluster) cloneHostVM(ctx context.Context, client *proxmox.Client, server *ServerMonitor, tpl hostVMRef, name string) (hostVMRef, error) {
	vmid, err := client.NextID(ctx)
	if err != nil {
		return hostVMRef{}, fmt.Errorf("no VM created for %s: the next free id: %w", server.URL, err)
	}
	vm := hostVMRef{Node: tpl.Node, VMID: vmid}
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
func (o *proxmoxOrchestrator) hostVMGone(vm hostVMRef) (bool, error) {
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
