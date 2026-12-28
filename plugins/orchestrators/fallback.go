// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package orchestrators

// Fallback is what a backend answers for what it does not do: the cluster's not-supported
// answers, whose operation names (the per-kind names of before the interface took the
// description) the API and the logs show. A backend gets it in its seam; a backend that embeds
// it answers every method it does not declare through it.
type Fallback interface {
	Service
	Namespace
	Upgrader
	TestDatabasePreparer
	InstanceReads
	ConfigMaps
	ResourceCaps
	AppRoutes
	HostStatusReader
	Terminal
}
