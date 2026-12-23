// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//
//	Stephane Varoqui  <svaroqui@gmail.com>
//
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.
package cluster

import (
	"strings"

	"github.com/signal18/replication-manager/utils/version"
)

// What the cluster package keeps of MaxScale since the proxy moved to plugins/proxies/maxscale:
// the reading of maxscale-mode, which the Kubernetes provisioning and the server's binlog
// detection also ask (prov_k8s_prx.go, srv.go), and the setting handlers' push to every proxy
// that has the capability (ReadOnMasterPusher).

// MaxscaleUsesPinloki resolves conf.MxsMode to a concrete legacy/pinloki
// choice. "auto" parses the tag in ProvProxMaxscaleImg via utils/version:
// MaxScale's versioning went from semver (...2.4, 2.5) to calendar-based
// YY.MM (21.06, 22.08...), but every calendar major is far larger than 2, so
// a plain >= "2.5" comparison holds without special-casing the transition.
// An unparseable tag (e.g. "latest", a private-registry name) falls back to
// legacy, same as the explicit legacy mode.
func (cluster *Cluster) MaxscaleUsesPinloki() bool {
	switch cluster.Conf.MxsMode {
	case "pinloki":
		return true
	case "legacy":
		return false
	}

	// registry[:port]/repo/image[:tag]: isolate the last "/"-segment before
	// splitting on ":", so a registry port isn't read as a version tag.
	lastPart := cluster.Conf.ProvProxMaxscaleImg
	if i := strings.LastIndex(lastPart, "/"); i >= 0 {
		lastPart = lastPart[i+1:]
	}
	tag := ""
	if i := strings.LastIndex(lastPart, ":"); i >= 0 {
		tag = lastPart[i+1:]
	}
	v, tokens := version.NewVersionFromString("maxscale", tag)
	if tokens == 0 {
		return false
	}
	return v.GreaterEqual("2.5")
}

// PushMaxscaleReadOnMaster live-patches master_accept_reads on every
// proxy monitored by this cluster that pushes it (ReadOnMasterPusher: MaxScale). See
// PushMasterAcceptReads in plugins/proxies/maxscale for why this is called from the
// proxy-servers-read-on-master setting handlers instead of every
// monitoring tick.
func (cluster *Cluster) PushMaxscaleReadOnMaster() {
	for _, p := range cluster.Proxies {
		if mxs, ok := p.(ReadOnMasterPusher); ok {
			mxs.PushMasterAcceptReads()
		}
	}
}
