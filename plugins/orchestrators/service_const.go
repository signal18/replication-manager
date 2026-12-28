// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package orchestrators

// The facts of a database container every backend renders the same way: where the bundles are
// mounted, the ColumnStore directories and entrypoint, the Galera bootstrap option. The cluster
// package keeps its own names of them as aliases.

// EnginesBundleMount is where the engines bundle is mounted read-only in the database container.
const EnginesBundleMount = "/usr/lib/mysql/plugin-bundle"

// EnginesBundleVolumeDir is the bundle's directory on the service's data volume.
const EnginesBundleVolumeDir = "engines"

// EnginesBundleServerArgs are the server's arguments with the bundle: its plugin directory.
func EnginesBundleServerArgs() string { return "--plugin-dir=" + EnginesBundleMount + "/plugin" }

// EnginesBundleLibraryPath is the database container's LD_LIBRARY_PATH with the bundle.
func EnginesBundleLibraryPath() string { return EnginesBundleMount + "/lib" }

// ColumnstoreEntrypoint starts ColumnStore's processes before the server, then the official
// entrypoint with the same arguments.
const ColumnstoreEntrypoint = "/docker-entrypoint-initdb.d/columnstore_entrypoint"

// ColumnstoreVolumeDir is ColumnStore's storage on the data volume, mounted at
// /var/lib/columnstore; ColumnstoreEtcVolumeDir its configuration, mounted at /etc/columnstore.
const (
	ColumnstoreVolumeDir    = "columnstore"
	ColumnstoreEtcVolumeDir = "columnstore-etc"
)

// ColumnstoreShmSize is the /dev/shm of a ColumnStore node, which holds its BRM.
const ColumnstoreShmSize = "2g"

// XtrabackupBundleMount is where the xtrabackup bundle is mounted in the jobs container.
const XtrabackupBundleMount = "/opt/xtrabackup"

// GaleraBootstrapCommand starts the Galera bootstrap node: the option only, the official
// entrypoints prepend their own server binary to an argument list that starts with an option.
const GaleraBootstrapCommand = "--wsrep_new_cluster"

// BootstrapDRURLKey is the key of the namespace configuration holding the DR replication-manager URL.
const BootstrapDRURLKey = "REPLICATION_MANAGER_URL_DR"
