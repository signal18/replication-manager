// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"sync"

	"github.com/signal18/replication-manager/config"
	"github.com/spf13/pflag"
)

// The proxy kinds (doc/implementation/plugins/proxies/PACKAGE_SPLIT.md). A proxy
// implementation moved under plugins/proxies/<name> imports this package and registers its kind
// at init; this package never imports it back, so the compiler refuses any use of its concrete
// type here: the common code reaches it only through DatabaseProxy and the capability interfaces
// (prx_capability.go). The binary links the implementations through plugins/proxies, which the
// server package imports.

// ProxyKind is one proxy implementation, as its package registers it.
type ProxyKind struct {
	// Type is the proxy type it implements (config.ConstProxyMaxscale...).
	Type string
	// New builds the proxy at the placement-th host of its servers list (newProxyList).
	New func(placement int, cluster *Cluster, host string) DatabaseProxy
	// AddFlags registers its configuration keys.
	AddFlags func(flags *pflag.FlagSet, conf *config.Config)
}

var (
	proxyKindsMu sync.RWMutex
	proxyKinds   = map[string]ProxyKind{}
)

// RegisterProxyKind registers a proxy implementation; called from its package's init. A second
// registration of a type, or an incomplete kind, is a build error of the binary: it panics, as
// database/sql does for a driver registered twice.
func RegisterProxyKind(kind ProxyKind) {
	if kind.Type == "" || kind.New == nil || kind.AddFlags == nil {
		panic(fmt.Sprintf("proxy kind %q registered without its type, constructor or flags", kind.Type))
	}
	proxyKindsMu.Lock()
	defer proxyKindsMu.Unlock()
	if _, dup := proxyKinds[kind.Type]; dup {
		panic(fmt.Sprintf("proxy kind %q registered twice", kind.Type))
	}
	proxyKinds[kind.Type] = kind
}

func registeredProxyKind(typ string) (ProxyKind, bool) {
	proxyKindsMu.RLock()
	defer proxyKindsMu.RUnlock()
	k, ok := proxyKinds[typ]
	return k, ok
}

// AddProxyKindFlags registers the configuration keys of the proxy kind typ, at the place of the
// server's flag list where its own AddFlags was called. A kind the binary does not link is a
// build error: it panics at startup rather than run without its keys.
func AddProxyKindFlags(typ string, flags *pflag.FlagSet, conf *config.Config) {
	k, ok := registeredProxyKind(typ)
	if !ok {
		panic(fmt.Sprintf("proxy kind %q is not linked in this binary (import plugins/proxies)", typ))
	}
	k.AddFlags(flags, conf)
}

// newRegisteredProxy builds a proxy of a registered kind; nil, with an error line, when the
// binary does not link it (a build without plugins/proxies, never the server's).
func (cluster *Cluster) newRegisteredProxy(typ string, placement int, host string) DatabaseProxy {
	k, ok := registeredProxyKind(typ)
	if !ok {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlErr, "Proxy %s of type %s not created: the type is not linked in this binary", host, typ)
		return nil
	}
	return k.New(placement, cluster, host)
}

// What a proxy implementation under plugins/proxies reaches of this package that was not
// exported before its move. Each is the existing helper, never a copy (T2).

// Server states a proxy reads on the cluster's servers (srv.go).
const (
	StateMaster = stateMaster
	StateSlave  = stateSlave
	StateFailed = stateFailed
)

// ProxyHostSuffix is the DNS suffix a proxy constructor appends to the proxy's short name
// (proxyHostSuffix, for a proxy of no child cluster, whose type gets a VM or not: proxyGetsHost).
func (cluster *Cluster) ProxyHostSuffix(prx DatabaseProxy) string {
	return cluster.proxyHostSuffix("", proxyGetsHost(prx))
}

// DockerImageRepository is an image reference without its tag, digest and Docker Hub host
// (dockerImageRepository).
func DockerImageRepository(ref string) string { return dockerImageRepository(ref) }

// DockerMinusRm tells whether the collector-API service templates end a container's run
// arguments with --rm (dockerMinusRm).
func DockerMinusRm() bool { return dockerMinusRm }

// SetMasterForTesting sets the cluster's elected master, for the tests of the packages built over
// this one (the proxies under plugins/proxies), which cannot reach its unexported state. The
// monitor never calls it.
func (cluster *Cluster) SetMasterForTesting(master *ServerMonitor) { cluster.master = master }
