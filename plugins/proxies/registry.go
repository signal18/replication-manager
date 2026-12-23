// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package proxies

import (
	"fmt"
	"sync"

	"github.com/signal18/replication-manager/config"
	"github.com/spf13/pflag"
)

// The proxy kinds (doc/implementation/plugins/proxies/PACKAGE_SPLIT.md). An implementation under
// plugins/proxies/<name> registers its kind at init; the cluster builds its proxies from the
// registry (cluster.newProxyList) and never imports an implementation, so the compiler refuses
// it any use of a concrete type: the common code reaches a proxy through DatabaseProxy and the
// capability interfaces only. The binary links the implementations through
// plugins/proxies/builtin, which the server package imports.

// Kind is one proxy implementation, as its package registers it.
type Kind struct {
	// Type is the proxy type it implements (config.ConstProxyMaxscale...).
	Type string
	// New builds the proxy at the placement-th host of its servers list, in cluster.
	New func(placement int, cluster Cluster, host string) DatabaseProxy
	// Empty is a zero proxy of the kind, as new(<Kind>): its AddFlags registers the kind's
	// configuration keys, and the tests set its base.
	Empty func() DatabaseProxy
}

var (
	kindsMu sync.RWMutex
	kinds   = map[string]Kind{}
)

// RegisterKind registers a proxy implementation; called from its package's init. A second
// registration of a type, or an incomplete kind, is a build error of the binary: it panics, as
// database/sql does for a driver registered twice.
func RegisterKind(kind Kind) {
	if kind.Type == "" || kind.New == nil || kind.Empty == nil {
		panic(fmt.Sprintf("proxy kind %q registered without its type, constructor or flags", kind.Type))
	}
	kindsMu.Lock()
	defer kindsMu.Unlock()
	if _, dup := kinds[kind.Type]; dup {
		panic(fmt.Sprintf("proxy kind %q registered twice", kind.Type))
	}
	kinds[kind.Type] = kind
}

// LookupKind is the registered kind of type typ.
func LookupKind(typ string) (Kind, bool) {
	kindsMu.RLock()
	defer kindsMu.RUnlock()
	k, ok := kinds[typ]
	return k, ok
}

// AddKindFlags registers the configuration keys of the proxy kind typ, at the place of the
// server's flag list where its own AddFlags was called. A kind the binary does not link is a
// build error: it panics at startup rather than run without its keys.
func AddKindFlags(typ string, flags *pflag.FlagSet, conf *config.Config) {
	k, ok := LookupKind(typ)
	if !ok {
		panic(fmt.Sprintf("proxy kind %q is not linked in this binary (import plugins/proxies/builtin)", typ))
	}
	k.Empty().AddFlags(flags, conf)
}
