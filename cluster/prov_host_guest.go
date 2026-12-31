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

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/moduleset"
	"github.com/signal18/replication-manager/utils/version"
	"golang.org/x/crypto/ssh"
)

// What the backends that create the VM under a database server or a proxy share (proxmox,
// design section 10.6; openstack, section 10.7): the record of the VM in prov-db-host-vmids, the
// ownership tag, the DNS domain of the services, the guest's SSH key and user, the waits of a
// first boot (SSH, cloud-init, the name) and the packages the on-premise bootstrap needs. Each
// backend keeps its own API calls.

// HostTarget is the service whose host (its VM) a backend creates or destroys: a database
// server or a proxy. One implementation for both kinds (T7): what differs is the template, the
// size of the VM and the packages its service needs.
type HostTarget struct {
	Server *ServerMonitor // the database server, nil for a proxy
	Proxy  DatabaseProxy  // the proxy, nil for a database server
}

// DatabaseHost is the host of a database server.
func DatabaseHost(server *ServerMonitor) HostTarget { return HostTarget{Server: server} }

// ProxyHost is the host of a proxy.
func ProxyHost(prx DatabaseProxy) HostTarget { return HostTarget{Proxy: prx} }

// proxyGetsHost tells whether a proxy's provisioning creates its VM, on a backend that creates
// hosts: the proxies the on-premise path installs over SSH, ProxySQL and HAProxy (their bootstraps
// under static/configurator/onpremise write the generated configuration; the service's package is
// the VM's, guestPackagesScript). Not an HAProxy in haproxy-mode = standby: it runs on the
// monitor's own host (proxyRunsOnMonitor), never on a VM of its own. The others (MaxScale, the
// sharding proxy, Spider, the embedded proxy) have no on-premise installation: a VM would stay
// empty. A bootstrap must exist for every type this answers true (TestProxyHostBootstraps).
func proxyGetsHost(prx DatabaseProxy) bool {
	h, ok := prx.(OwnHostProxy)
	return ok && h.OwnHost()
}

// The kinds of the script contract a host belongs to.
const (
	hostKindDatabase = "database"
	hostKindProxy    = "proxy"
)

// Kind is the contract's kind of the service: database or proxy.
func (t HostTarget) Kind() string {
	if t.Server == nil && t.Proxy != nil {
		return hostKindProxy
	}
	return hostKindDatabase
}

func (t HostTarget) valid() bool { return t.Server != nil || t.Proxy != nil }

// URL is the service's host:port, the key of its entry in prov-db-host-vmids.
func (t HostTarget) URL() string {
	if t.Server != nil {
		return t.Server.URL
	}
	if t.Proxy != nil {
		return t.Proxy.GetURL()
	}
	return ""
}

// Host is the service's host, its brackets kept (an IPv6 address).
func (t HostTarget) Host() string {
	if t.Server != nil {
		return t.Server.Host
	}
	if t.Proxy != nil {
		return t.Proxy.GetHost()
	}
	return ""
}

// Port is the service's port.
func (t HostTarget) Port() string {
	if t.Server != nil {
		return t.Server.Port
	}
	if t.Proxy != nil {
		return t.Proxy.GetPort()
	}
	return ""
}

// Name is the service's short name: db1, prx1.
func (t HostTarget) Name() string {
	if t.Server != nil {
		return t.Server.Name
	}
	if t.Proxy != nil {
		return t.Proxy.GetName()
	}
	return ""
}

// hostTemplate is the template the VM of a service is created from: prov-db-host-template for
// a database server, prov-proxy-host-template for a proxy; empty: no VM is created (T14).
func (cluster *Cluster) hostTemplate(t HostTarget) string {
	if t.Kind() == hostKindProxy {
		return strings.TrimSpace(cluster.Conf.ProvProxyHostTemplate)
	}
	return strings.TrimSpace(cluster.Conf.ProvDbHostTemplate)
}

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
	return cluster.hostVMOf(DatabaseHost(server))
}

// hostVMOf is the VM of a database server or a proxy in prov-db-host-vmids (the one list of the
// VMs repman drives, whatever service they carry), by host:port, host, then name.
func (cluster *Cluster) hostVMOf(t HostTarget) (hostVMRef, bool, error) {
	if !t.valid() {
		return hostVMRef{}, false, errors.New("no service")
	}
	vms, err := parseHostVMIDs(cluster.Conf.ProvDbHostVmids)
	if err != nil {
		return hostVMRef{}, false, err
	}
	host := misc.Unbracket(t.Host())
	keys := []string{t.URL(), host + ":" + t.Port(), t.Host(), host, t.Name()}
	if t.Kind() == hostKindProxy {
		// a proxy's VM is always recorded by repman under its host:port: never the bare host or
		// name, which a database server's entry written by the operator may use (a proxy beside
		// a database on the same host must not take the server's VM for its own)
		keys = []string{t.URL(), host + ":" + t.Port()}
	}
	for _, key := range keys {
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
	if cluster.Conf == nil {
		return ""
	}
	return cluster.hostNetworkDomainFor(cluster.Conf.ProvDbHostTemplate)
}

// hostNetworkDomainOf is the DNS suffix of a service whose VM repman creates: the database
// servers' (hostNetworkDomain), or the proxies' when prov-proxy-host-template is set.
func (cluster *Cluster) hostNetworkDomainOf(t HostTarget) string {
	if cluster.Conf == nil {
		return ""
	}
	return cluster.hostNetworkDomainFor(cluster.hostTemplate(t))
}

// hostNetworkDomainFor is .<cluster>.<prov-orchestrator-cluster> when template and prov-net-cni
// are set, "" otherwise.
func (cluster *Cluster) hostNetworkDomainFor(template string) string {
	conf := cluster.Conf
	if conf == nil || !conf.ProvNetCNI || strings.TrimSpace(template) == "" {
		return ""
	}
	zone := strings.Trim(strings.TrimSpace(conf.ProvOrchestratorCluster), ".")
	if zone == "" {
		return ""
	}
	return "." + cluster.Name + "." + zone
}

// serviceDomain is the DNS domain of the services an orchestrator runs, the proxies' and the apps'.
func (cluster *Cluster) serviceDomain() string {
	if cluster.GetOrchestrator() == config.ConstOrchestratorKubernetes {
		return k8sClusterDomain(cluster)
	}
	return cluster.Conf.ProvOrchestratorCluster
}

// proxyHostSuffix is the DNS suffix of a proxy's host with prov-net-cni, appended to its short
// name by the proxy constructors (one formula for all of them, T2). head is the parent cluster
// of a child cluster, "" otherwise; getsHost tells whether this proxy type gets a VM
// (proxyGetsHost: ProxySQL, HAProxy).
//   - On a backend that creates hosts (proxmox, openstack, script: Traits().HasHost), the domain
//     the VMs are published under, .<cluster>.<prov-orchestrator-cluster>, when the proxy gets a
//     VM (its type does, and prov-proxy-host-template is set); nothing otherwise: a proxy on a
//     host the operator provides keeps its name (it got the container orchestrators' .svc. name
//     before, which no DNS published).
//   - Otherwise the Service name of the container orchestrators, .<cluster>.svc.<domain>, the
//     Kubernetes domain falling back from "local" to "cluster.local" (k8sClusterDomain).
func (cluster *Cluster) proxyHostSuffix(head string, getsHost bool) string {
	conf := cluster.Conf
	if conf == nil || !conf.ProvNetCNI {
		return ""
	}
	if cluster.Orchestrator().Traits().HasHost {
		if !getsHost {
			return ""
		}
		return cluster.hostNetworkDomainFor(conf.ProvProxyHostTemplate)
	}
	name := cluster.Name
	if head != "" {
		name = head
	}
	return "." + name + ".svc." + cluster.serviceDomain()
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

// recordHostVM writes service=node/vmid into prov-db-host-vmids (the service's URL, host:port)
// and saves the configuration, so the host facet, the rolling upgrade and the unprovisioning
// find the VM; forget (vm empty) removes the service's entry.
func (cluster *Cluster) recordHostVM(t HostTarget, vm *hostVMRef) error {
	cluster.hostVMsMutex.Lock()
	defer cluster.hostVMsMutex.Unlock()
	if _, err := parseHostVMIDs(cluster.Conf.ProvDbHostVmids); err != nil {
		return err
	}
	// the entry repman wrote (the URL) or its host:port form, never a bare name another
	// server's entry may use
	keys := map[string]bool{t.URL(): true}
	if vm == nil {
		keys[misc.Unbracket(t.Host())+":"+t.Port()] = true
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
		pairs = append(pairs, t.URL()+"="+vm.Node+"/"+vm.VMID)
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
func (cluster *Cluster) waitGuestCloudInit(ctx context.Context, t HostTarget, address string) error {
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
			cluster.logHostVM(config.LvlWarn, "cloud-init ended with %q in the guest of %s (cloud-init status --long tells why): provisioning goes on", status, t.URL())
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

// provisionHostFirst creates the VM of a database server or a proxy before its on-premise
// provisioning, on a backend that drives the hosts (the Provision of its host, KindHost: nil when
// there is nothing to create).
func (cluster *Cluster) provisionHostFirst(t HostTarget) error {
	if !t.valid() {
		return errors.New("no service to create a host for")
	}
	orch := cluster.orchestrator(t.Server)
	if !orch.Traits().HasHost {
		return nil
	}
	if err := orch.Provision(cluster.describeHostIdentity(t)); err != nil {
		cluster.logHostVM(config.LvlErr, "%s", err)
		return err
	}
	return nil
}

// unprovisionHostAfter destroys the VM the backend created for a database server or a proxy,
// after its on-premise unprovisioning, on a backend that drives the hosts (the Unprovision of its
// host, KindHost).
func (cluster *Cluster) unprovisionHostAfter(t HostTarget) error {
	if !t.valid() {
		return errors.New("no service to destroy a host of")
	}
	orch := cluster.orchestrator(t.Server)
	if !orch.Traits().HasHost {
		return nil
	}
	if err := orch.Unprovision(cluster.describeHostIdentity(t)); err != nil {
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

// hostGuestSpecFor builds the VM of a service from the cluster's settings: its short name, its
// size (prov-db-cpu-cores, prov-db-memory, prov-db-disk-size for a database server;
// prov-proxy-cpu-cores, prov-proxy-memory, prov-proxy-disk-size for a proxy), the user of
// onpremise-ssh-credential and the public half of the on-premise SSH key. The backend checks its
// network and the service's name before.
func (cluster *Cluster) hostGuestSpecFor(t HostTarget) (hostGuestSpec, error) {
	conf := cluster.Conf
	var spec hostGuestSpec
	name := t.Name()
	if net.ParseIP(misc.Unbracket(t.Host())) != nil {
		// a server named by its address (no DNS zone: the address is the name, never published):
		// the VM gets the address as a label, 10-0-1-21
		name = hostLabel(name, 63)
	}
	if !dnsLabel.MatchString(name) || !dnsLabel.MatchString(cluster.Name) {
		return spec, fmt.Errorf("a created VM is named <service>.<cluster> in DNS: %q and %q must be DNS labels (db-servers-hosts and the proxies' hosts hold short names such as db1, prx1)", t.Name(), cluster.Name)
	}
	spec.Name = name + "." + cluster.Name
	prefix, cores, mem, disk := "prov-db", conf.ProvCores, conf.ProvMem, conf.ProvDisk
	if t.Kind() == hostKindProxy {
		prefix, cores, mem, disk = "prov-proxy", conf.ProvProxCores, conf.ProvProxMem, conf.ProvProxDisk
	}
	var err error
	spec.Cores, err = strconv.Atoi(strings.TrimSpace(cores))
	if err != nil || spec.Cores < 1 {
		return spec, fmt.Errorf("%s-cpu-cores %q is not a number of cores", prefix, cores)
	}
	spec.MemoryMB, err = config.ParseUnitMeasurementToInt("M,bytes,required", mem, true)
	if err != nil || spec.MemoryMB < 256 {
		return spec, fmt.Errorf("%s-memory %q is not a memory size of at least 256M", prefix, mem)
	}
	spec.DiskGB, err = config.ParseUnitMeasurementToInt("G,bytes,required", disk, true)
	if err != nil || spec.DiskGB < 1 {
		return spec, fmt.Errorf("%s-disk-size %q is not a disk size of at least 1G", prefix, disk)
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

// provisionHostThroughContract creates the VM of a database server or a proxy with the
// executable's provision-host and waits until the guest answers on SSH, cloud-init done and its
// name resolving to it; then it installs in the new guest what the on-premise bootstrap of its
// service needs and the template may lack (prepareCreatedGuest): the on-premise provisioning
// installs the service next. Nothing is created for a service already recorded in
// prov-db-host-vmids whose VM exists (host-status, F5), nor on an exit 3 (the executable creates
// nothing: no template, the creation off). A VM created and then failed stays recorded:
// unprovision-host destroys it.
func (cluster *Cluster) provisionHostThroughContract(o *scriptOrchestrator, t HostTarget) error {
	if !t.valid() {
		return errors.New("no service")
	}
	url := t.URL()
	if vm, ok, err := cluster.hostVMOf(t); err != nil {
		return err
	} else if ok {
		st, err := o.hostActionOn(scriptActionHostStatus, t, false)
		if err != nil || st.State != hostStateAbsent {
			cluster.logHostVM(config.LvlInfo, "%s has the VM %s/%s in prov-db-host-vmids, no VM created", url, vm.Node, vm.VMID)
			return nil
		}
		cluster.logHostVM(config.LvlWarn, "the VM %s/%s of %s in prov-db-host-vmids no longer exists: its entry is removed and a VM is created", vm.Node, vm.VMID, url)
		if err := cluster.recordHostVM(t, nil); err != nil {
			return err
		}
	}
	if cluster.Conf.IsVariableImmutable("prov-db-host-vmids") {
		return fmt.Errorf("no VM created for %s: prov-db-host-vmids is set in a file under /etc, repman cannot record the VM it would create", url)
	}
	spec, err := cluster.hostGuestSpecFor(t)
	if err != nil {
		return fmt.Errorf("no VM created for %s: %w", url, err)
	}
	host := misc.Unbracket(t.Host())
	byName := net.ParseIP(host) == nil
	if byName {
		// F5: a name already published is a host that exists, not ours to duplicate
		checks, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		addrs, err := hostResolve(checks, host)
		cancel()
		if err == nil && len(addrs) > 0 {
			return fmt.Errorf("no VM created for %s: %s already resolves to %v; name its VM in prov-db-host-vmids if it is one", url, host, addrs)
		}
	}
	// one creation at a time: the clouds hand out ids, addresses and DNS records per call
	ans, err := func() (HostAnswer, error) {
		cluster.hostVMCreateMutex.Lock()
		defer cluster.hostVMCreateMutex.Unlock()
		return o.hostActionOn(scriptActionProvisionHost, t, true, cluster.scriptHostEnv(t, spec)...)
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
		if rerr := cluster.recordHostVM(t, &vm); rerr != nil && err == nil {
			err = rerr
		}
		if err != nil {
			return fmt.Errorf("%s: %w", hostVMKept(vm, url), err)
		}
	}
	if err != nil {
		return err
	}
	if ans.VMID == "" {
		return fmt.Errorf("orchestrator %s: provision-host of %s answered no vmid", o.name, url)
	}
	address := ans.Address
	if address == "" {
		address = host
	}
	ctx, cancel := context.WithTimeout(context.Background(), cluster.hostRebootTimeout())
	defer cancel()
	keep := hostVMKept(hostVMRef{Node: ans.Node, VMID: ans.VMID}, url)
	if err := cluster.waitGuestSSH(ctx, address); err != nil {
		return fmt.Errorf("%s: %w", keep, err)
	}
	if err := cluster.waitGuestCloudInit(ctx, t, address); err != nil {
		return fmt.Errorf("%s: %w", keep, err)
	}
	if byName {
		if err := cluster.waitHostName(ctx, host, address); err != nil {
			return fmt.Errorf("%s: %w", keep, err)
		}
	}
	if err := cluster.prepareCreatedGuest(ctx, t, address); err != nil {
		return fmt.Errorf("%s: %w", keep, err)
	}
	cluster.logHostVM(config.LvlInfo, "the VM %s of %s is up at %s (%s), cloud-init done: provisioning the %s in it", ans.VMID, url, host, address, t.Kind())
	return nil
}

// unprovisionHostThroughContract asks the executable to destroy the VM recorded for a database
// server or a proxy (unprovision-host): it destroys only a VM it created (its tag), answering
// destroyed, absent or kept; the entry of prov-db-host-vmids goes with a destroyed or absent VM.
// An exit 3 keeps the VM and its entry.
func (cluster *Cluster) unprovisionHostThroughContract(o *scriptOrchestrator, t HostTarget) error {
	vm, ok, err := cluster.hostVMOf(t)
	if err != nil || !ok {
		return err
	}
	url := t.URL()
	ans, err := func() (HostAnswer, error) {
		cluster.hostVMCreateMutex.Lock()
		defer cluster.hostVMCreateMutex.Unlock()
		return o.hostActionOn(scriptActionUnprovisionHost, t, true, "REPLICATION_MANAGER_HOST_TAG="+cluster.hostVMTag(),
			"REPLICATION_MANAGER_HOST_DOMAIN="+cluster.hostNetworkDomainOf(t))
	}()
	if errors.Is(err, ErrOrchestratorNotSupported) {
		// an exit 3, or no executable it may run (missing, or refused: ERR00149 then says why)
		cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s is kept: orchestrator %s does not destroy it (%s)", vm.Node, vm.VMID, url, o.name, err)
		return nil
	}
	if err != nil {
		return err
	}
	switch ans.State {
	case hostStateDestroyed, hostStateAbsent:
		cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s is %s: its entry is removed from prov-db-host-vmids", vm.Node, vm.VMID, url, ans.State)
		return cluster.recordHostVM(t, nil)
	default:
		cluster.logHostVM(config.LvlInfo, "the VM %s/%s of %s is kept (%s): not created by replication-manager", vm.Node, vm.VMID, url, ans.State)
		return nil
	}
}

// hostVMKept names a VM whose creation failed: it stays for the unprovisioning to destroy.
func hostVMKept(vm hostVMRef, url string) string {
	return fmt.Sprintf("the VM %s/%s of %s (left for the unprovisioning to destroy)", vm.Node, vm.VMID, url)
}

// proxysqlAptRepository is the ProxySQL apt repository a created proxy VM gets ProxySQL from
// when its template lacks it (ProxySQL is not in the Debian archive): the 2.7 series, the
// latest series published for Debian 12 when this was written. Its packages are signed with the
// key beside it, checked by apt.
const (
	proxysqlAptRepository = "https://repo.proxysql.com/ProxySQL/proxysql-2.7.x"
	proxysqlAptKey        = "https://repo.proxysql.com/ProxySQL/repo_pub_key.gpg"
)

// guestPackagesScript is the shell script that installs, in a guest repman created, what the
// on-premise bootstrap of the service needs and a template made from a plain cloud image lacks.
// Its first lines and the package manager part are replication-manager's (wget, with which the
// bootstrap is downloaded; apt-get or dnf; the ProxySQL repository, ProxySQL being in no
// distribution's archive); the product part is the product's install script of the moduleset
// tree (init/host/<product>/install, guestInstallFragment): what the product needs (mariadb-server
// for a database server, with the distribution's my.cnf removed and the allocator library of
// jemalloc; proxysql; haproxy), and after_install, which enables the product's unit so that it
// starts again at each boot of the guest. Only what is missing is installed: a template that has
// them (made by hand, as documented) costs nothing. It writes its exit code in marker (the caller
// polls it: an SSH session is bounded by db-servers-connect-timeout, an installation is not).
func guestPackagesScript(fragment string, jemalloc string, marker string) string {
	return fmt.Sprintf(`rm -f %[1]s; nohup sh -c '(
set -e
export DEBIAN_FRONTEND=noninteractive
need=""; fresh_db=""; proxysql_repo=""
jemalloc="%[5]s"
command -v wget >/dev/null 2>&1 || need="$need wget"
%[2]s
if [ -n "$need" ]; then
  echo "installing:$need"
  if command -v apt-get >/dev/null 2>&1; then
    apt-get update -q
    if [ -n "$proxysql_repo" ]; then
      command -v wget >/dev/null 2>&1 || apt-get install -y -q wget
      wget -q -O /usr/share/keyrings/proxysql.gpg %[3]s
      echo "deb [signed-by=/usr/share/keyrings/proxysql.gpg] %[4]s/$(. /etc/os-release; echo $VERSION_CODENAME)/ ./" > /etc/apt/sources.list.d/proxysql.list
      apt-get update -q
    fi
    apt-get install -y -q $need
  elif command -v dnf >/dev/null 2>&1 && [ -z "$proxysql_repo" ]; then
    dnf install -y $need
  else
    echo "cannot install$need: no apt-get (or dnf, without proxysql) in the guest; put them in the template" >&2; exit 1
  fi
fi
after_install
); echo $? > %[1]s' > /var/log/repman-guest-packages.log 2>&1 &`, marker, strings.TrimRight(fragment, "\n"), proxysqlAptKey, proxysqlAptRepository, jemalloc)
}

// shellWord: a value put between double quotes of a script holds only these characters.
var shellWord = regexp.MustCompile(`^[A-Za-z0-9._/+-]*$`)

// guestInstallFragment is the product part of the guest installation of t (the install script of
// the overlay, configurator.HostScript: <product>/<deb|rpm>/bootstrap/<arch>/install for a
// database server, the OS family of the database tags, OS packages whatever the package tag;
// proxy/<haproxy|proxysql/default>/bootstrap/<arch>/install for a proxy), for the guest's
// architecture arch (uname -m), its #! line and its comments left out, and the allocator preload it
// installs the library of (a database server's, when it is a plain library name or path).
func (cluster *Cluster) guestInstallFragment(t HostTarget, arch string) (string, string, error) {
	jemalloc := ""
	var top, dir string
	var product configurator.Product
	if t.Proxy != nil {
		product = configurator.Product(t.Proxy.GetType())
		top, dir = "proxy", moduleset.ProxyBootstrapDir(string(product))
	} else {
		var v *version.Version
		if t.Server != nil {
			v = t.Server.configVersion()
		}
		product = cluster.Configurator.DBProduct(v)
		top, dir = string(product), "deb"
		if cluster.Configurator.HostDelivery(product, orchestrators.DeliveryPackages).OsFamily == configurator.OsFamilyRedhat {
			dir = "rpm"
		}
		if preload, _ := cluster.GetDBAllocatorEnv(); shellWord.MatchString(preload) {
			jemalloc = preload
		}
	}
	if dir == "" {
		return "", "", fmt.Errorf("%w: no install script of %s", configurator.ErrNotDelivered, product)
	}
	data, err := configurator.HostScript(top, dir, arch, "install")
	if err != nil {
		return "", "", fmt.Errorf("no install script of %s: %w", product, err)
	}
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "#") {
			lines = append(lines, l)
		}
	}
	fragment := strings.Join(lines, "\n")
	if strings.Contains(fragment, "'") {
		return "", "", fmt.Errorf("the install script of %s holds a single quote", product)
	}
	return fragment, jemalloc, nil
}

// prepareCreatedGuest installs in the guest of a VM repman just created what the on-premise
// bootstrap of its service needs (guestPackagesScript), over SSH, until ctx ends (the
// prov-db-host-reboot-timeout of the creation). The command is logged (F11); it carries no
// secret.
func (cluster *Cluster) prepareCreatedGuest(ctx context.Context, t HostTarget, address string) error {
	out, err := hostGuestRun(cluster, address, "uname -m")
	arch := strings.TrimSpace(out)
	if err != nil || arch == "" || strings.ContainsAny(arch, "/. \n") {
		return fmt.Errorf("the packages of %s not installed: the architecture of the guest not read (uname -m: %q, %v)", t.URL(), arch, err)
	}
	fragment, jemalloc, err := cluster.guestInstallFragment(t, arch)
	if err != nil {
		return fmt.Errorf("the packages of %s not installed: %w", t.URL(), err)
	}
	marker := "/run/repman-guest-packages.rc"
	script := guestPackagesScript(fragment, jemalloc, marker)
	cluster.logHostVM(config.LvlInfo, "installing in the guest of %s what its on-premise bootstrap needs, when missing: %s", t.URL(), script)
	if _, err := hostGuestRun(cluster, address, script); err != nil {
		return fmt.Errorf("the packages of %s not installed (SSH: %w)", t.URL(), err)
	}
	rc, last := cluster.waitGuestMarker(ctx, address, marker)
	switch rc {
	case "0":
		cluster.logHostVM(config.LvlInfo, "the guest of %s has what its on-premise bootstrap needs", t.URL())
		return nil
	case "":
		return fmt.Errorf("the packages of %s not installed in time (prov-db-host-reboot-timeout): %s", t.URL(), last)
	}
	return fmt.Errorf("the packages of %s not installed (exit %s, /var/log/repman-guest-packages.log in the guest)", t.URL(), rc)
}

// waitGuestMarker polls, until ctx ends, the file marker a background script of the guest at
// host writes its exit code in; it answers that code, or "" and the last reason at the end of
// ctx.
func (cluster *Cluster) waitGuestMarker(ctx context.Context, host string, marker string) (string, string) {
	last := "no answer yet"
	for {
		out, err := hostGuestRun(cluster, host, "cat "+marker+" 2>/dev/null || true")
		rc := strings.TrimSpace(out)
		switch {
		case err != nil:
			last = err.Error()
		case rc != "":
			return rc, ""
		}
		select {
		case <-ctx.Done():
			return "", last
		case <-time.After(hostVMPollInterval):
		}
	}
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
	rc, last := cluster.waitGuestMarker(ctx, host, marker)
	switch rc {
	case "0":
		cluster.logHostVM(config.LvlInfo, "the data volume of %s is %d GB, its filesystem grown", server.URL, gb)
		return nil
	case "":
		return fmt.Errorf("the data volume of %s is %d GB, its filesystem not grown in time: %s", server.URL, gb, last)
	}
	return fmt.Errorf("the data volume of %s is %d GB, its filesystem not grown (exit %s, /var/log/repman-grow-data.log in the guest)", server.URL, gb, rc)
}
