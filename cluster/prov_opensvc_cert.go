// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"

)

// errOpenSVCCertNotLoaded is returned by the orchestrator secret sink when the cluster's OpenSVC
// p12 could not be loaded: the agent is not called, and the store-behind state names this cause
// instead of a TLS error after a timeout.
var errOpenSVCCertNotLoaded = errors.New("OpenSVC cluster certificate not loaded (WARN0099)")

// openSVCCertFailed reports whether the last p12 load failed.
func (cluster *Cluster) openSVCCertFailed() bool {
	return cluster.openSVCCert.Failed()
}
