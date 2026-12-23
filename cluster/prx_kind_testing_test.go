// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

// The internal tests of this package build proxies of the kinds moved under plugins/proxies,
// whose types they cannot name (the import would be a cycle): through the registry, linked in
// the test binary by the external tests' import of plugins/proxies.

// testBase is the base of any proxy, promoted to the kinds of plugins/proxies, which embed Proxy.
func (p *Proxy) testBase() *Proxy { return p }

// testBaseOf is the base of prx, of whatever kind.
func testBaseOf(prx DatabaseProxy) *Proxy {
	return prx.(interface{ testBase() *Proxy }).testBase()
}

// newTestKindProxy is a zero proxy of the registered kind typ (its Empty, new(<Kind>)) whose base
// set sets, as a literal &<Kind>{Proxy: Proxy{...}} built it before the move: no constructor runs.
func newTestKindProxy(c *Cluster, typ string, set func(b *Proxy)) DatabaseProxy {
	k, ok := registeredProxyKind(typ)
	if !ok {
		panic("proxy kind " + typ + " is not linked in the test binary")
	}
	prx := k.Empty()
	set(testBaseOf(prx))
	return prx
}
