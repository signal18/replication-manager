// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators/script"
	"github.com/signal18/replication-manager/plugins/signature"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

// The seam of the script contract (plugins/orchestrators/script Orchestrator, which implements
// the Service itself over the on-premise one, its generic path): its settings, the delivered
// executable's lookup (where the back office delivers the plugins, its signature, wire and
// licence), the environment of the cluster's scripts and the type's own keys, the states of
// ERR00149, the handles of the services and hosts it acts on (they wrap *ServerMonitor, the
// proxies and HostTarget: the VM recorded for them, its creation through the contract with the
// checks and waits every backend shares, prov_host_guest.go), and the composition with the
// cluster-side part (hostSide, with the resizer that grows the data volume through the
// contract). The only file of the cluster package that imports the backend.

// HostAnswer is what an executable answers to a host action.
type HostAnswer = script.HostAnswer

// The host actions of the contract.
const (
	scriptActionProvisionHost    = script.ActionProvisionHost
	scriptActionUnprovisionHost  = script.ActionUnprovisionHost
	scriptActionHostStatus       = script.ActionHostStatus
	scriptActionHostStart        = script.ActionHostStart
	scriptActionHostStop         = script.ActionHostStop
	scriptActionHostReboot       = script.ActionHostReboot
	scriptActionResizeDataVolume = script.ActionResizeDataVolume
)

// scriptOrchestrator is the script contract composed with its cluster-side part. Its type is
// script for the client's own executable, or a delivered one's (openstack, proxmox).
type scriptOrchestrator struct {
	backendOrchestrator
	hostSide
	hostUnsupported
	cluster *Cluster
	name    string
	typ     string
	backend *script.Orchestrator
	// base is the on-premise backend of the generic path, without the client's action scripts
	// (serviceOrchestrator); its not-supported answers name this backend.
	base *onPremiseOrchestrator
}

var _ Orchestrator = (*scriptOrchestrator)(nil)

func newScriptOrchestrator(cluster *Cluster, name string, typ string) *scriptOrchestrator {
	o := &scriptOrchestrator{cluster: cluster, name: name, typ: typ, hostSide: hostSide{cluster}}
	o.hostUnsupported = hostUnsupported{&unsupportedOrchestrator{orch: o}}
	generic := cluster.onPremiseBackend(name, o.unsupportedOrchestrator)
	o.base = &onPremiseOrchestrator{backendOrchestrator: generic, hostSide: o.hostSide, hostUnsupported: o.hostUnsupported, cluster: cluster, name: name}
	o.backend = script.New(generic, script.Seam{
		Name:     name,
		Type:     typ,
		Settings: cluster.scriptSettings,
		Timeout:  cluster.scriptTimeout,
		Delivered: func(typ string) (string, error) {
			return cluster.deliveredOrchestratorExecutable(typ)
		},
		ExecEnv:    cluster.GetExecEnv,
		OwnKeysEnv: o.ownKeysEnv,
		Log: func(level string, format string, args ...interface{}) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, format, args...)
		},
		SetFailure:   cluster.setOrchestratorFailure,
		ClearFailure: cluster.clearOrchestratorFailure,
		SetRefusal: func(target, action, text string, service bool) {
			cluster.setOrchestratorRefusal(name, target, action, text, service)
		},
		ClearRefusals: func() { cluster.clearOrchestratorRefusals(name) },
		FailureText: func(action, target, exit, last string) string {
			return fmt.Sprintf(clusterError["ERR00149"], name, action, target, exit, last)
		},
		Database: func(d ServiceDescription) script.Target { return scriptDatabase{cluster.serviceOf(d).server} },
		Proxy:    func(d ServiceDescription) script.Target { return scriptProxy{cluster.serviceOf(d).proxy} },
		Host:     func(d ServiceDescription) script.HostHandle { return o.hostHandle(cluster.serviceOf(d).host()) },
	})
	o.backendOrchestrator = o.backend
	return o
}

// scriptSettings are the keys the contract reads.
func (cluster *Cluster) scriptSettings() script.Settings {
	return script.Settings{ClusterName: cluster.Name, Script: cluster.Conf.ProvOrchestratorScript, ScriptEnv: cluster.Conf.ProvOrchestratorScriptEnv}
}

// serviceBase: the generic path of an exit 3 is the on-premise backend (serviceOrchestrator).
func (o *scriptOrchestrator) serviceBase() Orchestrator { return o.base }

// DatabaseResizer is the on-premise resizer plus the live grow of the data volume by the
// executable (resize-data-volume).
func (o *scriptOrchestrator) DatabaseResizer() (ResourceResizer, error) {
	return contractResizer{scriptResizer{o.cluster}, o}, nil
}

// hostActionOn runs a host action of the contract on a database server (kind database) or a
// proxy (kind proxy) and reads its answer.
func (o *scriptOrchestrator) hostActionOn(action string, t HostTarget, long bool, env ...string) (HostAnswer, error) {
	return o.backend.HostAction(action, o.cluster.describeHostIdentity(t), long, env...)
}

// hostAction runs a host action of the contract on a database server and reads its answer.
func (o *scriptOrchestrator) hostAction(action string, server *ServerMonitor, long bool, env ...string) (HostAnswer, error) {
	return o.hostActionOn(action, DatabaseHost(server), long, env...)
}

// ownKeysEnv exports the settings only this type carries (the Proxmox or OpenStack API and
// credentials) as REPLICATION_MANAGER_<KEY>: a secret from the cluster's secret cache, the others
// from the cluster's block, or from its flat keys.
func (o *scriptOrchestrator) ownKeysEnv() []string {
	conf := o.cluster.Conf
	block := conf.OrchestratorBlock()
	flat := conf.SynthesizedOrchestratorConfig()
	var env []string
	for _, k := range config.OrchestratorOwnKeys(o.typ) {
		var v string
		if config.IsOrchestratorBlockSecret(k) && conf.Secrets != nil && conf.GetDecryptedValue(k) != "" {
			// a secret as the cluster resolved it (its credential chain: a block's, a rotated
			// value, Vault), decrypted: in the environment only (F10)
			v = conf.GetDecryptedValue(k)
		} else if block != nil {
			v = conf.OrchestratorBlockValue(block, k)
		} else {
			v = conf.OrchestratorBlockValue(&flat, k)
		}
		env = append(env, "REPLICATION_MANAGER_"+strings.ToUpper(strings.ReplaceAll(k, "-", "_"))+"="+v)
	}
	return env
}

// deliveredOrchestratorExecutableHook replaces the lookup in the tests.
var deliveredOrchestratorExecutableHook func(cluster *Cluster, typ string) (string, error)

// deliveredOrchestratorExecutable is the delivered executable of a commercial orchestrator type
// (orchestrator-openstack, orchestrator-proxmox): found where the back office delivers the
// plugins (<WorkingDir>/plugins, then beside this binary), its signature checked, its contract
// version this replication-manager's (pluginsig.OrchestratorWireVersion), and started only with a
// licence of this instance (T34), as the commercial replication plugins. An executable of another
// wire is refused even where no public key is configured to verify signatures (its trailer read,
// not verified): it would not know what this contract sends, a proxy's VM at wire 2 among it.
func (cluster *Cluster) deliveredOrchestratorExecutable(typ string) (string, error) {
	if deliveredOrchestratorExecutableHook != nil {
		return deliveredOrchestratorExecutableHook(cluster, typ)
	}
	name := pluginsig.OrchestratorBinaryPrefix + typ
	bin := ""
	for _, d := range cluster.replPluginDirs() {
		p := filepath.Join(d, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			bin = p
			break
		}
	}
	if bin == "" {
		return "", script.ExecutableMissing{Msg: fmt.Sprintf("%s is a commercial orchestrator, not installed on this replication-manager: the back office delivers it with a Cloud18 licence of this instance", name)}
	}
	if meta, signed, err := pluginsig.ReadMeta(bin); err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	} else if signed && (meta.Family != pluginsig.FamilyOrchestrator || meta.Wire != pluginsig.OrchestratorWireVersion) {
		return "", fmt.Errorf("%s: %w: built for %s wire %d, this replication-manager speaks %s wire %d: the back office delivers the build of this release", name,
			pluginsig.ErrWrongWire, meta.Family, meta.Wire, pluginsig.FamilyOrchestrator, pluginsig.OrchestratorWireVersion)
	}
	if err := cluster.verifyPluginBinary(bin); err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	if err := config.CommercialPluginsLicensed(time.Now()); err != nil {
		return "", fmt.Errorf("commercial orchestrator %s not started: %w", name, err)
	}
	return bin, nil
}

// setOrchestratorFailure records the failure of action on target: ERR00149 stays open, at the
// server's level for a service, the cluster's otherwise, until the same action succeeds on it
// (CheckOrchestratorFailures, per tick).
func (cluster *Cluster) setOrchestratorFailure(target, action, text string, service bool) {
	cluster.storeOrchestratorFailure(target+"@"+action, target, text, service)
}

// orchestratorRefusalKey prefixes the entries of orchestratorFailures that record a refused
// executable (setOrchestratorRefusal), followed by the orchestrator's name.
const orchestratorRefusalKey = "refused:"

// setOrchestratorRefusal records that the executable of orchestrator was refused for action on
// target: ERR00149, as a failure, until the executable is no longer refused
// (clearOrchestratorRefusals), whatever action then runs.
func (cluster *Cluster) setOrchestratorRefusal(orchestrator, target, action, text string, service bool) {
	cluster.storeOrchestratorFailure(orchestratorRefusalKey+orchestrator+":"+target+"@"+action, target, text, service)
}

// clearOrchestratorRefusals: the executable of orchestrator is accepted, or gone: each of its
// refusals closes at the next tick.
func (cluster *Cluster) clearOrchestratorRefusals(orchestrator string) {
	prefix := orchestratorRefusalKey + orchestrator + ":"
	cluster.orchestratorFailures.Range(func(k, _ interface{}) bool {
		if strings.HasPrefix(k.(string), prefix) {
			cluster.orchestratorFailures.Delete(k)
		}
		return true
	})
}

func (cluster *Cluster) storeOrchestratorFailure(key, target, text string, service bool) {
	url := ""
	if service {
		url = target
	}
	cluster.orchestratorFailures.Store(key, state.State{ErrType: config.LvlErr, ErrKey: "ERR00149", ErrDesc: text, ErrFrom: "PROV", ServerUrl: url})
	cluster.CheckOrchestratorFailures()
}

// clearOrchestratorFailure: action succeeded on target, its ERR00149 closes at the next tick.
func (cluster *Cluster) clearOrchestratorFailure(target, action string) {
	cluster.orchestratorFailures.Delete(target + "@" + action)
}

// CheckOrchestratorFailures opens ERR00149 for each orchestrator action that failed and has not
// succeeded since. The entries are one per target and action: bounded by the cluster's services.
func (cluster *Cluster) CheckOrchestratorFailures() {
	if strings.Contains(cluster.Conf.MonitorIgnoreErrors, "ERR00149") {
		return
	}
	cluster.orchestratorFailures.Range(func(k, v interface{}) bool {
		cluster.StateMachine.AddState("ERR00149@"+k.(string), v.(state.State))
		return true
	})
}

// The handles: a service as the contract acts on it.

// scriptDatabase is a database server.
type scriptDatabase struct{ server *ServerMonitor }

func (h scriptDatabase) Kind() string { return "database" }
func (h scriptDatabase) Host() string { return h.server.Host }
func (h scriptDatabase) Port() string { return h.server.Port }
func (h scriptDatabase) URL() string  { return h.server.URL }
func (h scriptDatabase) Env() []string {
	s := h.server
	return []string{
		"REPLICATION_MANAGER_SERVER_NAME=" + s.Name,
		"REPLICATION_MANAGER_SERVER_ID=" + s.Id,
		"REPLICATION_MANAGER_DB_USER=" + s.User,
		"REPLICATION_MANAGER_DB_PASSWORD=" + s.Pass,
	}
}

// Stdin is the server's JSON as the API serves it (the password fields are json:"-": absent, F10).
func (h scriptDatabase) Stdin() []byte { return scriptJSON(h.server) }

// scriptProxy is a proxy.
type scriptProxy struct{ prx DatabaseProxy }

func (h scriptProxy) Kind() string { return "proxy" }
func (h scriptProxy) Host() string { return h.prx.GetHost() }
func (h scriptProxy) Port() string { return h.prx.GetPort() }
func (h scriptProxy) URL() string  { return h.prx.GetURL() }
func (h scriptProxy) Env() []string {
	p := h.prx
	return []string{
		"REPLICATION_MANAGER_SERVER_NAME=" + p.GetName(),
		"REPLICATION_MANAGER_SERVER_ID=" + p.GetId(),
		"REPLICATION_MANAGER_PROXY_USER=" + p.GetUser(),
		"REPLICATION_MANAGER_PROXY_PASSWORD=" + p.GetPass(),
	}
}
func (h scriptProxy) Stdin() []byte { return scriptJSON(h.prx) }

func scriptJSON(v interface{}) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// scriptHost is the host (VM) under a database server or a proxy.
type scriptHost struct {
	script.Target
	o *scriptOrchestrator
	t HostTarget
}

// hostHandle is the host of t: its guest's target, a database server's or a proxy's.
func (o *scriptOrchestrator) hostHandle(t HostTarget) script.HostHandle {
	if t.Kind() == hostKindProxy {
		return scriptHost{scriptProxy{t.Proxy}, o, t}
	}
	return scriptHost{scriptDatabase{t.Server}, o, t}
}

func (h scriptHost) VM() (string, string, bool) {
	vm, ok, err := h.o.cluster.hostVMOf(h.t)
	if err != nil || !ok {
		return "", "", false
	}
	return vm.Node, vm.VMID, true
}
func (h scriptHost) Template() string        { return h.o.cluster.hostTemplate(h.t) }
func (h scriptHost) TemplateSetting() string { return hostTemplateSetting(h.t) }
func (h scriptHost) ProvisionHost() error    { return h.o.cluster.provisionHostThroughContract(h.o, h.t) }
func (h scriptHost) UnprovisionHost() error {
	return h.o.cluster.unprovisionHostThroughContract(h.o, h.t)
}

// hostTemplateSetting is the setting naming the template of a service's VM.
func hostTemplateSetting(t HostTarget) string {
	if t.Kind() == hostKindProxy {
		return "prov-proxy-host-template"
	}
	return "prov-db-host-template"
}

// hostServicePorts are the TCP ports the service of a host listens on, for a backend that opens
// them in the VM's firewall (a security group): a database server's port; a proxy's port (its
// admin or API port, the one replication-manager drives it on) and its write, read and read-write
// ports, each once, in that order.
func hostServicePorts(t HostTarget) []string {
	if t.Proxy == nil {
		return []string{t.Port()}
	}
	ports := []string{t.Proxy.GetPort()}
	for _, p := range []int{t.Proxy.GetWritePort(), t.Proxy.GetReadPort(), t.Proxy.GetReadWritePort()} {
		if p > 0 && !slices.Contains(ports, strconv.Itoa(p)) {
			ports = append(ports, strconv.Itoa(p))
		}
	}
	return ports
}

// scriptHostEnv is the guest the executable creates for a database server or a proxy: its name,
// size, access, the tag that marks it repman's, its DNS domain, the template to clone and the
// image a missing template is built from (its SHA-512 with it), its data volume (type,
// filesystem, mount point: a cloud whose guest formats it at the first boot; the proxy's data
// directory for a proxy), and the TCP ports its service listens on (hostServicePorts).
func (cluster *Cluster) scriptHostEnv(t HostTarget, spec hostGuestSpec) []string {
	var datadir string
	if t.Kind() == hostKindProxy {
		datadir = cluster.proxyLayout(t.Proxy).Datadir
	} else {
		datadir = cluster.databaseLayout(t.Server).Datadir
		if datadir == "" {
			datadir = "/var/lib/mysql"
		}
	}
	return []string{
		"REPLICATION_MANAGER_HOST_NAME=" + spec.Name,
		"REPLICATION_MANAGER_HOST_CORES=" + strconv.Itoa(spec.Cores),
		"REPLICATION_MANAGER_HOST_MEMORY_MB=" + strconv.Itoa(spec.MemoryMB),
		"REPLICATION_MANAGER_HOST_DISK_GB=" + strconv.Itoa(spec.DiskGB),
		"REPLICATION_MANAGER_HOST_DATA_VOLUME_TYPE=" + cluster.Conf.ProvVolumeData,
		"REPLICATION_MANAGER_HOST_USER=" + spec.User,
		"REPLICATION_MANAGER_HOST_PUBLIC_KEY=" + spec.PublicKey,
		"REPLICATION_MANAGER_HOST_TAG=" + cluster.hostVMTag(),
		"REPLICATION_MANAGER_HOST_DOMAIN=" + cluster.hostNetworkDomainOf(t),
		"REPLICATION_MANAGER_HOST_TEMPLATE=" + cluster.hostTemplate(t),
		"REPLICATION_MANAGER_HOST_IMAGE_URL=" + strings.TrimSpace(cluster.Conf.ProvDbHostImageURL),
		"REPLICATION_MANAGER_HOST_IMAGE_CHECKSUM=" + strings.ToLower(strings.TrimSpace(cluster.Conf.ProvDbHostImageChecksum)),
		"REPLICATION_MANAGER_HOST_NETWORK=" + cluster.Conf.ProvNetCNICluster,
		"REPLICATION_MANAGER_HOST_ADDRESS=" + misc.Unbracket(t.Host()),
		"REPLICATION_MANAGER_HOST_DATA_FS=" + cluster.Conf.ProvDiskFS,
		"REPLICATION_MANAGER_HOST_DATA_DIR=" + datadir,
		"REPLICATION_MANAGER_HOST_SSH_PORT=" + strconv.Itoa(cluster.Conf.OnPremiseSSHPort),
		"REPLICATION_MANAGER_HOST_PORTS=" + strings.Join(hostServicePorts(t), ","),
	}
}

// contractResizer resizes like the on-premise backend (the client change script, else a
// restart: scriptResizer) and grows the data volume live through the executable's
// resize-data-volume, then the filesystem in the guest over SSH. An exit 3, or a server without
// a recorded VM, keeps the on-premise path.
type contractResizer struct {
	scriptResizer
	o *scriptOrchestrator
}

func (r contractResizer) ResizeDisk(server *ServerMonitor, gb int) (bool, error) {
	cluster := r.cluster
	vm, ok, err := cluster.hostVM(server)
	if err != nil {
		return false, err
	}
	if !ok {
		return r.scriptResizer.ResizeDisk(server, gb)
	}
	ans, err := r.o.hostAction(scriptActionResizeDataVolume, server, true, "REPLICATION_MANAGER_DISK_SIZE_GB="+strconv.Itoa(gb))
	if errors.Is(err, ErrOrchestratorNotSupported) {
		return r.scriptResizer.ResizeDisk(server, gb)
	}
	if err != nil {
		// the volume and its data unchanged: applyDiskResize keeps it as WARN0226
		return false, err
	}
	switch {
	case ans.DataVolumeSizeGB > gb:
		// never a shrink: the declaration moved, the volume and its data did not (WARN0221)
		cluster.logHostVM(config.LvlWarn, "the data volume of %s (VM %s/%s) stays at %d GB: a volume never shrinks (prov-db-disk-size %d GB)", server.URL, vm.Node, vm.VMID, ans.DataVolumeSizeGB, gb)
		server.DiskQuotaAbove = &DiskQuotaAbove{DeclaredGB: gb, VolumeBytes: int64(ans.DataVolumeSizeGB) << 30, Since: time.Now()}
		return false, nil
	case ans.DataVolumeSizeGB < gb:
		return false, fmt.Errorf("orchestrator %s: resize-data-volume of %s answered %d GB, %d GB asked", r.o.name, server.URL, ans.DataVolumeSizeGB, gb)
	case ans.State == "unchanged":
		server.DiskQuotaAbove = nil
		return true, nil
	}
	if ans.DataVolumeSerial == "" {
		return false, fmt.Errorf("orchestrator %s: resize-data-volume of %s answered no dataVolumeSerial: the filesystem cannot be grown", r.o.name, server.URL)
	}
	if err := cluster.growGuestDataFilesystem(server, ans.DataVolumeSerial, gb); err != nil {
		return false, err
	}
	server.DiskQuotaAbove = nil
	return true, nil
}
