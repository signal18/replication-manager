package opensvc

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	clientv3 "github.com/opensvc/om3/v3/core/client"
	apiv3 "github.com/opensvc/om3/v3/daemon/api"
	"github.com/opensvc/om3/v3/util/funcopt"
	"github.com/signal18/replication-manager/config"
	sharedlog "github.com/signal18/replication-manager/utils/s18log/shared"

	"github.com/tidwall/gjson"
)

type StatusError struct {
	StatusCode int
	Body       string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("unexpected status code: %d, body: %s", e.StatusCode, e.Body)
}

func (collector *Collector) IsV3() bool {
	return collector.ClusterApiVersion == "v3"
}

func (collector *Collector) SetV3() {
	collector.ClusterApiVersion = "v3"
}

func (collector *Collector) GetClientV3() (*clientv3.T, error) {
	opts := []funcopt.O{
		clientv3.WithURL(collector.Host + ":" + collector.Port),
		clientv3.WithInsecureSkipVerify(true),
		clientv3.WithUsername(collector.RplMgrUser),
		clientv3.WithPassword(collector.RplMgrPassword),
	}

	if len(collector.CertsDER) > 0 && collector.CertsDERSecret != "" {
		key, cert, _, err := collector.GeneratePemFromP12(collector.CertsDER, collector.CertsDERSecret)
		if err != nil {
			return nil, fmt.Errorf("failed to generate PEM files: %w", err)
		}

		opts = append(opts, clientv3.WithCertificate(cert), clientv3.WithKey(key))
	}

	client, err := clientv3.New(
		opts...,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP client: %w", err)
	}

	return client, nil
}

// waitLocalV3 adds the om3 rc46 query parameter wait_local=true to a request: the daemon
// answers once the object the request creates is initialised locally.
func waitLocalV3() apiv3.RequestEditorFn {
	return func(ctx context.Context, req *http.Request) error {
		q := req.URL.Query()
		q.Set("wait_local", "true")
		req.URL.RawQuery = q.Encode()
		return nil
	}
}

// RequestCloserV3 is the per-request editor every v3 call passes. It used to set req.Close, which
// closed the connection after each request and defeated the client om3 caches per certificate
// (httpclientcache): every call paid a new TCP and TLS handshake to the agent. The connection is
// now kept alive and reused; a dead one is bounded by the request's context deadline and the
// client's own timeout, and a rotated certificate purges the cache (PurgeV3Clients). Kept as the
// one hook for request-level settings.
func (collector *Collector) RequestCloserV3() apiv3.RequestEditorFn {
	return func(ctx context.Context, req *http.Request) error {
		return nil
	}
}

func (collector *Collector) GetAuthInfoV3() error {
	client, err := collector.GetClientV3()
	if err != nil {
		return err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	// Use the client to check the API version
	resp, err := client.GetAuthInfo(ctx, collector.RequestCloserV3())
	if err != nil {
		return fmt.Errorf("failed to check API version: %w", err)
	}
	defer resp.Body.Close()

	// Read the response body
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}

	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.LogModulePrintf(config.ConstLogModOrchestrator, config.LvlDbg, "OpenSVC v3 auth info status=%d body=%q", resp.StatusCode, string(body))
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	// Set the API version in the collector if successful
	collector.SetV3()

	return nil
}

func (collector *Collector) GetNodesV3() ([]Host, error) {
	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	// Use the client to get the nodes
	resp, err := client.GetNodes(ctx, nil, collector.RequestCloserV3())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	startRead := time.Now()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	endRead := time.Now()
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Printf("OpenSVC Read response took: %s\n", endRead.Sub(startRead))
		collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Response: ", string(body))
	}

	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	var hosts []Host
	// Process the response to extract node information. GetNodes v3 returns ONLY the
	// node name -- the physical capacity (cpu_cores/cpu_freq/mem_bytes/node_id) lives on
	// the per-node system/property endpoint, so fetch it per node like GetNodesV1/V2 did
	// (otherwise cluster.Agents comes back cpu/mem = 0 on OpenSVC v3, breaking the Agents
	// page and the ResourceManager capacity view). Best-effort: a property-fetch failure
	// leaves that node's axes at 0 rather than dropping the node.
	nodes := gjson.GetBytes(body, "items.#.meta.node").Array()
	for _, node := range nodes {
		name := node.String()
		h := Host{Node_name: name}
		if pbody, perr := collector.getNodeSystemProperties(name); perr == nil {
			val := func(prop string) gjson.Result {
				return gjson.GetBytes(pbody, `items.#(data.name=="`+prop+`").data.value`)
			}
			h.Node_id = val("node_id").String()
			h.Cpu_cores = val("cpu_cores").Int()
			h.Cpu_threads = val("cpu_threads").Int()
			// VMs (QEMU, no dmidecode) report cpu_cores = 0 while cpu_threads is
			// right; a vCPU is what the guest gets, so fall back to threads
			// (issue #1844). Bare metal keeps physical cores.
			if h.Cpu_cores == 0 {
				h.Cpu_cores = val("cpu_threads").Int()
			}
			h.Cpu_freq = val("cpu_freq").Int()
			h.Mem_bytes = val("mem_bytes").Int()
			h.Os_name = val("os_name").String()
			h.Os_kernel = val("os_kernel").String()
		} else if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Printf("OpenSVC v3 node property fetch failed for %s: %s\n", name, perr)
		}
		hosts = append(hosts, h)
	}

	return hosts, nil
}

// getNodeSystemProperties fetches one node's system/property list (v3) as raw JSON --
// where cpu_cores / cpu_freq / mem_bytes / node_id live (GetNodes itself returns only the
// node name). Best-effort helper for GetNodesV3; the caller tolerates an error.
func (collector *Collector) getNodeSystemProperties(nodename string) ([]byte, error) {
	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}
	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()
	resp, err := client.GetNodeSystemProperty(ctx, apiv3.InPathNodeName(nodename), collector.RequestCloserV3())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{StatusCode: resp.StatusCode, Body: string(b)}
	}
	return b, nil
}

func (collector *Collector) GetPoolListV3() ([]string, error) {
	poolInfos, err := collector.GetPoolInfoListV3()
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(poolInfos))
	for _, pool := range poolInfos {
		names = append(names, pool.Name)
	}

	return normalizeStringList(names), nil
}

func (collector *Collector) GetPoolInfoListV3() ([]PoolInfo, error) {
	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	resp, err := client.GetPools(ctx, nil, collector.RequestCloserV3())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.LogModulePrintf(config.ConstLogModOrchestrator, config.LvlDbg, "OpenSVC v3 get pools status=%d body=%q", resp.StatusCode, string(body))
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	poolInfos := make([]PoolInfo, 0)
	for _, item := range gjson.GetBytes(body, "items").Array() {
		if !item.IsObject() {
			continue
		}
		poolInfos = append(poolInfos, poolInfoFromResult(item, ""))
	}

	return normalizePoolInfoList(poolInfos), nil
}

func (collector *Collector) CreateObjectV3(namespace, kind, service string, data []byte) ([]byte, error) {
	var resp *http.Response
	var err error

	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	oKind := apiv3.Kind(kind)
	// om3 rc46: POST config/file no longer waits by default; wait_local=true asks the daemon
	// to return once the new object is initialised on the node, so the provisioning that
	// follows does not race an object the daemon has not finished creating. Older daemons
	// ignore the parameter (the rc40 client knows no params struct for this route).
	resp, err = client.PostObjectConfigFileWithBody(ctx, namespace, oKind, service, "application/octet-stream", bytes.NewReader(data), collector.RequestCloserV3(), waitLocalV3())
	if err != nil {
		return nil, fmt.Errorf("failed to create object in %s/%s/%s: %w", namespace, kind, service, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	return body, nil
}

func (collector *Collector) GetObjectConfigFileV3(namespace, kind, service string) ([]byte, error) {
	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	oKind := apiv3.Kind(kind)
	resp, err := client.GetObjectConfigFile(ctx, namespace, oKind, service, nil, collector.RequestCloserV3())
	if err != nil {
		return nil, fmt.Errorf("failed to get object config for %s/%s/%s: %w", namespace, kind, service, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	return body, nil
}

func (collector *Collector) UpdateObjectV3(namespace, kind, service string, data []byte) ([]byte, error) {
	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	oKind := apiv3.Kind(kind)
	resp, err := client.PutObjectConfigFileWithBody(ctx, namespace, oKind, service, "application/octet-stream", bytes.NewReader(data), collector.RequestCloserV3())
	if err != nil {
		return nil, fmt.Errorf("failed to update object in %s/%s/%s: %w", namespace, kind, service, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	return body, nil
}

// GetInstanceConfigChecksumV3 returns the checksum om3 reports for the object config the
// daemon on `node` has LOADED for namespace/kind/name (instance.Config.Checksum, json
// "csum" = md5 of the config file at load time) -- the config a start or a pg update
// would run on, as opposed to the file on disk. Empty when the node has no instance
// config for the object.
func (collector *Collector) GetInstanceConfigChecksumV3(node, namespace, kind, name string) (string, error) {
	client, err := collector.GetClientV3()
	if err != nil {
		return "", err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	path := fmt.Sprintf("%s/%s/%s", namespace, kind, name)
	params := &apiv3.GetInstancesParams{Path: &path, Node: &node}
	resp, err := client.GetInstances(ctx, params, collector.RequestCloserV3())
	if err != nil {
		return "", fmt.Errorf("failed to get instance %s on %s: %w", path, node, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}
	if !handleSuccessGroup(resp.StatusCode) {
		return "", &StatusError{StatusCode: resp.StatusCode, Body: string(body)}
	}
	for _, item := range gjson.GetBytes(body, "items").Array() {
		if item.Get("meta.node").String() != node {
			continue
		}
		return item.Get("data.config.csum").String(), nil
	}
	return "", nil
}

// GetInstanceConfigFileV3 reads the object config file held by the daemon on `node`
// (GET /api/node/name/{node}/instance/path/.../config/file). `node` = "_" is the daemon
// that serves the request, i.e. the opensvc-host node repman talks to -- the node a
// PUT config/file lands on. This is the route om3 peers use to fetch a freshly written
// "foreign" config, so it returns the new file while the object's instance nodes still
// hold the old one.
func (collector *Collector) GetInstanceConfigFileV3(node, namespace, kind, name string) ([]byte, error) {
	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}
	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()
	resp, err := client.GetInstanceConfigFile(ctx, node, namespace, apiv3.Kind(kind), name, collector.RequestCloserV3())
	if err != nil {
		return nil, fmt.Errorf("failed to get instance config file of %s/%s/%s on %s: %w", namespace, kind, name, node, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{StatusCode: resp.StatusCode, Body: string(body)}
	}
	return body, nil
}

// WaitObjectConfigSettledV3 blocks until the daemon on `node` has LOADED the object
// config just written (its instance config checksum equals the md5 of that file), or
// `timeout` elapses. Call it after UpdateObjectV3 and BEFORE any action that reads the
// config (instance start, pg update): om3 commits the file synchronously but reloads the
// instance config asynchronously, so an action fired right after the PUT still runs on
// the PREVIOUS config (issue #1792: a rolling restart recreated the jobs containers
// without the mount pushed one second earlier).
//
// The reference md5 is taken from the API node's OWN copy of the file (node "_", the
// daemon the PUT landed on), NOT from GET /object/.../config/file: that read is proxied
// to an instance node, which for a service living elsewhere still holds the OLD file
// for ~250 ms after the PUT -- so md5(old) == loaded csum(old), the wait returned at
// once and the pg update applied the previous quota (issue #1795: every live resize
// landed one push behind on nodes other than opensvc-host). The API node drops its
// foreign copy once the peers have fetched it; by then the proxied read is the new
// file, so it is the fallback. The file is re-read rather than hashing the pushed body
// because the commit re-serializes it.
func (collector *Collector) WaitObjectConfigSettledV3(node, namespace, kind, name string, timeout time.Duration) error {
	raw, err := collector.GetInstanceConfigFileV3("_", namespace, kind, name)
	if err != nil {
		raw, err = collector.GetObjectConfigFileV3(namespace, kind, name)
		if err != nil {
			return err
		}
	}
	want := fmt.Sprintf("%x", md5.Sum(raw))
	deadline := time.Now().Add(timeout)
	for {
		got, err := collector.GetInstanceConfigChecksumV3(node, namespace, kind, name)
		if err == nil && got == want {
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("config of %s/%s/%s not settled on %s after %s: %w", namespace, kind, name, node, timeout, err)
			}
			return fmt.Errorf("config of %s/%s/%s not settled on %s after %s (loaded csum %q, file md5 %q)", namespace, kind, name, node, timeout, got, want)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

type ObjectGetterFunc func([]byte) ([]byte, error)

func (collector *Collector) GetObjectV3(namespace, kind, service string, getFunc ObjectGetterFunc) ([]byte, error) {
	var resp *http.Response
	var err error

	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	oKind := apiv3.Kind(kind)

	resp, err = client.GetObject(ctx, namespace, oKind, service, collector.RequestCloserV3())
	if err != nil {
		return nil, fmt.Errorf("failed to get object path in %s/%s/%s: %w", namespace, kind, service, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.LogModulePrintf(config.ConstLogModOrchestrator, config.LvlDbg, "OpenSVC v3 get object status=%d path=%s/%s/%s body=%q", resp.StatusCode, namespace, kind, service, string(body))
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	if getFunc == nil {
		return body, nil
	} else {
		return getFunc(body)
	}
}

func (collector *Collector) GetServiceNodeFromStateV3(svc string) ([]string, error) {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return nil, fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	namespace := svcparts[0]
	kind := svcparts[1]
	service := svcparts[2]

	// Agents getter function
	getfunc := func(body []byte) ([]byte, error) {
		result := gjson.GetBytes(body, `data.instances.{node:@keys,value:@values}.@group.#(value.status.avail=="up")#.node`)
		if !result.Exists() {
			return nil, fmt.Errorf("no agents found for service %s/%s/%s", namespace, kind, service)
		}

		return []byte(result.Raw), nil
	}

	data, err := collector.GetObjectV3(namespace, kind, service, getfunc)
	if err != nil {
		return nil, err
	}

	var agents []string
	result := gjson.ParseBytes(data)
	result.ForEach(func(key, value gjson.Result) bool {
		agents = append(agents, value.String())
		return true
	})

	return agents, nil
}

// InstanceStateV3 is one instance of an object as the daemon observes it: its node, its
// availability (status.avail: up, down, warn, n/a, stdby up/down) and its instance monitor state
// (monitor.state: idle, stopping, stopped, stop failed, starting...).
type InstanceStateV3 struct {
	Node         string
	Avail        string
	MonitorState string
	// Provisioned: true, false, mixed (some resources only: a volume added to a provisioned
	// service's definition), undef or n/a
	Provisioned string
	// Frozen: the operator froze the instance (status.frozen_at): the daemon neither starts nor
	// stops it on its own. Stopped: the instance was stopped on purpose (status.stopped_at), a
	// stop and not a crash, which the daemon does not start back on its own.
	Frozen  bool
	Stopped bool
}

// GetInstanceStatesV3 reads the instances of namespace/kind/name from the daemon: what the
// orchestrator observes, the state a stop or a start waits on.
func (collector *Collector) GetInstanceStatesV3(svc string) ([]InstanceStateV3, error) {
	if len(strings.SplitN(svc, "/", 3)) != 3 {
		return nil, fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}
	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}
	path := apiv3.PathOptional(svc)
	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()
	resp, err := client.GetInstancesWithResponse(ctx, &apiv3.GetInstancesParams{Path: &path}, collector.RequestCloserV3())
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, &StatusError{StatusCode: resp.StatusCode(), Body: string(resp.Body)}
	}
	out := make([]InstanceStateV3, 0, len(resp.JSON200.Items))
	for _, it := range resp.JSON200.Items {
		st := InstanceStateV3{Node: it.Meta.Node}
		if it.Data.Status != nil {
			st.Avail = it.Data.Status.Avail.String()
			st.Provisioned = it.Data.Status.Provisioned.String()
			st.Frozen = !it.Data.Status.FrozenAt.IsZero()
			st.Stopped = !it.Data.Status.StoppedAt.IsZero()
		}
		if it.Data.Monitor != nil {
			st.MonitorState = it.Data.Monitor.State.String()
		}
		out = append(out, st)
	}
	return out, nil
}

func (collector *Collector) CreateSecretV3(namespace, service, agent string) error {
	_, err := collector.CreateObjectV3(namespace, "sec", service, []byte{})
	return err
}

func (collector *Collector) CreateConfigV3(namespace, service, agent string) error {
	_, err := collector.CreateObjectV3(namespace, "cfg", service, []byte{})
	return err
}

func (collector *Collector) handleObjectKeyValueV3(operation, namespace, kind, service, key, value string) ([]byte, error) {
	return collector.handleObjectKeyValueV3Ctx(context.Background(), operation, namespace, kind, service, key, value)
}

// handleObjectKeyValueV3Ctx is handleObjectKeyValueV3 under the caller's context: the request
// ends at the first of the caller's deadline/cancel and the collector's ContextTimeoutSecond,
// so a caller with a budget (the secret store writer) bounds the HTTP call itself instead of
// abandoning a goroutine around it.
func (collector *Collector) handleObjectKeyValueV3Ctx(parent context.Context, operation, namespace, kind, service, key, value string) ([]byte, error) {
	var resp *http.Response
	var err error

	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}

	ctx, cancel := collector.requestContext(parent)
	defer cancel()

	if key == "" {
		return nil, fmt.Errorf("key cannot be empty")
	}

	oKind := apiv3.Kind(kind)
	vReader := bytes.NewReader([]byte(value))

	switch strings.ToLower(operation) {
	case "get":
		resp, err = client.GetObjectDataKey(ctx, namespace, oKind, service, &apiv3.GetObjectDataKeyParams{Name: key}, collector.RequestCloserV3())
	case "create":
		resp, err = client.PostObjectDataKeyWithBody(ctx, namespace, oKind, service, &apiv3.PostObjectDataKeyParams{Name: key}, "application/octet-stream", vReader, collector.RequestCloserV3())
	case "update":
		resp, err = client.PutObjectDataKeyWithBody(ctx, namespace, oKind, service, &apiv3.PutObjectDataKeyParams{Name: key}, "application/octet-stream", vReader, collector.RequestCloserV3())
	case "delete":
		resp, err = client.DeleteObjectDataKey(ctx, namespace, oKind, service, &apiv3.DeleteObjectDataKeyParams{Name: key}, collector.RequestCloserV3())
	default:
		return nil, fmt.Errorf("unsupported operation: %s", operation)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to %s key '%s' in %s/%s/%s: %w", operation, key, namespace, kind, service, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	return body, nil
}

func (collector *Collector) GetSecretKeyValueV3(namespace, service, key string) ([]byte, error) {
	return collector.GetSecretKeyValueV3Ctx(context.Background(), namespace, service, key)
}

// GetSecretKeyValueV3Ctx is GetSecretKeyValueV3 bounded by the caller's context.
func (collector *Collector) GetSecretKeyValueV3Ctx(ctx context.Context, namespace, service, key string) ([]byte, error) {
	return collector.handleObjectKeyValueV3Ctx(ctx, "get", namespace, "sec", service, key, "")
}

func (collector *Collector) CreateSecretKeyValueV3(namespace, service, key, value string) error {
	return collector.CreateSecretKeyValueV3Ctx(context.Background(), namespace, service, key, value)
}

// CreateSecretKeyValueV3Ctx is CreateSecretKeyValueV3 bounded by the caller's context (the
// create, and the update it falls back to on 409, share it).
func (collector *Collector) CreateSecretKeyValueV3Ctx(ctx context.Context, namespace, service, key, value string) error {
	_, err := collector.handleObjectKeyValueV3Ctx(ctx, "create", namespace, "sec", service, key, value)
	var se *StatusError
	if err != nil && errors.As(err, &se) && se.StatusCode == 409 {
		_, err = collector.handleObjectKeyValueV3Ctx(ctx, "update", namespace, "sec", service, key, value)
	}
	return err
}

func (collector *Collector) UpdateSecretKeyValueV3(namespace, service, key, value string) error {
	_, err := collector.handleObjectKeyValueV3("update", namespace, "sec", service, key, value)
	return err
}

func (collector *Collector) DeleteSecretKeyValueV3(namespace, service, key string) error {
	_, err := collector.handleObjectKeyValueV3("delete", namespace, "sec", service, key, "")
	return err
}

func (collector *Collector) GetConfigKeyValueV3(namespace, service, key string) ([]byte, error) {
	return collector.handleObjectKeyValueV3("get", namespace, "cfg", service, key, "")
}

func (collector *Collector) CreateConfigKeyValueV3(namespace, service, key, value string) error {
	_, err := collector.handleObjectKeyValueV3("create", namespace, "cfg", service, key, value)
	var se *StatusError
	if err != nil && errors.As(err, &se) && se.StatusCode == 409 {
		return collector.UpdateConfigKeyValueV3(namespace, service, key, value)
	}
	return err
}

func (collector *Collector) UpdateConfigKeyValueV3(namespace, service, key, value string) error {
	_, err := collector.handleObjectKeyValueV3("update", namespace, "cfg", service, key, value)
	return err
}

func (collector *Collector) DeleteConfigKeyValueV3(namespace, service, key string) error {
	_, err := collector.handleObjectKeyValueV3("delete", namespace, "cfg", service, key, "")
	return err
}

// ListConfigKeysV3 returns all key names stored in a cfg data store object.
func (collector *Collector) ListConfigKeysV3(namespace, service string) ([]string, error) {
	return collector.listObjectKeysV3(namespace, "cfg", service)
}

// ListSecretKeysV3 returns all key names stored in a sec data store object.
func (collector *Collector) ListSecretKeysV3(namespace, service string) ([]string, error) {
	return collector.listObjectKeysV3(namespace, "sec", service)
}

func (collector *Collector) listObjectKeysV3(namespace, kind, service string) ([]string, error) {
	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}
	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()
	resp, err := client.GetObjectDataKeys(ctx, apiv3.InPathNamespace(namespace), apiv3.InPathKind(kind), apiv3.InPathName(service), nil, collector.RequestCloserV3())
	if err != nil {
		return nil, fmt.Errorf("failed to list %s keys for %s/%s: %w", kind, namespace, service, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	if resp.StatusCode == 404 {
		return nil, nil
	}
	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{StatusCode: resp.StatusCode, Body: string(body)}
	}
	var keyList apiv3.DataKeyList
	if err := json.Unmarshal(body, &keyList); err != nil {
		return nil, fmt.Errorf("failed to parse key list: %w", err)
	}
	keys := make([]string, 0, len(keyList.Items))
	for _, item := range keyList.Items {
		keys = append(keys, item.Name)
	}
	return keys, nil
}

func (collector *Collector) handleObjectActionV3(namespace, kind, service, action string, data []byte) ([]byte, error) {
	var resp *http.Response
	var err error

	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	oKind := apiv3.Kind(kind)
	switch strings.ToLower(action) {
	case "provision":
		resp, err = client.PostObjectActionProvision(ctx, namespace, oKind, service, collector.RequestCloserV3())
	case "unprovision":
		resp, err = client.PostObjectActionUnprovision(ctx, namespace, oKind, service, collector.RequestCloserV3())
	case "abort":
		resp, err = client.PostObjectActionAbort(ctx, namespace, oKind, service, collector.RequestCloserV3())
	case "start":
		resp, err = client.PostObjectActionStart(ctx, namespace, oKind, service, collector.RequestCloserV3())
	case "stop":
		resp, err = client.PostObjectActionStop(ctx, namespace, oKind, service, collector.RequestCloserV3())
	case "restart":
		resp, err = client.PostObjectActionRestartWithBody(ctx, namespace, oKind, service, "application/json", bytes.NewReader(data), collector.RequestCloserV3())
	case "purge":
		resp, err = client.PostObjectActionPurge(ctx, namespace, oKind, service, collector.RequestCloserV3())
	default:
		return nil, fmt.Errorf("unsupported action: %s", action)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to perform action '%s' on %s/%s/%s: %w", action, namespace, kind, service, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	return body, nil
}

func (collector *Collector) CreateTemplateV3(cluster string, svc string, node string, template []byte) ([]byte, error) {

	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return nil, fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	ns := svcparts[0]
	kind := svcparts[1]
	svcname := svcparts[2]

	resp, err := collector.CreateObjectV3(ns, kind, svcname, template)
	if err != nil {
		return nil, err
	}

	return resp, nil
}

func (collector *Collector) ProvisionServiceV3(cluster, svc string) error {

	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	ns := svcparts[0]
	kind := svcparts[1]
	svcname := svcparts[2]

	_, err := collector.handleObjectActionV3(ns, kind, svcname, "provision", nil)
	return err
}

func (collector *Collector) PurgeServiceV3(cluster, svc string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	ns := svcparts[0]
	kind := svcparts[1]
	svcname := svcparts[2]

	_, err := collector.handleObjectActionV3(ns, kind, svcname, "purge", nil)
	return err
}

func (collector *Collector) StartServiceV3(cluster, svc string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	ns := svcparts[0]
	kind := svcparts[1]
	svcname := svcparts[2]

	_, err := collector.handleObjectActionV3(ns, kind, svcname, "start", nil)
	return err
}

// StartInstanceV3 starts the service instance on a specific node (om start --local).
// Unlike StartServiceV3 (orchestrated), this bypasses the daemon's global monitor
// state check, so it works even when the service is in warn state.
func (collector *Collector) StartInstanceV3(node, svc string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	_, err := collector.handleInstanceActionV3(node, svcparts[0], svcparts[1], svcparts[2], "start", nil)
	return err
}

// ProvisionInstanceResourceV3 provisions one resource (rid, "volume#03") of the instance of svc
// on node: `om <svc> instance provision --rid <rid>`, with --leader when leader is set, which also
// provisions what is made once for the whole cluster (a volume object, created from its pool at
// the size the definition declares; without it om3 answers "volume ... does not exist"). The
// action is queued: the caller checks what it made.
func (collector *Collector) ProvisionInstanceResourceV3(node, svc, rid string, leader bool) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}
	r := apiv3.InQueryRid(rid)
	l := apiv3.InQueryLeader(leader)
	_, err := collector.handleInstanceActionV3(node, svcparts[0], svcparts[1], svcparts[2], "provision", &InstanceActionParams{Rid: &r, Leader: &l})
	return err
}

// PGUpdateInstanceV3 re-applies the process-group (cgroup) limits of a running
// instance live via `om instance pg update` — no restart. Use it after changing
// the container's mem/cpu keywords in the service config to grow/shrink the live
// cgroup. rid optionally targets a single resource (e.g. "container#db"); empty
// applies to the whole instance.
func (collector *Collector) PGUpdateInstanceV3(node, svc, rid string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}
	client, err := collector.GetClientV3()
	if err != nil {
		return err
	}
	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	params := &apiv3.PostInstanceActionPGUpdateParams{}
	if rid != "" {
		r := apiv3.InQueryRid(rid)
		params.Rid = &r
	}
	resp, err := client.PostInstanceActionPGUpdate(ctx, node, svcparts[0], apiv3.Kind(svcparts[1]), svcparts[2], params, collector.RequestCloserV3())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("pg update failed on %s (%s): status %d", node, svc, resp.StatusCode)
	}
	return nil
}

// ResizeVolumeV3 asks the daemon to GROW the volume object <namespace>/vol/<name> to size
// ("50g"): POST .../vol/<name>/action/resize (om3 rc40, `om vol resize SIZE`). The size is
// written to the volume configuration and every node converges to it; the answer is a
// queued orchestration, not a result: the volume's own status tells whether it landed. A
// resize only grows, and on rc40 the zfs driver moves the refquota of the head dataset
// (the quota keyword follows in a later om3 release). Returns the orchestration id.
func (collector *Collector) ResizeVolumeV3(namespace, volname, size string) (string, error) {
	client, err := collector.GetClientV3()
	if err != nil {
		return "", err
	}
	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()
	body := apiv3.PostObjectActionResize{Size: &size}
	resp, err := client.PostObjectActionResizeWithResponse(ctx, namespace, apiv3.Kind("vol"), volname, &apiv3.PostObjectActionResizeParams{}, body, collector.RequestCloserV3())
	if err != nil {
		return "", err
	}
	if resp.JSON200 != nil {
		return resp.JSON200.OrchestrationID.String(), nil
	}
	return "", fmt.Errorf("volume resize refused on %s/vol/%s (size %s): status %d: %s", namespace, volname, size, resp.StatusCode(), strings.TrimSpace(string(resp.Body)))
}

// GetVolumeSizeV3 reads DEFAULT.size of the volume object <namespace>/vol/<name> in bytes
// (om3 writes it as "4gi", "3g" or a plain byte count).
func (collector *Collector) GetVolumeSizeV3(namespace, volname string) (int64, error) {
	raw, err := collector.GetObjectConfigFileV3(namespace, "vol", volname)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "size") {
			continue
		}
		kv := strings.SplitN(line, "=", 2)
		if len(kv) != 2 || strings.TrimSpace(kv[0]) != "size" {
			continue
		}
		return ParseOpenSVCSize(strings.TrimSpace(kv[1]))
	}
	return 0, fmt.Errorf("no DEFAULT.size in %s/vol/%s", namespace, volname)
}

// ParseOpenSVCSize parses an om3 size expression ("4gi", "3g", "512m", "1t", "4294967296")
// into bytes; the k/m/g/t suffixes are binary multiples, as om3 evaluates them.
func ParseOpenSVCSize(s string) (int64, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	mult := int64(1)
	for _, suf := range []struct {
		s string
		m int64
	}{{"tib", 1 << 40}, {"gib", 1 << 30}, {"mib", 1 << 20}, {"kib", 1 << 10}, {"tb", 1 << 40}, {"gb", 1 << 30}, {"mb", 1 << 20}, {"kb", 1 << 10}, {"ti", 1 << 40}, {"gi", 1 << 30}, {"mi", 1 << 20}, {"ki", 1 << 10}, {"t", 1 << 40}, {"g", 1 << 30}, {"m", 1 << 20}, {"k", 1 << 10}} {
		if strings.HasSuffix(s, suf.s) {
			mult = suf.m
			s = strings.TrimSuffix(s, suf.s)
			break
		}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", s, err)
	}
	return int64(f * float64(mult)), nil
}

// WaitVolumeResizeV3 follows the queued resize of <namespace>/vol/<name> through the
// instance monitors: "resizing" while a stage runs, then "idle" when the volume converged
// or "resize failed" when a stage refused (the reason is in the volume's om logs). Returns
// the final monitor state, or "timeout" when nothing settled within timeout.
// volumeResizeStaleFailure: how long a "resize failed" seen before any "resizing" is taken for
// the previous attempt's.
var volumeResizeStaleFailure = 12 * time.Second

func (collector *Collector) WaitVolumeResizeV3(namespace, volname string, timeout time.Duration) (string, error) {
	client, err := collector.GetClientV3()
	if err != nil {
		return "", err
	}
	path := apiv3.PathOptional(namespace + "/vol/" + volname)
	deadline := time.Now().Add(timeout)
	sawResizing := false
	for {
		ctx, cancel := collector.requestContext(context.Background())
		resp, err := client.GetInstancesWithResponse(ctx, &apiv3.GetInstancesParams{Path: &path}, collector.RequestCloserV3())
		cancel()
		if err != nil {
			return "", err
		}
		failed, resizing := false, false
		if resp.JSON200 != nil {
			for _, it := range resp.JSON200.Items {
				if it.Data.Monitor == nil {
					continue
				}
				switch it.Data.Monitor.State.String() {
				case "resize failed":
					failed = true
				case "resizing":
					resizing = true
				}
			}
		}
		// a "resize failed" read before this resize was seen running, in its first seconds, is
		// the previous attempt's: the monitor keeps it until the new orchestration moves it
		// (a resize asked again after one refused during a DRBD resync read the old failure
		// at once and was reported refused while it went through, dev3 08/12)
		elapsed := time.Since(deadline.Add(-timeout))
		if failed && (sawResizing || elapsed > volumeResizeStaleFailure) {
			return "resize failed", nil
		}
		if failed {
			time.Sleep(2 * time.Second)
			continue
		}
		if resizing {
			sawResizing = true
		} else if sawResizing || time.Since(deadline.Add(-timeout)) > 4*time.Second {
			// settled (idle everywhere) after a resize was seen, or nothing ever started
			// resizing in the first seconds: the orchestration is done either way.
			return "idle", nil
		}
		if time.Now().After(deadline) {
			return "timeout", nil
		}
		time.Sleep(2 * time.Second)
	}
}

func (collector *Collector) StopServiceV3(cluster, svc string) error {

	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	ns := svcparts[0]
	kind := svcparts[1]
	svcname := svcparts[2]

	_, err := collector.handleObjectActionV3(ns, kind, svcname, "stop", nil)
	return err
}

// StopInstanceV3 stops the service instance on a specific node (om stop --local).
func (collector *Collector) StopInstanceV3(node, svc string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	_, err := collector.handleInstanceActionV3(node, svcparts[0], svcparts[1], svcparts[2], "stop", nil)
	return err
}

// RestartInstanceV3 restarts the instance of svc on node only (#2223).
func (collector *Collector) RestartInstanceV3(node, svc string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	_, err := collector.handleInstanceActionV3(node, svcparts[0], svcparts[1], svcparts[2], "restart", nil)
	return err
}

func (collector *Collector) RestartServiceV3(cluster, svc string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	ns := svcparts[0]
	kind := svcparts[1]
	svcname := svcparts[2]

	_, err := collector.handleObjectActionV3(ns, kind, svcname, "restart", nil)
	return err
}

func (collector *Collector) AbortServiceV3(cluster, svc string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	ns := svcparts[0]
	kind := svcparts[1]
	svcname := svcparts[2]

	_, err := collector.handleObjectActionV3(ns, kind, svcname, "abort", nil)
	return err
}

func (collector *Collector) handleInstanceActionV3(node, namespace, kind, service, action string, params *InstanceActionParams) ([]byte, error) {
	var resp *http.Response
	var err error

	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	oKind := apiv3.Kind(kind)
	switch strings.ToLower(action) {
	case "provision":
		var pvparam *apiv3.PostInstanceActionProvisionParams
		if params != nil {
			pvparam = params.ToProvisionParams()
		}
		resp, err = client.PostInstanceActionProvision(ctx, node, namespace, oKind, service, pvparam, collector.RequestCloserV3())
	case "unprovision":
		var uparam *apiv3.PostInstanceActionUnprovisionParams
		if params != nil {
			uparam = params.ToUnprovisionParams()
		}
		resp, err = client.PostInstanceActionUnprovision(ctx, node, namespace, oKind, service, uparam, collector.RequestCloserV3())
	case "start":
		var stparams *apiv3.PostInstanceActionStartParams
		if params != nil {
			stparams = params.ToStartParams()
		}
		resp, err = client.PostInstanceActionStart(ctx, node, namespace, oKind, service, stparams, collector.RequestCloserV3())
	case "stop":
		var spparams *apiv3.PostInstanceActionStopParams
		if params != nil {
			spparams = params.ToStopParams()
		}
		resp, err = client.PostInstanceActionStop(ctx, node, namespace, oKind, service, spparams, collector.RequestCloserV3())
	case "restart":
		var rtparams *apiv3.PostInstanceActionRestartParams
		if params != nil {
			rtparams = params.ToRestartParams()
		}
		resp, err = client.PostInstanceActionRestart(ctx, node, namespace, oKind, service, rtparams, collector.RequestCloserV3())
	case "run":
		var rpparams *apiv3.PostInstanceActionRunParams
		if params != nil {
			rpparams = params.ToRunParams()
		}
		resp, err = client.PostInstanceActionRun(ctx, node, namespace, oKind, service, rpparams, collector.RequestCloserV3())
	case "freeze":
		resp, err = client.PostInstanceActionFreeze(ctx, node, namespace, oKind, service, nil, collector.RequestCloserV3())
	case "unfreeze":
		resp, err = client.PostInstanceActionUnfreeze(ctx, node, namespace, oKind, service, nil, collector.RequestCloserV3())
	case "clear":
		resp, err = client.PostInstanceClear(ctx, node, namespace, oKind, service, collector.RequestCloserV3())
	default:
		return nil, fmt.Errorf("unsupported action: %s", action)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to perform action '%s' on %s/%s/%s: %w", action, namespace, kind, service, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	return body, nil
}

// FreezeInstanceV3 freezes one instance: the daemon's HA orchestration leaves it alone, so a
// user stop holds whatever status refresh lands during the stop (om3 rc40, opensvc/om3#1142).
func (collector *Collector) FreezeInstanceV3(node, svc string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}
	_, err := collector.handleInstanceActionV3(node, svcparts[0], svcparts[1], svcparts[2], "freeze", nil)
	return err
}

// UnfreezeInstanceV3 gives the instance back to the orchestration.
func (collector *Collector) UnfreezeInstanceV3(node, svc string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}
	_, err := collector.handleInstanceActionV3(node, svcparts[0], svcparts[1], svcparts[2], "unfreeze", nil)
	return err
}

func (collector *Collector) ClearInstanceV3(node, svc string) error {
	svcparts := strings.SplitN(svc, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", svc)
	}

	ns := svcparts[0]
	kind := svcparts[1]
	svcname := svcparts[2]

	_, err := collector.handleInstanceActionV3(node, ns, kind, svcname, "clear", nil)
	return err
}

func (collector *Collector) RunTaskV3(srv string, node string, task string, env string) error {
	svcparts := strings.SplitN(srv, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service format: %s, expected namespace/kind/name", srv)
	}

	ns := svcparts[0]
	kind := svcparts[1]
	svcname := svcparts[2]

	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Printf("RunTask V3: node=%s svc=%s task=%s env=%s", node, srv, task, env)
	}

	rid := apiv3.InQueryRid(task)
	params := &InstanceActionParams{Rid: &rid}
	if env != "" {
		envs := apiv3.InQueryEnvs([]string{env})
		params.Env = &envs
	}

	_, err := collector.handleInstanceActionV3(node, ns, kind, svcname, "run", params)
	return err
}

func (collector *Collector) handleInstanceConsoleV3(node, namespace, kind, service, rid string) ([]byte, error) {
	var resp *http.Response
	var err error

	client, err := collector.GetClientV3()
	if err != nil {
		return nil, err
	}

	ctx, cancel := collector.requestContext(context.Background())
	defer cancel()

	oKind := apiv3.Kind(kind)
	oRid := apiv3.InQueryRid(rid)
	oTimeout := apiv3.InQueryGreetTimeout(fmt.Sprintf("%ds", collector.ContextTimeoutSecond*2))
	params := &apiv3.PostInstanceResourceConsoleParams{Rid: &oRid, GreetTimeout: &oTimeout}
	resp, err = client.PostInstanceResourceConsole(ctx, node, namespace, oKind, service, params, collector.RequestCloserV3())
	if err != nil {
		return nil, fmt.Errorf("failed to get console resource '%s' on %s/%s/%s: %w", rid, namespace, kind, service, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if !handleSuccessGroup(resp.StatusCode) {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
	}

	return []byte(resp.Header.Get("Location")), nil
}

func (collector *Collector) GetGottyServerV3(node, srv, rid string) (string, error) {
	svcparts := strings.SplitN(srv, "/", 3)
	if len(svcparts) != 3 {
		return "", fmt.Errorf("invalid service format: %s, expected namespace/kind/name", srv)
	}

	ns := svcparts[0]
	kind := svcparts[1]
	svcname := svcparts[2]
	body, err := collector.handleInstanceConsoleV3(node, ns, kind, svcname, rid)
	if err != nil {
		return "", err
	}

	return string(body), nil
}

func (collector *Collector) handleEventLogsV3(agents string, kindCloser []string, filters []string) error {
	client, err := collector.GetClientV3()
	if err != nil {
		return err
	}

	nodes := strings.Split(agents, ",")
	var wg *sync.WaitGroup = &sync.WaitGroup{}
	for _, node := range nodes {
		wg.Add(1)
		go collector.ReadNodeEventChannel(wg, client, node, filters, kindCloser...)
	}
	wg.Wait()
	return nil
}

type EventData struct {
	ID string `json:"id"`
}

func (collector *Collector) ReadNodeEventChannel(wg *sync.WaitGroup, client *clientv3.T, node string, filters []string, kindClosers ...string) {
	defer wg.Done()
	if client == nil {
		return
	}

	evclient := client.NewGetEvents()
	evclient.SetNodename(node)
	evclient.SetFilter(filters...)

	cev, err := evclient.Do()
	if err != nil {
		collector.logToCluster(config.ConstLogModOrchestrator, config.LvlErr, fmt.Sprintf("Failed to open event channel for node %s: %v", node, err))
		return
	}

	for {
		select {
		case e, ok := <-cev:
			if !ok {
				return
			}

			msg := sharedlog.Message{
				Group:     "none",
				Level:     "DEBUG",
				Timestamp: e.At.Format("2006/01/02 15:04:05"),
				Text:      string(e.Data),
				Module:    config.ConstLogModOrchestrator,
			}

			if slices.Contains(kindClosers, e.Kind) {
				msg.Level = "INFO"
			}

			if collector.MessageChan != nil {
				select {
				case collector.MessageChan <- msg:
				default:
				}
			}
		}
	}
}

func handleSuccessGroup(statusCode int) bool {
	return statusCode >= 200 && statusCode < 300
}
