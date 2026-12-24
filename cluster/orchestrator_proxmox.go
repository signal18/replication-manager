// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/proxmox"
)

// proxmoxOrchestrator is the Proxmox VE backend of the Orchestrator interface (design
// section 10.4): the on-premise backend's service operations (SSH into the guest, the
// embedded onPremiseOrchestrator, unchanged) plus the host half of its Service (KindHost), the VM under
// each database server driven through the Proxmox REST API. The VM of a server is named by
// prov-db-host-vmids (host=node/vmid); the API by proxmox-api-url and proxmox-api-token (a
// secret, never logged: F10).
type proxmoxOrchestrator struct {
	*onPremiseOrchestrator
	// contract runs the delivered orchestrator-proxmox (the VM creation, a commercial
	// implementation) through the script contract's host actions
	contract *scriptOrchestrator
}

var _ Orchestrator = (*proxmoxOrchestrator)(nil)

func newProxmoxOrchestrator(cluster *Cluster, name string) *proxmoxOrchestrator {
	o := &proxmoxOrchestrator{onPremiseOrchestrator: newOnPremiseOrchestrator(cluster, name),
		contract: newScriptOrchestrator(cluster, name, config.ConstOrchestratorProxmox)}
	// the not-supported answers name this backend, not the embedded one
	o.onPremiseOrchestrator.unsupportedOrchestrator.orch = o
	return o
}

// serviceBase: the services are the on-premise backend's (serviceOrchestrator).
func (o *proxmoxOrchestrator) serviceBase() Orchestrator { return o.onPremiseOrchestrator }

func (o *proxmoxOrchestrator) Name() string { return o.name }
func (o *proxmoxOrchestrator) Type() string { return config.ConstOrchestratorProxmox }

// Traits are the on-premise ones plus the host.
func (o *proxmoxOrchestrator) Traits() OrchestratorTraits {
	t := o.onPremiseOrchestrator.Traits()
	t.HasHost = true
	t.Delivery = orchestrators.DeliveryPackages
	return t
}

// Check tells whether the Proxmox API answers and accepts the token.
func (o *proxmoxOrchestrator) Check() error {
	client, err := o.client()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), proxmox.DefaultTimeout)
	defer cancel()
	_, err = client.Version(ctx)
	return err
}

// client is the API client of the cluster's settings; the token is read from the secrets.
func (o *proxmoxOrchestrator) client() (*proxmox.Client, error) {
	conf := o.cluster.Conf
	token := ""
	if conf.Secrets != nil {
		token = conf.GetDecryptedValue("proxmox-api-token")
	}
	return proxmox.NewClient(conf.ProxmoxAPIURL, token, conf.ProxmoxAPIInsecure, proxmox.DefaultTimeout)
}

// vm resolves the server's VM, or the error that names what is missing.
func (o *proxmoxOrchestrator) vm(server *ServerMonitor) (hostVMRef, error) {
	vm, ok, err := o.cluster.hostVM(server)
	if err != nil {
		return vm, err
	}
	if !ok {
		return vm, fmt.Errorf("server %s has no VM in prov-db-host-vmids", server.URL)
	}
	return vm, nil
}

// hostAction runs one VM action and waits for its task, until hostActionDeadline (the rolling
// host step's shared deadline, else prov-db-host-reboot-timeout from now).
// The line logged is the action and the pvesh command that reproduces it (F11), never the
// token (F10).
func (o *proxmoxOrchestrator) hostAction(server *ServerMonitor, action string, run func(context.Context, *proxmox.Client, hostVMRef) (string, error)) error {
	vm, err := o.vm(server)
	if err != nil {
		return err
	}
	client, err := o.client()
	if err != nil {
		return err
	}
	o.cluster.LogModulePrintf(o.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Proxmox: %s of the VM of %s (node %s, vmid %s): pvesh create /nodes/%s/qemu/%s/status/%s",
		action, server.URL, vm.Node, vm.VMID, vm.Node, vm.VMID, action)
	ctx, cancel := context.WithDeadline(context.Background(), o.cluster.hostActionDeadline(server))
	defer cancel()
	upid, err := run(ctx, client, vm)
	if err != nil {
		return fmt.Errorf("proxmox %s of %s/%s: %w", action, vm.Node, vm.VMID, err)
	}
	if err := client.WaitTask(ctx, vm.Node, upid, 2*time.Second); err != nil {
		return fmt.Errorf("proxmox %s of %s/%s: %w", action, vm.Node, vm.VMID, err)
	}
	o.cluster.LogModulePrintf(o.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Proxmox: %s of the VM of %s (node %s, vmid %s) done", action, server.URL, vm.Node, vm.VMID)
	return nil
}

// stopHost shuts the VM down cleanly (the API's shutdown, never its hard stop).
func (o *proxmoxOrchestrator) stopHost(server *ServerMonitor) error {
	return o.hostAction(server, "shutdown", func(ctx context.Context, c *proxmox.Client, vm hostVMRef) (string, error) {
		return c.ShutdownVM(ctx, vm.Node, vm.VMID)
	})
}

func (o *proxmoxOrchestrator) startHost(server *ServerMonitor) error {
	return o.hostAction(server, "start", func(ctx context.Context, c *proxmox.Client, vm hostVMRef) (string, error) {
		return c.StartVM(ctx, vm.Node, vm.VMID)
	})
}

// rebootHost reboots the VM; a VM found stopped is started (a reboot of a stopped VM is
// refused by the API, and the caller wants it running).
func (o *proxmoxOrchestrator) rebootHost(server *ServerMonitor) error {
	st, err := o.hostStatus(server)
	if err != nil {
		// the reboot is asked anyway: the API refuses it if the VM cannot be rebooted
		o.cluster.LogModulePrintf(o.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
			"Proxmox: status of the VM of %s before its reboot failed, asking the reboot anyway: %s", server.URL, err)
	} else if st.State == "stopped" {
		return o.startHost(server)
	}
	return o.hostAction(server, "reboot", func(ctx context.Context, c *proxmox.Client, vm hostVMRef) (string, error) {
		return c.RebootVM(ctx, vm.Node, vm.VMID)
	})
}

func (o *proxmoxOrchestrator) hostStatus(server *ServerMonitor) (HostStatus, error) {
	vm, err := o.vm(server)
	if err != nil {
		return HostStatus{State: "unknown"}, err
	}
	client, err := o.client()
	if err != nil {
		return HostStatus{Node: vm.Node, VMID: vm.VMID, State: "unknown"}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), proxmox.DefaultTimeout)
	defer cancel()
	st, err := client.VMStatus(ctx, vm.Node, vm.VMID)
	if err != nil {
		return HostStatus{Node: vm.Node, VMID: vm.VMID, State: "unknown"}, err
	}
	state := st.Status
	if st.QMPStatus == "paused" {
		state = "paused"
	}
	if state == "" {
		state = "unknown"
	}
	return HostStatus{Node: vm.Node, VMID: vm.VMID, State: state, Uptime: time.Duration(st.Uptime) * time.Second}, nil
}

// provisionHost creates the VM of a database server (prov-db-host-template) or a proxy
// (prov-proxy-host-template) that has none in prov-db-host-vmids. The creation is the delivered
// orchestrator-proxmox's (a commercial implementation, through the script contract's
// provision-host: provisionHostThroughContract), which builds the template first when it does
// not exist (prov-db-host-image-url, prov-db-host-image-checksum); nil when the kind's template is
// not set (the creation off, T14). With a template and no delivered executable, the provisioning
// stops here and says why.
func (o *proxmoxOrchestrator) provisionHost(t HostTarget) error {
	template := o.cluster.hostTemplate(t)
	if template == "" {
		return nil
	}
	if _, err := o.contract.executableFor(scriptActionProvisionHost, t.URL(), true); err != nil {
		return fmt.Errorf("no VM created for %s from %s: %w", t.URL(), hostTemplateSetting(t), err)
	}
	return o.cluster.provisionHostThroughContract(o.contract, t)
}

// hostTemplateSetting is the setting naming the template of a service's VM.
func hostTemplateSetting(t HostTarget) string {
	if t.Kind() == hostKindProxy {
		return "prov-proxy-host-template"
	}
	return "prov-db-host-template"
}

// unprovisionHost destroys the VM of a database server or a proxy through the delivered
// orchestrator-proxmox (unprovision-host), which destroys only a VM carrying the cluster's tag;
// without the executable the VM and its entry are kept.
func (o *proxmoxOrchestrator) unprovisionHost(t HostTarget) error {
	vm, ok, err := o.cluster.hostVMOf(t)
	if err != nil || !ok {
		return err
	}
	if _, err := o.contract.executableFor(scriptActionUnprovisionHost, t.URL(), true); err != nil {
		o.cluster.logHostVM(config.LvlWarn, "the VM %s/%s of %s is kept: %s", vm.Node, vm.VMID, t.URL(), err)
		return nil
	}
	return o.cluster.unprovisionHostThroughContract(o.contract, t)
}

// The host half of the proxmox backend's Service (KindHost): the VM under a database server or
// a proxy; every other description is the on-premise backend's (embedded). The power actions and
// the status act on a database server's VM, as the rolling upgrade's host step and the API use
// them.

func (o *proxmoxOrchestrator) Provision(d ServiceDescription) error {
	if d.Kind != orchestrators.KindHost {
		return o.onPremiseOrchestrator.Provision(d)
	}
	return o.provisionHost(o.cluster.serviceOf(d).host())
}

func (o *proxmoxOrchestrator) Unprovision(d ServiceDescription) error {
	if d.Kind != orchestrators.KindHost {
		return o.onPremiseOrchestrator.Unprovision(d)
	}
	return o.unprovisionHost(o.cluster.serviceOf(d).host())
}

// hostServer is the database server whose VM a power action or the status acts on; false for
// another description (the on-premise backend's) or a proxy's host (no power action there).
func (o *proxmoxOrchestrator) hostServer(d ServiceDescription) (*ServerMonitor, bool) {
	if d.Kind != orchestrators.KindHost || d.Guest != orchestrators.KindDatabase {
		return nil, false
	}
	return o.cluster.serviceOf(d).server, true
}

func (o *proxmoxOrchestrator) Start(d ServiceDescription, node string) error {
	if d.Kind != orchestrators.KindHost {
		return o.onPremiseOrchestrator.Start(d, node)
	}
	server, ok := o.hostServer(d)
	if !ok {
		return o.unsupportedOrchestrator.Start(d, node)
	}
	return o.startHost(server)
}

func (o *proxmoxOrchestrator) Stop(d ServiceDescription, node string) error {
	if d.Kind != orchestrators.KindHost {
		return o.onPremiseOrchestrator.Stop(d, node)
	}
	server, ok := o.hostServer(d)
	if !ok {
		return o.unsupportedOrchestrator.Stop(d, node)
	}
	return o.stopHost(server)
}

func (o *proxmoxOrchestrator) Restart(d ServiceDescription, node string, rid string) error {
	if d.Kind != orchestrators.KindHost {
		return o.onPremiseOrchestrator.Restart(d, node, rid)
	}
	server, ok := o.hostServer(d)
	if !ok {
		return o.unsupportedOrchestrator.Restart(d, node, rid)
	}
	return o.rebootHost(server)
}

func (o *proxmoxOrchestrator) HostStatus(d ServiceDescription) (HostStatus, error) {
	server, ok := o.hostServer(d)
	if !ok {
		return o.unsupportedOrchestrator.HostStatus(d)
	}
	return o.hostStatus(server)
}

// parseHostTemplate reads prov-db-host-template: node/vmid, the template a server's VM is
// cloned from.
func parseHostTemplate(value string) (hostVMRef, error) {
	node, vmid, ok := strings.Cut(strings.TrimSpace(value), "/")
	node, vmid = strings.TrimSpace(node), strings.TrimSpace(vmid)
	if !ok || node == "" || vmid == "" || strings.Contains(vmid, "/") {
		return hostVMRef{}, fmt.Errorf("prov-db-host-template: %q is not node/vmid", value)
	}
	for _, c := range vmid {
		if c < '0' || c > '9' {
			return hostVMRef{}, fmt.Errorf("prov-db-host-template: the vmid of %q is not a number", value)
		}
	}
	return hostVMRef{Node: node, VMID: vmid}, nil
}
