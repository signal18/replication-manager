// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package proxmox is a minimal client of the Proxmox VE REST API (/api2/json): the calls the
// proxmox orchestrator needs to drive the virtual machine under a database server (status,
// start, shutdown, reboot, task status, nodes, version) and to create it from a template and
// destroy it (next free id, clone, configuration, disk resize, stop, delete). Authentication is an API token
// (user@realm!tokenid=secret), sent in the Authorization header and never in an error or a
// log line (F10). Every request is bounded by the client's timeout (F2).
//
// The Proxmox Backup Server client of the archive plugin (cluster/archiveplugin/plugins/pbs)
// talks to another product (PBS, its own API and ticket scheme) and is internal to that
// plugin, so it is not reused here.
package proxmox

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// DefaultTimeout bounds one API request when the caller gives none.
const DefaultTimeout = 30 * time.Second

// Client is a Proxmox VE API client.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient builds a client of the API at apiURL (https://host:8006, with or without
// /api2/json). token is user@realm!tokenid=secret. insecure accepts a certificate without
// verification (a lab with the self-signed certificate of a fresh install).
func NewClient(apiURL string, token string, insecure bool, timeout time.Duration) (*Client, error) {
	apiURL = strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if apiURL == "" {
		return nil, errors.New("proxmox-api-url is empty")
	}
	u, err := url.Parse(apiURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		// the URL is not a secret, but the parse error is enough: no echo of the value
		return nil, errors.New("proxmox-api-url is not a URL (https://host:8006)")
	}
	if !strings.HasSuffix(apiURL, "/api2/json") {
		apiURL += "/api2/json"
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("proxmox-api-token is empty")
	}
	if !strings.Contains(token, "!") || !strings.Contains(token, "=") {
		return nil, errors.New("proxmox-api-token must be user@realm!tokenid=secret")
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // #nosec G402 -- proxmox-api-insecure, a lab only
	}
	return &Client{
		baseURL: apiURL,
		token:   token,
		http:    &http.Client{Timeout: timeout, Transport: transport},
	}, nil
}

// VMStatus is what /nodes/{node}/qemu/{vmid}/status/current answers.
type VMStatus struct {
	Status    string `json:"status"`    // running, stopped
	QMPStatus string `json:"qmpstatus"` // running, paused, stopped, prelaunch...
	Uptime    int64  `json:"uptime"`    // seconds
	Name      string `json:"name"`
}

// TaskStatus is what /nodes/{node}/tasks/{upid}/status answers.
type TaskStatus struct {
	Status     string `json:"status"`     // running, stopped
	ExitStatus string `json:"exitstatus"` // OK, or the error once stopped
}

// Done tells whether the task has ended.
func (t TaskStatus) Done() bool { return t.Status == "stopped" }

// OK tells whether the task ended without error.
func (t TaskStatus) OK() bool { return t.Done() && t.ExitStatus == "OK" }

// Node is one entry of /nodes.
type Node struct {
	Node   string  `json:"node"`
	Status string  `json:"status"` // online, offline
	CPU    float64 `json:"cpu"`
	MaxCPU int     `json:"maxcpu"`
	Mem    int64   `json:"mem"`
	MaxMem int64   `json:"maxmem"`
	Uptime int64   `json:"uptime"`
}

// APIError is an answer of the API with a status other than 2xx. Its message is the
// status and the API's own message, never the request's headers.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("proxmox API answered %d: %s", e.StatusCode, e.Message)
}

// Version answers /version: the API answers and accepts the token.
func (c *Client) Version(ctx context.Context) (string, error) {
	var out struct {
		Version string `json:"version"`
		Release string `json:"release"`
	}
	if err := c.do(ctx, http.MethodGet, "/version", &out); err != nil {
		return "", err
	}
	return out.Version, nil
}

// Nodes lists the cluster's nodes.
func (c *Client) Nodes(ctx context.Context) ([]Node, error) {
	var out []Node
	err := c.do(ctx, http.MethodGet, "/nodes", &out)
	return out, err
}

// VMStatus is the current status of a VM.
func (c *Client) VMStatus(ctx context.Context, node string, vmid string) (VMStatus, error) {
	var out VMStatus
	err := c.do(ctx, http.MethodGet, vmPath(node, vmid)+"/status/current", &out)
	return out, err
}

// StartVM starts a VM and returns the task id (UPID).
func (c *Client) StartVM(ctx context.Context, node string, vmid string) (string, error) {
	return c.task(ctx, vmPath(node, vmid)+"/status/start")
}

// ShutdownVM asks the guest to shut down (ACPI, or the guest agent) and returns the task id.
// A host action never uses the hard stop (/status/stop): the guest holds a database.
func (c *Client) ShutdownVM(ctx context.Context, node string, vmid string) (string, error) {
	return c.task(ctx, vmPath(node, vmid)+"/status/shutdown")
}

// RebootVM asks the guest to reboot (a clean shutdown, then a start) and returns the task id.
func (c *Client) RebootVM(ctx context.Context, node string, vmid string) (string, error) {
	return c.task(ctx, vmPath(node, vmid)+"/status/reboot")
}

// TaskStatus is the status of a task started on node.
func (c *Client) TaskStatus(ctx context.Context, node string, upid string) (TaskStatus, error) {
	var out TaskStatus
	err := c.do(ctx, http.MethodGet, "/nodes/"+url.PathEscape(node)+"/tasks/"+url.PathEscape(upid)+"/status", &out)
	return out, err
}

// WaitTask polls the task every interval until it ends or ctx is done. A task that ends
// with an exit status other than OK is an error.
func (c *Client) WaitTask(ctx context.Context, node string, upid string, interval time.Duration) error {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	for {
		st, err := c.TaskStatus(ctx, node, upid)
		if err == nil && st.Done() {
			if st.OK() {
				return nil
			}
			return fmt.Errorf("proxmox task %s ended: %s", upid, st.ExitStatus)
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return fmt.Errorf("proxmox task %s: %w (last error: %s)", upid, ctx.Err(), err)
			}
			return fmt.Errorf("proxmox task %s: %w", upid, ctx.Err())
		case <-time.After(interval):
		}
	}
}

// NextID is the next free VM id of the cluster (/cluster/nextid). Two callers asking at the
// same time get the same id: the caller serialises its creations.
func (c *Client) NextID(ctx context.Context) (string, error) {
	var raw json.RawMessage
	if err := c.do(ctx, http.MethodGet, "/cluster/nextid", &raw); err != nil {
		return "", err
	}
	// the API answers a string; accept a number too
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return s, nil
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil || n <= 0 {
		return "", fmt.Errorf("proxmox API /cluster/nextid: invalid id %s", string(raw))
	}
	return fmt.Sprint(n), nil
}

// VMConfig is the current configuration of a VM (/nodes/{node}/qemu/{vmid}/config), its
// values as the API gives them (strings and numbers).
func (c *Client) VMConfig(ctx context.Context, node string, vmid string) (map[string]interface{}, error) {
	out := map[string]interface{}{}
	err := c.do(ctx, http.MethodGet, vmPath(node, vmid)+"/config", &out)
	return out, err
}

// CloneVM clones the VM (a template) vmid of node into newid named name, a full clone (its own
// disks, independent of the template), on the template's node and storage, and returns the
// task id.
func (c *Client) CloneVM(ctx context.Context, node string, vmid string, newid string, name string) (string, error) {
	var upid string
	err := c.doForm(ctx, http.MethodPost, vmPath(node, vmid)+"/clone",
		url.Values{"newid": {newid}, "name": {name}, "full": {"1"}}, &upid)
	return upid, err
}

// SetVMConfig changes the configuration of a VM (PUT .../config, applied before it answers).
func (c *Client) SetVMConfig(ctx context.Context, node string, vmid string, params url.Values) error {
	return c.doForm(ctx, http.MethodPut, vmPath(node, vmid)+"/config", params, nil)
}

// ResizeDisk sets the size of a disk of a VM (size: 20G, or +5G). It returns the task id, or ""
// when the API resized before answering (the versions before 8).
func (c *Client) ResizeDisk(ctx context.Context, node string, vmid string, disk string, size string) (string, error) {
	var upid string
	err := c.doForm(ctx, http.MethodPut, vmPath(node, vmid)+"/resize", url.Values{"disk": {disk}, "size": {size}}, &upid)
	return upid, err
}

// StopVM powers the VM off at once and returns the task id. Only the destruction of a VM
// uses it, after a clean shutdown that did not end: a host action never does.
func (c *Client) StopVM(ctx context.Context, node string, vmid string) (string, error) {
	return c.task(ctx, vmPath(node, vmid)+"/status/stop")
}

// DeleteVM destroys a stopped VM and its disks (purge: also from the backup jobs and the
// replication and HA configuration) and returns the task id.
func (c *Client) DeleteVM(ctx context.Context, node string, vmid string) (string, error) {
	var upid string
	err := c.doForm(ctx, http.MethodDelete, vmPath(node, vmid),
		url.Values{"purge": {"1"}, "destroy-unreferenced-disks": {"1"}}, &upid)
	return upid, err
}

// SDNVNet is one entry of /cluster/sdn/vnets.
type SDNVNet struct {
	VNet string `json:"vnet"`
	Zone string `json:"zone"`
}

// SDNZone is one entry of /cluster/sdn/zones.
type SDNZone struct {
	Zone    string `json:"zone"`
	Type    string `json:"type"` // simple, vlan, qinq, vxlan, evpn
	IPAM    string `json:"ipam"`
	DHCP    string `json:"dhcp"` // dnsmasq, or empty
	DNS     string `json:"dns"`
	DNSZone string `json:"dnszone"`
}

// SDNSubnet is one entry of /cluster/sdn/vnets/{vnet}/subnets.
type SDNSubnet struct {
	Subnet        string `json:"subnet"`
	CIDR          string `json:"cidr"`
	Gateway       string `json:"gateway"`
	DNSZonePrefix string `json:"dnszoneprefix"`
}

// IPAMEntry is one entry of /cluster/sdn/ipams/{ipam}/status: an address the IPAM gave.
type IPAMEntry struct {
	VNet     string `json:"vnet"`
	Zone     string `json:"zone"`
	Subnet   string `json:"subnet"`
	IP       string `json:"ip"`
	MAC      string `json:"mac"`
	VMID     string `json:"vmid"`
	Hostname string `json:"hostname"`
	Gateway  int    `json:"gateway"`
}

// UnmarshalJSON accepts the vmid as a string or a number.
func (e *IPAMEntry) UnmarshalJSON(b []byte) error {
	type plain IPAMEntry
	var raw struct {
		plain
		VMID interface{} `json:"vmid"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*e = IPAMEntry(raw.plain)
	switch v := raw.VMID.(type) {
	case string:
		e.VMID = v
	case float64:
		e.VMID = fmt.Sprint(int64(v))
	}
	return nil
}

// SDNVNets lists the VNets the token may see (SDN.Audit on their path).
func (c *Client) SDNVNets(ctx context.Context) ([]SDNVNet, error) {
	var out []SDNVNet
	err := c.do(ctx, http.MethodGet, "/cluster/sdn/vnets", &out)
	return out, err
}

// SDNZones lists the SDN zones the token may see.
func (c *Client) SDNZones(ctx context.Context) ([]SDNZone, error) {
	var out []SDNZone
	err := c.do(ctx, http.MethodGet, "/cluster/sdn/zones", &out)
	return out, err
}

// SDNSubnets lists the subnets of a VNet.
func (c *Client) SDNSubnets(ctx context.Context, vnet string) ([]SDNSubnet, error) {
	var out []SDNSubnet
	err := c.do(ctx, http.MethodGet, "/cluster/sdn/vnets/"+url.PathEscape(vnet)+"/subnets", &out)
	return out, err
}

// IPAMStatus lists the addresses an IPAM gave (the entries of the VNets the token may see).
func (c *Client) IPAMStatus(ctx context.Context, ipam string) ([]IPAMEntry, error) {
	var out []IPAMEntry
	err := c.do(ctx, http.MethodGet, "/cluster/sdn/ipams/"+url.PathEscape(ipam)+"/status", &out)
	return out, err
}

func vmPath(node, vmid string) string {
	return "/nodes/" + url.PathEscape(node) + "/qemu/" + url.PathEscape(vmid)
}

// task posts an action that answers a task id.
func (c *Client) task(ctx context.Context, path string) (string, error) {
	var upid string
	if err := c.do(ctx, http.MethodPost, path, &upid); err != nil {
		return "", err
	}
	return upid, nil
}

// do sends one request without parameters and decodes the "data" member of the answer into out.
func (c *Client) do(ctx context.Context, method, path string, out interface{}) error {
	return c.doForm(ctx, method, path, nil, out)
}

// doForm sends one request with its parameters (a form body for POST and PUT, the query
// string otherwise) and decodes the "data" member of the answer into out.
func (c *Client) doForm(ctx context.Context, method, path string, params url.Values, out interface{}) error {
	var body io.Reader
	target := c.baseURL + path
	if len(params) > 0 {
		if method == http.MethodPost || method == http.MethodPut {
			body = strings.NewReader(params.Encode())
		} else {
			target += "?" + params.Encode()
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Authorization", "PVEAPIToken="+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		// *url.Error names the method and the URL, never the headers
		return err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(resp.Status)
		var e struct {
			Message string            `json:"message"`
			Errors  map[string]string `json:"errors"`
		}
		if json.Unmarshal(respBody, &e) == nil {
			if e.Message != "" {
				msg = strings.TrimSpace(e.Message)
			}
			// the parameter errors of a 400 (the parameter's name and what is wrong with it)
			keys := make([]string, 0, len(e.Errors))
			for k := range e.Errors {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				msg += "; " + k + ": " + strings.TrimSpace(e.Errors[k])
			}
		}
		return &APIError{StatusCode: resp.StatusCode, Message: msg}
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		return fmt.Errorf("proxmox API %s %s: invalid answer: %w", method, path, err)
	}
	if out == nil || len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("proxmox API %s %s: invalid data: %w", method, path, err)
	}
	return nil
}
