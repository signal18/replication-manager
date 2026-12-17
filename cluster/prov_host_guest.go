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
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"golang.org/x/crypto/ssh"
)

// What the backends that create the VM under a database server share (proxmox, design
// section 10.6; openstack, section 10.7): the record of the VM in prov-db-host-vmids, the
// ownership tag, the DNS domain of the servers, the guest's SSH key and user, and the waits of
// a first boot (SSH, cloud-init, the name). Each backend keeps its own API calls.

// defaultHostRebootTimeout bounds a host action when prov-db-host-reboot-timeout is unset.
const defaultHostRebootTimeout = 600 * time.Second

// hostVMRef is the VM under a database server: node/vmid on Proxmox, region/server-uuid on
// OpenStack.
type hostVMRef struct {
	Node string
	VMID string
}

// parseHostVMIDs reads prov-db-host-vmids: host=node/vmid pairs, comma separated. A host is
// a database server's host, host:port, or name.
func parseHostVMIDs(value string) (map[string]hostVMRef, error) {
	out := map[string]hostVMRef{}
	for _, pair := range strings.Split(value, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		host, target, ok := strings.Cut(pair, "=")
		node, vmid, ok2 := strings.Cut(strings.TrimSpace(target), "/")
		host, node, vmid = strings.TrimSpace(host), strings.TrimSpace(node), strings.TrimSpace(vmid)
		if !ok || !ok2 || host == "" || node == "" || vmid == "" {
			return nil, fmt.Errorf("prov-db-host-vmids: %q is not host=node/vmid", pair)
		}
		out[host] = hostVMRef{Node: node, VMID: vmid}
	}
	return out, nil
}

// hostVM is the VM of a server in prov-db-host-vmids, by host:port, host, then name.
func (cluster *Cluster) hostVM(server *ServerMonitor) (hostVMRef, bool, error) {
	if server == nil {
		return hostVMRef{}, false, errors.New("no server")
	}
	vms, err := parseHostVMIDs(cluster.Conf.ProvDbHostVmids)
	if err != nil {
		return hostVMRef{}, false, err
	}
	host := misc.Unbracket(server.Host)
	for _, key := range []string{server.URL, host + ":" + server.Port, server.Host, host, server.Name} {
		if key == "" {
			continue
		}
		if vm, ok := vms[key]; ok {
			return vm, true, nil
		}
	}
	return hostVMRef{}, false, nil
}

// hostRebootTimeout is prov-db-host-reboot-timeout, the bound of one host action.
func (cluster *Cluster) hostRebootTimeout() time.Duration {
	if cluster.Conf == nil || cluster.Conf.ProvDbHostRebootTimeout <= 0 {
		return defaultHostRebootTimeout
	}
	return time.Duration(cluster.Conf.ProvDbHostRebootTimeout) * time.Second
}

// hostVMTag is the tag every VM created for the servers of a cluster carries (a Proxmox tag;
// on OpenStack a Nova tag, also on the port, the security group), the mark the unprovisioning
// checks before it destroys anything. Proxmox tags are lower case letters, digits, and - _ + .
func (cluster *Cluster) hostVMTag() string {
	label := hostLabel(cluster.Name, 50)
	if label != cluster.Name {
		// a name the tag cannot carry as is (case, other characters, length) gets a short hash
		// of the real name, so two clusters never share a tag (a_b and a.b, long prefixes)
		sum := sha256.Sum256([]byte(cluster.Name))
		label = strings.Trim(hostLabel(cluster.Name, 40), "-") + "-" + hex.EncodeToString(sum[:4])
	}
	return "repman-" + label
}

var hostLabelInvalid = regexp.MustCompile(`[^a-z0-9-]+`)

// hostLabel turns s into a DNS label of at most max characters (a VM name, the guest's
// hostname, a tag): lower case letters, digits and dashes, no dash at either end.
func hostLabel(s string, max int) string {
	l := hostLabelInvalid.ReplaceAllString(strings.ToLower(s), "-")
	if len(l) > max {
		l = l[:max]
	}
	l = strings.Trim(l, "-")
	if l == "" {
		l = "db"
	}
	return l
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// hostNetworkDomain is the DNS suffix of the database servers of a cluster whose VMs repman
// creates (prov-db-host-template and prov-net-cni set): .<cluster>.<prov-orchestrator-cluster>,
// where prov-orchestrator-cluster is the DNS domain the VMs are published under: on Proxmox the
// domain the VNet's subnet publishes them under (its dnszoneprefix and its zone's dnszone,
// checked at each creation), on OpenStack the Designate zone repman writes the record in. The
// formula of OpenSVC's CNI (.<cluster>.svc.<prov-orchestrator-cluster>) with the subnet's
// prefix in place of svc. "" otherwise: the servers keep their names (on OpenStack without a
// zone, their addresses).
func (cluster *Cluster) hostNetworkDomain() string {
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
func (cluster *Cluster) recordHostVM(server *ServerMonitor, vm *hostVMRef) error {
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

// hostBackendNames are the names of the backends that create VMs, as their log lines start.
var hostBackendNames = map[string]string{"proxmox": "Proxmox", "openstack": "OpenStack"}

// logHostVM logs one step of the creation or destruction of a VM with the command that
// reproduces it (pvesh, openstack: F11); never a secret (F10). The line starts with the
// backend's name.
func (cluster *Cluster) logHostVM(level string, format string, args ...interface{}) {
	prefix := "Proxmox: "
	if name, ok := hostBackendNames[cluster.Orchestrator().Type()]; ok {
		prefix = name + ": "
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, prefix+format, args...)
	if hostVMLogHook != nil {
		hostVMLogHook(fmt.Sprintf(prefix+format, args...))
	}
}

// hostVMLogHook sees each line logHostVM logs; nil outside the tests (which check that no
// secret is logged).
var hostVMLogHook func(line string)

// hostVMPollInterval is the poll interval of the waits of the VM creation; a variable for the tests.
var hostVMPollInterval = 3 * time.Second

// hostResolve resolves a host name; a variable for the tests.
var hostResolve = func(ctx context.Context, host string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, host)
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

// hostGuestSpec is what every created VM gets, whatever the backend: its name, its size and
// its access.
type hostGuestSpec struct {
	Name      string // <server>.<cluster>: the VM's name, the start of its DNS record
	Cores     int
	MemoryMB  int
	DiskGB    int
	User      string
	PublicKey string
}

// hostGuestSpecFor builds the VM of server from the cluster's settings: the server's short
// name, prov-db-cpu-cores, prov-db-memory, prov-db-disk-size, the user of
// onpremise-ssh-credential and the public half of the on-premise SSH key. The backend checks
// its network and the server's name before.
func (cluster *Cluster) hostGuestSpecFor(server *ServerMonitor) (hostGuestSpec, error) {
	conf := cluster.Conf
	var spec hostGuestSpec
	name := server.Name
	if net.ParseIP(misc.Unbracket(server.Host)) != nil {
		// a server named by its address (no DNS zone: the address is the name, never published):
		// the VM gets the address as a label, 10-0-1-21
		name = hostLabel(name, 63)
	}
	if !dnsLabel.MatchString(name) || !dnsLabel.MatchString(cluster.Name) {
		return spec, fmt.Errorf("a created VM is named <server>.<cluster> in DNS: %q and %q must be DNS labels (db-servers-hosts holds short names such as db1)", server.Name, cluster.Name)
	}
	spec.Name = name + "." + cluster.Name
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

// The host creation through the script contract (ORCHESTRATOR_INTERFACE.md section 4.2, the
// host actions): the executable (the client's, or a delivered orchestrator-<type>) creates and
// destroys the VM through its cloud's API; replication-manager keeps what every backend shares:
// the checks before, the record of the VM, and the waits of its first boot.

// The states a host action may answer beside running, stopped and paused: absent (no such VM),
// destroyed (unprovision-host destroyed it), kept (unprovision-host leaves a VM it did not
// create).
const (
	hostStateAbsent    = "absent"
	hostStateDestroyed = "destroyed"
	hostStateKept      = "kept"
)

// provisionHostThroughContract creates the VM of server with the executable's provision-host
// and waits until the guest answers on SSH, cloud-init done and its name resolving to it: the
// on-premise provisioning installs the database next. Nothing is created for a server already
// recorded in prov-db-host-vmids whose VM exists (host-status, F5), nor on an exit 3 (the
// executable creates nothing: no template, the creation off). A VM created and then failed stays
// recorded: unprovision-host destroys it.
func (cluster *Cluster) provisionHostThroughContract(o *scriptOrchestrator, server *ServerMonitor) error {
	if server == nil {
		return errors.New("no server")
	}
	if vm, ok, err := cluster.hostVM(server); err != nil {
		return err
	} else if ok {
		st, err := o.HostStatus(server)
		if err != nil || st.State != hostStateAbsent {
			cluster.logHostVM(config.LvlInfo, "%s has the VM %s/%s in prov-db-host-vmids, no VM created", server.URL, vm.Node, vm.VMID)
			return nil
		}
		cluster.logHostVM(config.LvlWarn, "the VM %s/%s of %s in prov-db-host-vmids no longer exists: its entry is removed and a VM is created", vm.Node, vm.VMID, server.URL)
		if err := cluster.recordHostVM(server, nil); err != nil {
			return err
		}
	}
	if cluster.Conf.IsVariableImmutable("prov-db-host-vmids") {
		return fmt.Errorf("no VM created for %s: prov-db-host-vmids is set in a file under /etc, repman cannot record the VM it would create", server.URL)
	}
	spec, err := cluster.hostGuestSpecFor(server)
	if err != nil {
		return fmt.Errorf("no VM created for %s: %w", server.URL, err)
	}
	host := misc.Unbracket(server.Host)
	byName := net.ParseIP(host) == nil
	if byName {
		// F5: a name already published is a host that exists, not ours to duplicate
		checks, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		addrs, err := hostResolve(checks, host)
		cancel()
		if err == nil && len(addrs) > 0 {
			return fmt.Errorf("no VM created for %s: %s already resolves to %v; name its VM in prov-db-host-vmids if it is one", server.URL, host, addrs)
		}
	}
	// one creation at a time: the clouds hand out ids, addresses and DNS records per call
	ans, err := func() (HostAnswer, error) {
		cluster.hostVMCreateMutex.Lock()
		defer cluster.hostVMCreateMutex.Unlock()
		return o.hostAction(scriptActionProvisionHost, server, true, cluster.scriptHostEnv(server, spec)...)
	}()
	if errors.Is(err, ErrOrchestratorNotSupported) {
		return nil // nothing to create
	}
	if ans.VMID != "" {
		node := ans.Node
		if node == "" {
			node = o.typ
		}
		vm := hostVMRef{Node: node, VMID: ans.VMID}
		if rerr := cluster.recordHostVM(server, &vm); rerr != nil && err == nil {
			err = rerr
		}
		if err != nil {
			return fmt.Errorf("%s: %w", hostVMKept(vm, server), err)
		}
	}
	if err != nil {
		return err
	}
	if ans.VMID == "" {
		return fmt.Errorf("orchestrator %s: provision-host of %s answered no vmid", o.name, server.URL)
	}
	address := ans.Address
	if address == "" {
		address = host
	}
	ctx, cancel := context.WithTimeout(context.Background(), cluster.hostRebootTimeout())
	defer cancel()
	keep := hostVMKept(hostVMRef{Node: ans.Node, VMID: ans.VMID}, server)
	if err := cluster.waitGuestSSH(ctx, address); err != nil {
		return fmt.Errorf("%s: %w", keep, err)
	}
	if err := cluster.waitGuestCloudInit(ctx, server, address); err != nil {
		return fmt.Errorf("%s: %w", keep, err)
	}
	if byName {
		if err := cluster.waitHostName(ctx, host, address); err != nil {
			return fmt.Errorf("%s: %w", keep, err)
		}
	}
	cluster.logHostVM(config.LvlInfo, "the VM %s of %s is up at %s (%s), cloud-init done: provisioning the database in it", ans.VMID, server.URL, host, address)
	return nil
}

// unprovisionHostThroughContract asks the executable to destroy the VM recorded for server
// (unprovision-host): it destroys only a VM it created (its tag), answering destroyed, absent
// or kept; the entry of prov-db-host-vmids goes with a destroyed or absent VM. An exit 3 keeps
// the VM and its entry.
func (cluster *Cluster) unprovisionHostThroughContract(o *scriptOrchestrator, server *ServerMonitor) error {
	vm, ok, err := cluster.hostVM(server)
	if err != nil || !ok {
		return err
	}
	ans, err := func() (HostAnswer, error) {
		cluster.hostVMCreateMutex.Lock()
		defer cluster.hostVMCreateMutex.Unlock()
		return o.hostAction(scriptActionUnprovisionHost, server, true, "REPLICATION_MANAGER_HOST_TAG="+cluster.hostVMTag(),
			"REPLICATION_MANAGER_HOST_DOMAIN="+cluster.hostNetworkDomain())
	}()
	if errors.Is(err, ErrOrchestratorNotSupported) {
		cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s is kept: orchestrator %s does not destroy it", vm.Node, vm.VMID, server.URL, o.name)
		return nil
	}
	if err != nil {
		return err
	}
	switch ans.State {
	case hostStateDestroyed, hostStateAbsent:
		cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s is %s: its entry is removed from prov-db-host-vmids", vm.Node, vm.VMID, server.URL, ans.State)
		return cluster.recordHostVM(server, nil)
	default:
		cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s is kept (%s): not created by replication-manager", vm.Node, vm.VMID, server.URL, ans.State)
		return nil
	}
}

// hostVMKept names a VM whose creation failed: it stays for the unprovisioning to destroy.
func hostVMKept(vm hostVMRef, server *ServerMonitor) string {
	return fmt.Sprintf("the VM %s/%s of %s (left for the unprovisioning to destroy)", vm.Node, vm.VMID, server.URL)
}

// hostGuestRun runs a command in the guest over SSH and answers its output; a variable for the
// tests.
var hostGuestRun = func(cluster *Cluster, host string, cmd string) (string, error) {
	outs, err := cluster.OnPremiseSSHRun(host, cmd)
	return strings.Join(outs, ""), err
}

// hostGrowScript grows the filesystem of datadir to the size of its volume, in the background
// of the guest (an SSH session is bounded by db-servers-connect-timeout): it waits for the disk
// whose /dev/disk/by-id name holds serial to show the new size, grows the filesystem online
// (xfs_growfs, resize2fs) and writes its exit code in marker, which the caller polls.
func hostGrowScript(serial string, gb int, datadir string, marker string) string {
	if len(serial) > 20 {
		serial = serial[:20] // a virtio disk's serial is cut at 20 characters
	}
	want := int64(gb) << 30
	return fmt.Sprintf(`rm -f %[4]s; nohup sh -c '
D=$(ls /dev/disk/by-id/ | grep -v part | grep -F %[1]s | head -1); DEV=$(readlink -f /dev/disk/by-id/$D)
i=0; while [ "$(blockdev --getsize64 $DEV)" -lt %[2]d ] && [ $i -lt 120 ]; do sleep 1; i=$((i+1)); done
case $(findmnt -n -o FSTYPE --target %[3]s) in xfs) xfs_growfs %[3]s ;; ext*) resize2fs $DEV ;; *) false ;; esac
echo $? > %[4]s' > /var/log/repman-grow-data.log 2>&1 &`, shellQuoteSerial(serial), want, datadir, marker)
}

// shellQuoteSerial keeps the characters a volume serial is made of, so the serial never
// carries a shell metacharacter into the guest's command.
func shellQuoteSerial(serial string) string {
	return serialUnsafe.ReplaceAllString(serial, "")
}

var serialUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// growGuestDataFilesystem grows the filesystem of the server's data directory to its volume,
// once the executable grew the volume to gb (resize-data-volume), over SSH, and waits for it
// until prov-db-host-reboot-timeout.
func (cluster *Cluster) growGuestDataFilesystem(server *ServerMonitor, serial string, gb int) error {
	datadir := cluster.databaseLayout(server).Datadir
	if datadir == "" {
		datadir = "/var/lib/mysql"
	}
	host := misc.Unbracket(server.Host)
	marker := "/run/repman-grow-data.rc"
	script := hostGrowScript(serial, gb, datadir, marker)
	cluster.logHostVM(config.LvlInfo, "growing the filesystem of %s on %s: %s", datadir, server.URL, script)
	if _, err := hostGuestRun(cluster, host, script); err != nil {
		return fmt.Errorf("the data volume of %s is %d GB, its filesystem not grown (SSH: %w): run resize2fs or xfs_growfs on %s", server.URL, gb, err, datadir)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cluster.hostRebootTimeout())
	defer cancel()
	last := "no answer yet"
	for {
		out, err := hostGuestRun(cluster, host, "cat "+marker+" 2>/dev/null || true")
		rc := strings.TrimSpace(out)
		switch {
		case err != nil:
			last = err.Error()
		case rc == "0":
			cluster.logHostVM(config.LvlInfo, "the data volume of %s is %d GB, its filesystem grown", server.URL, gb)
			return nil
		case rc != "":
			return fmt.Errorf("the data volume of %s is %d GB, its filesystem not grown (exit %s, /var/log/repman-grow-data.log in the guest)", server.URL, gb, rc)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the data volume of %s is %d GB, its filesystem not grown in time: %s", server.URL, gb, last)
		case <-time.After(hostVMPollInterval):
		}
	}
}
