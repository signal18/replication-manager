// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"errors"
	"fmt"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// The namespace level of a cluster on OpenSVC: its env secret and env config objects, which
// every service of the namespace reads, the nodes of the agent, the terminal of a service.

// EnvObject is the name of the namespace's secret and config objects.
const EnvObject = "env"

// NamespaceDescription is the namespace of a cluster as the backend creates it.
type NamespaceDescription struct {
	// Name is the namespace (the cluster's name); Agent the node its objects are created on.
	Name  string
	Agent string
	// AllowOverwrite: an object that exists already is kept, its keys updated in place
	// (prov-object-allow-overwrite); otherwise its existence is an error.
	AllowOverwrite bool
	// Secrets are written in the env secret after the password seeds (the sensor's API key);
	// Config in the env config (the monitor's login and URL, the cluster's name).
	Secrets []orchestrators.EnvVar
	Config  []orchestrators.EnvVar
}

// CreateNamespace creates the namespace's env secret and env config and writes their keys: the
// password seeds through seed (the store writer, the single writer of those keys, which keeps
// <KEY>_OLD, #2356), then n.Secrets and n.Config. On v2 a key that cannot be written is logged
// and the namespace is created; on v3 every key error is returned, joined.
func (b *Backend) CreateNamespace(n NamespaceDescription, seed func() map[string]error) error {
	if !b.Svc.IsV3() {
		return b.createNamespaceV2(n, seed)
	}
	return b.createNamespaceV3(n, seed)
}

func (b *Backend) createNamespaceV2(n NamespaceDescription, seed func() map[string]error) error {
	svc := b.Svc
	err := svc.CreateSecretV2(n.Name, EnvObject, n.Agent)
	if err != nil {
		if errors.Is(err, opensvc.ErrObjectAlreadyExists) && n.AllowOverwrite {
			b.Log(config.LvlInfo, "Secret object already exists; updating individual keys in place (not recreating object)")
		} else {
			return err
		}
	}
	for key, err := range seed() {
		b.Log(config.LvlErr, "Can not add key to secrets: %s %s ", key, err)
	}
	for _, kv := range n.Secrets {
		if err := svc.CreateSecretKeyValueV2(n.Name, EnvObject, kv.Name, kv.Value); err != nil {
			b.Log(config.LvlErr, "Can not add key to secrets: %s %s ", kv.Name, err)
		}
	}
	err = svc.CreateConfigV2(n.Name, EnvObject, n.Agent)
	if err != nil {
		if errors.Is(err, opensvc.ErrObjectAlreadyExists) && n.AllowOverwrite {
			b.Log(config.LvlInfo, "Config object already exists; updating individual keys in place (not recreating object)")
		} else {
			return err
		}
	}
	for _, kv := range n.Config {
		if err := svc.CreateConfigKeyValueV2(n.Name, EnvObject, kv.Name, kv.Value); err != nil {
			b.Log(config.LvlErr, "Can not add key to config: %s %s ", kv.Name, err)
		}
	}
	return nil
}

func (b *Backend) createNamespaceV3(n NamespaceDescription, seed func() map[string]error) error {
	svc := b.Svc
	var allErr error

	err := svc.CreateSecret(n.Name, EnvObject, n.Agent)
	if err != nil {
		if IsAlreadyExists(err) && n.AllowOverwrite {
			b.Log(config.LvlInfo, "Secret object already exists; updating individual keys in place (not recreating object)")
		} else {
			b.Log(config.LvlErr, "Can not create secret: %s", err)
			return err
		}
	}

	errs := make(map[string]error)
	for key, e := range seed() {
		errs[key] = e
	}
	for _, kv := range n.Secrets {
		if err := svc.CreateSecretKeyValue(n.Name, EnvObject, kv.Name, kv.Value); err != nil {
			errs[kv.Name] = err
		}
	}
	if len(errs) > 0 {
		b.Log(config.LvlErr, "Can not add key to secrets: %v", errs)
		for key, e := range errs {
			allErr = errors.Join(allErr, fmt.Errorf("set secret key %s: %w", key, e))
		}
	}

	err = svc.CreateConfig(n.Name, EnvObject, n.Agent)
	if err != nil {
		if IsAlreadyExists(err) && n.AllowOverwrite {
			b.Log(config.LvlInfo, "Config object already exists; updating individual keys in place (not recreating object)")
		} else {
			b.Log(config.LvlErr, "Can not create config: %s", err)
			return err
		}
	}

	errs = make(map[string]error)
	for _, kv := range n.Config {
		if err := svc.CreateConfigKeyValue(n.Name, EnvObject, kv.Name, kv.Value); err != nil {
			errs[kv.Name] = err
		}
	}
	if len(errs) > 0 {
		b.Log(config.LvlErr, "Can not add key to config: %v", errs)
		for key, e := range errs {
			allErr = errors.Join(allErr, fmt.Errorf("set config key %s: %w", key, e))
		}
	}
	return allErr
}

// RemoveNamespace purges the namespace's env secret and env config through the agent's API
// version (on om3 the v2 call left them, #1995). Nothing on the collector API.
func (b *Backend) RemoveNamespace(n NamespaceDescription) error {
	if b.Settings.UseCollectorAPI {
		return nil
	}
	return b.PurgeObjects(n.Name, "", n.Name+"/sec/"+EnvObject, n.Name+"/cfg/"+EnvObject)
}

// ErrNoNodes: the agent answered with no node.
var ErrNoNodes = errors.New("Empty Opensvc Agent list")

// Nodes are the agent's nodes.
func (b *Backend) Nodes() ([]orchestrators.Agent, error) {
	hosts, err := b.Svc.GetNodes()
	if err != nil {
		return nil, err
	}
	if hosts == nil {
		return nil, ErrNoNodes
	}
	agents := []orchestrators.Agent{}
	for _, n := range hosts {
		var agent orchestrators.Agent
		agent.Id = n.Node_id
		agent.OsName = n.Os_name
		agent.OsKernel = n.Os_kernel
		agent.CpuCores = n.Cpu_cores
		agent.CpuThreads = n.Cpu_threads
		agent.CpuFreq = n.Cpu_freq
		agent.MemBytes = n.Mem_bytes
		agent.HostName = n.Node_name
		agents = append(agents, agent)
	}
	return agents, nil
}

// Terminal is the URL of the shell served in the container rid of the service srv (gotty), the
// node it runs on and the API version; "" for both when the agent does not give it.
func (b *Backend) Terminal(srv string, rid string, agent string) (url, node, ver string) {
	var err error
	svc := b.Svc
	if svc.IsV3() {
		ver = "v3"
		node = agent
		url, err = svc.GetGottyServerV3(agent, srv, rid)
		if err != nil {
			b.Log(config.LvlErr, "Can not GetGottyServer: %s ,Params: %s %s", err, srv, rid)
			return "", "", ver
		}
	} else {
		ver = "v2"
		url, node, err = svc.GetGottyServer(srv, rid)
		if err != nil {
			b.Log(config.LvlErr, "Can not GetGottyServer: %s ,Params: %s %s", err, srv, rid)
			return "", "", ver
		}
	}
	b.Log(config.LvlInfo, "Response from GetGottyServer: %s %s", url, node)
	return url, node, ver
}
