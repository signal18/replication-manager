// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

// openSVCCertFailed reports whether the last p12 load failed.
func (cluster *Cluster) openSVCCertFailed() bool {
	return cluster.openSVCCert.Failed()
}
