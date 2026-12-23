// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package wire is the contract between replication-manager and its replication plugins
// (#2015): a long-running process per cluster and plugin that carries a source's changes
// to a target where native replication cannot (ColumnStore applies no row UPDATE or
// DELETE). replication-manager writes the plugin's TOML in the cluster's datadir, starts the
// plugin with its passwords in the environment, reads one Status JSON line per period on
// its stdout and restarts it when it exits; the plugin keeps its position in its State
// file. Standard library only: the plugins are separate Go modules that import it.
package wire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// WireVersion is the version of this contract; a plugin built for another one is refused.
// 2: the plugin applies its checkpoints itself (the CDC core, plugins/replication/cdc), its
// status says what it applied and merged; a plugin of wire 1 only captured.
// 3 (release 4.0.1): the index apply is set-based, column stores accumulate (merge interval 60 s
// by default, 0 refused), the init loads in bulk and reports its progress, apply providers and
// editions; a replication-manager of another release refuses a plugin built for this one, and
// the reverse.
const WireVersion = 3

// BinaryPrefix names a replication plugin binary of the first releases: replplugin-<plugin>.
// Not "plugin-": the log plugin loader takes every plugin-* it finds. A binary named after its
// plugin, repl-<source>-<target>-cdc (REPLICATION_INTERFACE.md), runs as well: replication-manager
// looks for that name first, then this one.
const BinaryPrefix = "replplugin-"

// The environment of a plugin process: the passwords are never in its TOML.
const (
	EnvSourcePassword = "REPMAN_REPLPLUGIN_SOURCE_PASSWORD"
	EnvTargetPassword = "REPMAN_REPLPLUGIN_TARGET_PASSWORD"
	// EnvStatePassword: the password of Config.StateTarget (the child's database), when set
	EnvStatePassword = "REPMAN_REPLPLUGIN_STATE_PASSWORD"
	EnvWireVersion   = "REPMAN_REPLPLUGIN_WIRE_VERSION"
)

// The environment of a plugin for the replication interface (REPLICATION_INTERFACE.md
// "External"): its settings declared by its manifest, each as REPMAN_REPL_SETTING_<NAME>, each
// secret decrypted as REPMAN_REPL_SECRET_<NAME> (<NAME>: the setting's name in upper case, "-"
// as "_"), every run; and for an action it is called with (`<binary> <action> -config <TOML>`,
// the actions its manifest lists), the action, the link and the reason.
const (
	EnvReplSettingPrefix = "REPMAN_REPL_SETTING_"
	EnvReplSecretPrefix  = "REPMAN_REPL_SECRET_"
	EnvReplAction        = "REPMAN_REPL_ACTION"
	EnvReplName          = "REPMAN_REPL_NAME"
	EnvReplReason        = "REPMAN_REPL_REASON"
)

// Endpoint is a database server the plugin connects to.
type Endpoint struct {
	Host string `toml:"host" json:"host"`
	Port int    `toml:"port" json:"port"`
	User string `toml:"user" json:"user"`
	// Database: the database a source of another engine is read from (a PostgreSQL source
	// streams one database); "" for a MariaDB source, which carries every schema
	Database string `toml:"database" json:"database,omitempty"`
	// Kind: the engine of the endpoint when it is not MariaDB or MySQL: "postgresql" (a
	// PostgreSQL destination, repl-mariadb-postgresql-cdc); "" the MySQL protocol
	Kind string `toml:"kind,omitempty" json:"kind,omitempty"`
}

// EndpointKindPostgreSQL is the Kind of a PostgreSQL endpoint.
const EndpointKindPostgreSQL = "postgresql"

// Rule selects the tables a plugin carries: a schema and its tables ("*" or empty: every
// table of the schema).
type Rule struct {
	Schema string   `toml:"schema" json:"schema"`
	Tables []string `toml:"tables" json:"tables"`
}

// Config is a plugin's TOML, <cluster datadir>/replication-plugins/<name>.toml.
type Config struct {
	Plugin  string `toml:"plugin" json:"plugin"` // the binary: replplugin-<plugin>
	Enabled bool   `toml:"enabled" json:"enabled"`
	Mode    string `toml:"mode" json:"mode"` // columnstore: "sql"
	// ServerID: the plugin's binlog client id on the source, unique among its replicas
	ServerID uint32   `toml:"server_id" json:"serverId"`
	Source   Endpoint `toml:"source" json:"source"`
	Target   Endpoint `toml:"target" json:"target"`
	// StateTarget: where a stream destination (Kafka, RabbitMQ) whose target is an app keeps the
	// CDC's own state of its index (the mirror of its documents, their reverse keys, the outbox of a
	// checkpoint): the child's database, the target of the child's own feed; its password in
	// EnvStatePassword. Empty: the target itself (a changelog on the child's database)
	StateTarget *Endpoint `toml:"state_target,omitempty" json:"stateTarget,omitempty"`
	// TargetMembers: every server of a key-value destination spread over several (a cluster of
	// memcache: Target and the other masters), the keys placed by consistent hashing over them
	// (TargetHash); empty, Target alone
	TargetMembers []Endpoint `toml:"target_members,omitempty" json:"targetMembers,omitempty"`
	// TargetTTL: the seconds a key written into a key-value destination (Valkey, Memcached) lives;
	// 0, it never expires
	TargetTTL int `toml:"target_ttl,omitzero" json:"targetTtl,omitempty"`
	// TargetHash: how the keys of a key-value destination are placed over TargetMembers:
	// "ketama" (the default: the MD5 ring of libmemcached's ketama); TargetVnodes, the points of
	// each member on the ring (0: 160)
	TargetHash   string `toml:"target_hash,omitempty" json:"targetHash,omitempty"`
	TargetVnodes int    `toml:"target_vnodes,omitzero" json:"targetVnodes,omitempty"`
	// TargetMemoryMB: the memory of the app the index is written into (its plan), 0 unknown; a
	// destination sizes its write buffers from it (Manticore: the RT table's rt_mem_limit)
	TargetMemoryMB int `toml:"target_memory_mb,omitzero" json:"targetMemoryMb,omitempty"`
	// TargetDiskMB: the disk of the app the index is written into (prov-app-disk-size), 0 unknown;
	// a destination whose SQL does not tell its free space checks the room for a version against
	// it (Manticore: the app's disk less what its tables hold)
	TargetDiskMB int `toml:"target_disk_mb,omitzero" json:"targetDiskMb,omitempty"`
	// TargetTags: the configurator tags in force for the target app's type (prov-<type>-tags,
	// CONFIGURATOR_TYPES.md), filled where the index resolves its target app. A destination applies
	// its DDL tags (Manticore, Elasticsearch) to the tables of a new version only; a change of them
	// on a built index marks it reload required (Applied.DDL), the live table is never altered
	TargetTags []string `toml:"target_tags,omitempty" json:"targetTags,omitempty"`
	// ManticoreSingleTable: a partitioned Manticore index written into one real-time table, not
	// one per partition under a distributed table of its name (the default,
	// replication-plugin-manticore-per-partition): one table took the 16 writers' REPLACEs
	// nearly one at a time (Manticore at 2.5 of its 16 cores, 40k rows/s, a test host, 07/12).
	// Applied when the index's table is made (its init or a reload).
	ManticoreSingleTable bool `toml:"manticore_single_table,omitempty" json:"manticoreSingleTable,omitempty"`
	// ManticoreRTMemLimitMB: each Manticore real-time table's rt_mem_limit in MB
	// (replication-plugin-manticore-rt-mem-limit); 0: a quarter of the app's memory over its partitions
	ManticoreRTMemLimitMB int `toml:"manticore_rt_mem_limit_mb,omitzero" json:"manticoreRtMemLimitMb,omitempty"`
	// TargetFormat: the shape of the stored row, for every destination (the capability table,
	// DestinationFormats): TargetFormatColumns (the row in columns or document fields: SQL,
	// Elasticsearch, Manticore), or a value encoded by the CDC core's one encoder (cdc/encoding.go):
	// TargetFormatJSON, TargetFormatMsgpack, TargetFormatAvro (Valkey, Memcached, Kafka); "" the
	// destination's default
	TargetFormat string `toml:"target_format,omitempty" json:"targetFormat,omitempty"`
	// TargetPayload: what each written value is, for every destination: TargetPayloadRow (the
	// default, also ""), the row itself; TargetPayloadEvent, the change event around it
	// (op, id, table, gtid, ts, row)
	TargetPayload string `toml:"target_payload,omitempty" json:"targetPayload,omitempty"`
	// TargetName: the object a destination writes an index into when it is not the slave table:
	// the Elasticsearch index, the Kafka topic, the RabbitMQ exchange; "" the slave table
	// (lowercased for Elasticsearch; the exchange repman-cdc for RabbitMQ)
	TargetName string `toml:"target_name,omitempty" json:"targetName,omitempty"`
	// TargetRoutingKey: RabbitMQ, the routing key of each message: TargetRoutingKeyTable (the
	// default, also "") the slave table, TargetRoutingKeyID the document id
	TargetRoutingKey string `toml:"target_routing_key,omitempty" json:"targetRoutingKey,omitempty"`
	// TargetSchemaRegistry: Kafka with target_format avro, the URL of a Confluent schema registry:
	// the schema registered there (subject <topic>-value), each value in Confluent's wire format;
	// "" the schema published on <topic>-schema and each value an Avro single-object encoding
	TargetSchemaRegistry string `toml:"target_schema_registry,omitempty" json:"targetSchemaRegistry,omitempty"`
	Rules                []Rule `toml:"rule" json:"rules"`
	BatchSize            int    `toml:"batch_size" json:"batchSize"`
	BatchTimeoutMs       int    `toml:"batch_timeout_ms" json:"batchTimeoutMs"`
	// StartGTID: where the plugin starts when it has no State yet (a ColumnStore child:
	// the GTID of its seed)
	StartGTID string `toml:"start_gtid" json:"startGtid"`
	// MaxPendingMB: the plugin pauses (no more input read, no more binlog read) while the
	// checkpoints waiting to be applied take more than this; 0: 1024
	MaxPendingMB int `toml:"max_pending_mb" json:"maxPendingMb"`
	// InitWriterMemoryMB: the memory an init's writers may take on the target, in MB (repman's
	// replication-plugin-init-writer-memory-mb): the write pool takes at most this over the
	// destination's per-writer cost (InitWriterCoster) writers at once; 0: no bound but the threads
	InitWriterMemoryMB int `toml:"init_writer_memory_mb,omitzero" json:"initWriterMemoryMb,omitempty"`
	// RocksdbCommitRows: the rows per commit of a version's init part loaded into a MyRocks table
	// (repman's replication-plugin-rocksdb-commit-rows: rocksdb_commit_in_the_middle and
	// rocksdb_bulk_load_size on the load's session, given back after); 0 one transaction per part
	RocksdbCommitRows int `toml:"rocksdb_commit_rows,omitzero" json:"rocksdbCommitRows,omitempty"`
	// A checkpoint closes at its period's time or size, whichever is reached first.
	// BatchMB: the size of the binlog's row events in a period; 0: 64
	BatchMB int `toml:"batch_mb" json:"batchMb"`
	// RestoreBatchTimeoutMs, RestoreBatchMB: the period's time and size of the seed's
	// restore (its INSERTs' size), longer than the binlog's for bigger files, fewer LOAD
	// DATA; 0: 30000 and 64. RestoreBatchMB is also the size of one part of an init (a build, a
	// reload: its encoded rows' bytes, whatever the rows' width; the last part smaller), the
	// cutting rule of every build (repman's replication-plugin-restore-batch-gb, in MB here; 0: the
	// default)
	RestoreBatchTimeoutMs int `toml:"restore_batch_timeout_ms" json:"restoreBatchTimeoutMs"`
	RestoreBatchMB        int `toml:"restore_batch_mb" json:"restoreBatchMb"`
	// SpoolMaxMB: the most a build's spool may hold on disk while an init read by one source
	// session (one streamed SELECT) waits for its uploads (repman's replication-plugin-spool-max-gb,
	// in MB here); past it, or past the reserve of its filesystem, the build fails with the reason.
	// 0: no streamed read, one session reads by ranges and pauses between them
	SpoolMaxMB int `toml:"spool_max_mb,omitzero" json:"spoolMaxMb,omitempty"`
	// SortKeyMemoryMB: the memory, in MB, the sort of one init part by its index's sort key may
	// take (repman's replication-plugin-sort-key-memory-mb): a part with more rows than it holds is
	// sorted in runs, each sorted alone (the status says so); 0: SortKeyMemoryMBDefault
	SortKeyMemoryMB int `toml:"sort_key_memory_mb,omitzero" json:"sortKeyMemoryMb,omitempty"`
	// SourceChannel: the target's native replication channel from the same source, which
	// ignores the tables this plugin carries (replicate_ignore_table), "" when none
	SourceChannel string `toml:"source_channel" json:"sourceChannel"`
	// Destination: the destination the plugin applies its checkpoints to (wire 2: the plugin
	// applies them, replication-manager supervises): "columnstore" (also when empty), or the
	// name of an external destination plugin
	Destination string `toml:"destination" json:"destination"`
	// SourceCluster: the cluster of the source server, whose master or replica
	// replication-manager keeps as the source (replication-plugin-source); "" none
	SourceCluster string `toml:"source_cluster" json:"sourceCluster"`
	// MergeIntervalMs: 0, each checkpoint applied to the destination; more, each checkpoint
	// applied to an InnoDB staging on the target, merged into the destination at this period
	MergeIntervalMs int `toml:"merge_interval_ms" json:"mergeIntervalMs"`
	// MergeIntervalMaxMs: the longest merge period the self-tuning may reach (MergePeriodMs: at
	// least MergeSelfTuneFactor times the average merge duration); 0, MergeIntervalMaxDefault
	// seconds; equal to MergeIntervalMs, the self-tuning off
	MergeIntervalMaxMs int `toml:"merge_interval_max_ms" json:"mergeIntervalMaxMs,omitempty"`
	// Indexes: the denormalize mode (CDC_CORE.md "Denormalize"), one index per denormalized
	// table kept up to date from its denormalizing query; none: copy mode only
	Indexes []Index `toml:"index" json:"indexes,omitempty"`
	// SourceKind: the capture of the source. "" reads a MariaDB binlog (the core's own
	// capture); any other value names a capture source the plugin brings (cdc.Source), whose
	// position is its own (State.GTID then holds that source's position, e.g. a log sequence
	// number)
	SourceKind string `toml:"source_kind" json:"sourceKind,omitempty"`
	// SourceOptions: the settings of a capture source, by name, read by that source only
	SourceOptions map[string]string `toml:"source_options" json:"sourceOptions,omitempty"`
	// Threads: the workers that apply an init's rows, one partition each at a time; 0: 2
	Threads int `toml:"threads" json:"threads,omitempty"`
	// RebuildThreads: the partitions a destination rebuilds at once (PartitionMaintainer: the S3
	// archive), its own setting (replication-plugin-rebuild-threads), never Threads: raising the
	// init's workers for another index made several S3 rebuilds run at once, which MariaDB 12.3's
	// S3 engine does not survive; 0: one
	RebuildThreads int `toml:"rebuild_threads,omitzero" json:"rebuildThreads,omitempty"`
	// DDLTimeoutMs: the deadline of one long statement on the target, a pack or convert ALTER, a
	// partition's rebuild, a load table's rebuild (replication-plugin-ddl-timeout); 0: the
	// statement's own default (30 min a rebuild, 10 min a load table's preparation). The target's
	// statements are bounded by their context, never by a driver read timeout: an ALTER FORCE took
	// over 11 min on a test host.
	DDLTimeoutMs int `toml:"ddl_timeout_ms,omitzero" json:"ddlTimeoutMs,omitempty"`
	// SwitchTimeoutMs: the deadline of a version's switch on the target, its RENAME or EXCHANGE
	// waiting for the readers' metadata locks (replication-plugin-switch-timeout); 0: 10 min
	SwitchTimeoutMs int `toml:"switch_timeout_ms,omitzero" json:"switchTimeoutMs,omitempty"`
	// PackThreads: the partitions of a version packed or published at once at its init-end, each
	// written by one session into an Aria table of its own (replication-plugin-pack-threads); 0:
	// Threads. Aria's writes of one server do not add up past a few: 16 at once crawled with the
	// page cache full of dirty pages (a test host, 07/12)
	PackThreads int `toml:"pack_threads,omitzero" json:"packThreads,omitempty"`
	// ThreadsMax: the most micro checkpoints in flight the reader's self-tuning reaches
	// (replication-plugin-threads-max); 0: 4 x threads
	ThreadsMax int `toml:"threads_max,omitzero" json:"threadsMax,omitempty"`
	// NoShadow: a build empties the live table and loads it in place (replication-plugin-reload-shadow
	// false); by default every build loads a new version of the index beside the live one, switched
	// in by one RENAME TABLE (IndexVersions, CDC_S3_STREAM.md)
	NoShadow bool `toml:"no_shadow,omitempty" json:"noShadow,omitempty"`
	// NoPkOrder: a version's partition load tables take several writers at once (a large part's
	// rows of one partition in slices loaded at once), as before (replication-plugin-load-pk-order
	// false); by default each load table has one writer at a time, its rows written in the order
	// they come: its pages land contiguous, and a cold scan reads them with read-ahead
	NoPkOrder bool `toml:"no_pk_order,omitempty" json:"noPkOrder,omitempty"`
	// NoLanes: an init read by several source sessions reads its driving key in order, one range
	// after the other (replication-plugin-init-lanes false); by default it reads lanes of the key at
	// once (one per destination partition of the key's leading column, else equal spans), each in
	// key order (CDC_S3_STREAM.md, "The load speed of a build", 15)
	NoLanes bool `toml:"no_lanes,omitempty" json:"noLanes,omitempty"`
	// PkRebuild: each InnoDB load table of a version is also rebuilt in primary-key order before
	// its exchange (ALTER TABLE ... FORCE, Threads at once, no deadline;
	// replication-plugin-load-pk-rebuild, off by default: a second write of the whole version)
	PkRebuild bool `toml:"pk_rebuild,omitempty" json:"pkRebuild,omitempty"`
	// NoPkOnly: a denormalized index's target keeps one lookup key per joined source table, and its
	// unpack looks the rows a changed key reaches up on the target (replication-plugin-index-pk-only
	// false); by default the target has its primary key only and the publisher resolves those rows
	// on the source (CDC_CORE.md "Denormalize", the PK-only target), unless the index is refused
	// (Status.PkOnlyRefused)
	NoPkOnly bool `toml:"no_pk_only,omitempty" json:"noPkOnly,omitempty"`
	// ColumnstoreVersions: a ColumnStore index builds versions too (replication-plugin-columnstore-versions,
	// on by default since its RENAME swap was tested on MariaDB 12.3.4 with ColumnStore 25.10.8: the
	// readers saw the old or the new table, never none; a view over it follows); off, it builds in
	// place
	ColumnstoreVersions bool `toml:"columnstore_versions,omitempty" json:"columnstoreVersions,omitempty"`
	// ColumnstoreCpimport: a version's init into a ColumnStore table is loaded by cpimport on the
	// database node (replication-plugin-columnstore-cpimport, off by default): the rows streamed
	// over TCP to the jobs of the child's server (CDC_CORE.md, "The cpimport loader"), not LOAD DATA
	ColumnstoreCpimport bool `toml:"columnstore_cpimport,omitempty" json:"columnstoreCpimport,omitempty"`
	// CpimportBind, CpimportPorts: the address the plugin's cpimport receivers listen on
	// (replication-manager's bind-address) and the ports they may take, comma separated
	// (scheduler-db-servers-sender-ports, the range the database nodes reach replication-manager
	// on); none: a port the system chooses
	CpimportBind  string `toml:"cpimport_bind,omitempty" json:"cpimportBind,omitempty"`
	CpimportPorts string `toml:"cpimport_ports,omitempty" json:"cpimportPorts,omitempty"`
	// S3Compression: the COMPRESSION_ALGORITHM of the tables moved to S3 (replication-plugin-s3-compression):
	// zlib (empty) or none
	S3Compression string `toml:"s3_compression,omitempty" json:"s3Compression,omitempty"`
	// SchemaMap: the apply end of a stream writes the tables of a source schema into another
	// database (source schema -> destination schema; replication-plugin-feed-schema-map): every
	// checkpoint's manifest is mapped as it is read (MapManifestSchemas). A DDL's statement text is
	// not rewritten: its default schema is. The CDC's own tables (cdc_*) are never mapped.
	SchemaMap map[string]string `toml:"schema_map" json:"schemaMap,omitempty"`
	// Role: "" capture and apply in this process (the default); RoleCapture publishes into the
	// transport only (no target); RoleApply reads the transport only (no source connection):
	// the two ends of a stream that travels between replication-manager instances
	Role string `toml:"role" json:"role,omitempty"`
	// Transport: "" the local-disk queue (the default); TransportS3 a bucket prefix (S3)
	Transport string `toml:"transport" json:"transport,omitempty"`
	// S3: where the stream lives with TransportS3; the keys come in the environment
	// (EnvS3AccessKey...) and are renewed by InputS3Credentials frames, never in this file
	S3 S3Stream `toml:"s3" json:"s3,omitempty"`
}

// The values of Config.TargetFormat (the shape of the stored row) and Config.TargetPayload.
const (
	TargetFormatColumns = "columns" // the row written into columns (fields of a document)
	TargetFormatJSON    = "json"
	TargetFormatMsgpack = "msgpack"
	TargetFormatAvro    = "avro"
	TargetPayloadRow    = "row"
	TargetPayloadEvent  = "event"
)

// The kinds of destination of the capability table (DestinationKindOf).
const (
	DestinationKindSQL           = "sql" // InnoDB, Aria, ColumnStore, DuckDB, S3, PostgreSQL...
	DestinationKindValkey        = "valkey"
	DestinationKindMemcached     = "memcached"
	DestinationKindKafka         = "kafka"
	DestinationKindElasticsearch = "elasticsearch"
	DestinationKindManticore     = "manticore"
	DestinationKindRabbitMQ      = "rabbitmq"
	DestinationKindClickHouse    = "clickhouse"
)

// The values of Config.TargetRoutingKey (RabbitMQ): the routing key of each message.
const (
	TargetRoutingKeyTable = "table" // the slave table (the default, also "")
	TargetRoutingKeyID    = "id"    // the document id
)

// DestinationFormats is the capability table of the CDC core, the one place that says which
// target_format a kind of destination writes (Allowed, the default first) and which target_payload
// it takes. Planned: formats of the decided design not built yet, refused with that reason (a SQL
// table of two columns, the document id and the encoded value; a Valkey hash per document).
type DestinationFormats struct {
	Allowed  []string
	Planned  []string
	Payloads []string
}

var destinationFormats = map[string]DestinationFormats{
	DestinationKindSQL:           {Allowed: []string{TargetFormatColumns, TargetFormatJSON, TargetFormatMsgpack, TargetFormatAvro}, Payloads: []string{TargetPayloadRow, TargetPayloadEvent}},
	DestinationKindValkey:        {Allowed: []string{TargetFormatJSON, TargetFormatMsgpack, TargetFormatAvro, TargetFormatColumns}, Payloads: []string{TargetPayloadRow, TargetPayloadEvent}},
	DestinationKindMemcached:     {Allowed: []string{TargetFormatJSON, TargetFormatMsgpack, TargetFormatAvro}, Payloads: []string{TargetPayloadRow, TargetPayloadEvent}},
	DestinationKindKafka:         {Allowed: []string{TargetFormatJSON, TargetFormatMsgpack, TargetFormatAvro}, Payloads: []string{TargetPayloadRow, TargetPayloadEvent}},
	DestinationKindRabbitMQ:      {Allowed: []string{TargetFormatJSON, TargetFormatMsgpack, TargetFormatAvro}, Payloads: []string{TargetPayloadRow, TargetPayloadEvent}},
	DestinationKindElasticsearch: {Allowed: []string{TargetFormatColumns}, Payloads: []string{TargetPayloadRow, TargetPayloadEvent}},
	DestinationKindManticore:     {Allowed: []string{TargetFormatColumns}, Payloads: []string{TargetPayloadRow}},
	DestinationKindClickHouse:    {Allowed: []string{TargetFormatColumns}, Payloads: []string{TargetPayloadRow}},
}

// DestinationKindOf is the kind of destination of an index's target engine ("" InnoDB): a product
// of its own (valkey or redis, memcached, kafka, elasticsearch, manticore, rabbitmq, clickhouse),
// else a SQL engine.
func DestinationKindOf(engine string) string {
	switch e := strings.ToLower(strings.TrimSpace(engine)); e {
	case "valkey", "redis":
		return DestinationKindValkey
	case DestinationKindMemcached, DestinationKindKafka, DestinationKindElasticsearch, DestinationKindManticore, DestinationKindRabbitMQ, DestinationKindClickHouse:
		return e
	}
	return DestinationKindSQL
}

// FormatsOf is the capability table's line of a kind of destination.
func FormatsOf(kind string) DestinationFormats { return destinationFormats[kind] }

// ResolveTargetFormat is the format a destination of kind writes for a target_format value: its
// default for "", the value when the table allows it, else an error listing the allowed ones.
func ResolveTargetFormat(kind, v string) (string, error) {
	caps, ok := destinationFormats[kind]
	if !ok {
		return "", fmt.Errorf("target-format: unknown destination kind %q", kind)
	}
	f := strings.ToLower(strings.TrimSpace(v))
	if f == "" {
		return caps.Allowed[0], nil
	}
	for _, a := range caps.Allowed {
		if f == a {
			return f, nil
		}
	}
	for _, p := range caps.Planned {
		if f == p {
			return "", fmt.Errorf("target-format %q on a %s destination is not built yet: %s", v, kind, strings.Join(caps.Allowed, ", "))
		}
	}
	return "", fmt.Errorf("target-format %q on a %s destination: one of %s", v, kind, strings.Join(caps.Allowed, ", "))
}

// RefuseStoreEngine says why an index's target engine cannot hold the key-value shape (a SQL
// destination with target_format json, msgpack or avro) or the changelog (target_payload event):
// both need a primary key and transactions; "" when it can.
func RefuseStoreEngine(engine string) string {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "", "innodb", "aria", "rocksdb", "myrocks", "tidesdb", "postgresql":
		return ""
	}
	return fmt.Sprintf("target-engine %s: the key-value shape and the changelog need a keyed, transactional engine (InnoDB, Aria, RocksDB, TidesDB, PostgreSQL)", engine)
}

// SortKeyMemoryMBDefault: the memory, in MB, the sort of one init part may take when
// sort_key_memory_mb is not set (about 8M rows at once, a 1 GB part of rows of 130 bytes)
const SortKeyMemoryMBDefault = 256

// SortKeyMax: the most columns a sort key names
const SortKeyMax = 8

// SortKeyColumns are the columns of a sort_key value (separated by commas or spaces), nil for "".
func SortKeyColumns(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}

// SortKeyRefusal says why an index on engine cannot take a sort key (CDC_CORE.md "The sort key of
// a version"), "" when it can. The column stores take it: ColumnStore (a string of 9 characters or
// more goes into a dictionary that deduplicates a value only when it comes back close by, and each
// extent's min and max eliminate it from a scan), DuckDB (each row group's dictionary, run-length
// encoding and min and max), S3 and packed Aria (their compressed blocks). Refused: an engine
// clustered on its primary key (InnoDB, RocksDB, TidesDB, PostgreSQL's index), whose load in another
// order costs random inserts for no gain; Aria (a heap without compression: nothing to gain);
// ClickHouse, which sorts every insert by its table's own ORDER BY; an app (Elasticsearch, Kafka,
// Valkey, Memcached, Manticore, RabbitMQ), which takes documents, not a table's parts. An empty
// engine is the destination's default, a row store: refused, give the target engine.
func SortKeyRefusal(engine string) string {
	switch e := strings.ToLower(strings.TrimSpace(engine)); e {
	case "columnstore", "duckdb", "s3", EngineAriaPacked:
		return ""
	case "":
		return "sort-key: give the index's target-engine (columnstore, duckdb, s3, aria-packed): the default engine is a row store"
	case "innodb", "rocksdb", "myrocks", "tidesdb", "postgresql":
		return fmt.Sprintf("sort-key on %s: its rows are stored in primary-key order, loaded in another order they cost random inserts for no gain (a column store takes it: columnstore, duckdb, s3, aria-packed)", engine)
	case "aria":
		return "sort-key on aria: a heap without compression gains nothing from a sorted load (a column store takes it: columnstore, duckdb, s3, aria-packed)"
	case DestinationKindClickHouse:
		return "sort-key on clickhouse: ClickHouse sorts every insert by its table's own ORDER BY (the index's primary key)"
	default:
		if DestinationKindOf(e) != DestinationKindSQL {
			return fmt.Sprintf("sort-key on %s: an app takes documents, not a table's sorted parts", engine)
		}
		return fmt.Sprintf("sort-key on %s: a column store only (columnstore, duckdb, s3, aria-packed)", engine)
	}
}

// ResolveTargetPayload is the payload a destination of kind writes for a target_payload value
// ("" row), or an error listing the ones it takes.
func ResolveTargetPayload(kind, v string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(v))
	if p == "" {
		p = TargetPayloadRow
	}
	if p != TargetPayloadRow && p != TargetPayloadEvent {
		return "", fmt.Errorf("target-payload %q: row (the default) or event", v)
	}
	for _, a := range destinationFormats[kind].Payloads {
		if a == p {
			return p, nil
		}
	}
	return "", fmt.Errorf("target-payload %q on a %s destination is not built yet: %s", v, kind, strings.Join(destinationFormats[kind].Payloads, ", "))
}

// S3Stream is a stream's place in a bucket. EnsureBucket: the bucket is made when missing (a
// provider with its own keys; a storage reached with the Cloud18 SSO delivers its bucket).
type S3Stream struct {
	Endpoint     string `toml:"endpoint" json:"endpoint,omitempty"`
	Region       string `toml:"region" json:"region,omitempty"`
	Bucket       string `toml:"bucket" json:"bucket,omitempty"`
	Prefix       string `toml:"prefix" json:"prefix,omitempty"`
	EnsureBucket bool   `toml:"ensure_bucket" json:"ensureBucket,omitempty"`
}

// S3SubscribersDir is the folder, under a stream's prefix, of its subscriber objects:
// <prefix>/subscribers/<subscriber uri>/<subscriber cluster>.
const S3SubscribersDir = "subscribers"

// S3Subscriber is what the destination replication-manager of a stream writes in the bucket
// at the stream's cadence: who it is, its public address, and its replication row for the link
// (Replication: the JSON of the link as its servers JSON carries it: running states, lag, GTID
// applied, last error, plugin type, label, transport), the time it was written. No secret.
type S3Subscriber struct {
	URI          string          `json:"uri"`
	Cluster      string          `json:"cluster"`
	Server       string          `json:"server,omitempty"`    // the destination master, as its replication-manager names it (host:port)
	Flavor       string          `json:"flavor,omitempty"`    // its engine (utils/version flavor), for its icon
	DBVersion    json.RawMessage `json:"dbVersion,omitempty"` // its engine's version, as its servers JSON carries it
	APIPublicURL string          `json:"apiPublicUrl,omitempty"`
	Account      string          `json:"account,omitempty"`
	AppliedSeq   int64           `json:"appliedSeq"`
	Replication  json.RawMessage `json:"replication,omitempty"`
	Time         string          `json:"time"` // RFC 3339, when written
	// Stopped: the reader was stopped on purpose by its own replication-manager (its feed
	// switched off), the stream's STOP SLAVE: its threads read No, without an error. Its object
	// is still written at the checkpoint interval
	Stopped bool `json:"stopped,omitempty"`
	// Stream: the index stream it reads (the publish's all, or an index of the destination);
	// Index: that index as the destination defines it (table mode), so the publisher captures it
	Stream string `json:"stream,omitempty"`
	Index  *Index `json:"index,omitempty"`
	// Reset: a request of the reader for the stream to restart from zero (its id), until the
	// publisher's reset marker names it (CDC_S3_STREAM.md)
	Reset string `json:"reset,omitempty"`
}

const (
	RoleCapture = "capture"
	RoleApply   = "apply"
	TransportS3 = "s3"
)

// The S3 keys of a stream, in the plugin's environment only (F9, F10)
const (
	EnvS3AccessKey    = "REPMAN_REPLPLUGIN_S3_ACCESS_KEY"
	EnvS3SecretKey    = "REPMAN_REPLPLUGIN_S3_SECRET_KEY"
	EnvS3SessionToken = "REPMAN_REPLPLUGIN_S3_SESSION_TOKEN"
)

// InputS3Credentials is the frame on the plugin's stdin that renews the stream's short-lived
// S3 keys (a storage reached with the Cloud18 SSO): its payload an S3Credentials JSON.
const InputS3Credentials = "s3-credentials"

// InputStreamCap is the frame on a publisher's stdin that sets its stream's cap
// (CDC_S3_STREAM.md, the bounded stream): its payload a StreamCap JSON. replication-manager
// sends it when the publisher starts and whenever the cap changes, the plugin never restarted.
const InputStreamCap = "stream-cap"

// StreamCap is the cap of a published stream, from the source's binary log purge settings:
// past MaxBytes of checkpoints, or for a checkpoint older than MaxAgeSeconds, the publisher
// deletes its oldest checkpoints, whole, the newest always kept. 0: no bound on that axis.
type StreamCap struct {
	MaxBytes      int64 `json:"maxBytes"`
	MaxAgeSeconds int64 `json:"maxAgeSeconds"`
}

// S3Credentials is the payload of an InputS3Credentials frame.
type S3Credentials struct {
	AccessKey    string `json:"accessKey"`
	SecretKey    string `json:"secretKey"`
	SessionToken string `json:"sessionToken,omitempty"`
}

// S3StreamManifest is the object <prefix>/stream.json the capture writes at its start: the
// table-mode indexes it publishes, which the apply end of the stream takes as its own (the
// consumer can not read the source).
type S3StreamManifest struct {
	Wire      int     `json:"wire"`
	Cluster   string  `json:"cluster,omitempty"`
	Indexes   []Index `json:"indexes"`
	UpdatedAt string  `json:"updatedAt"`
}

// Index is one denormalization: the denormalizing query, run on the source, and the
// denormalized table it fills on the target. The query's source tables and their primary keys
// are derived from the query's result (each column's original table and column); the
// denormalized table carries the primary key columns of every source table, its own primary
// key.
type Index struct {
	Name string `toml:"name" json:"name"`
	SQL  string `toml:"sql" json:"sql"`
	// Generation: when replication-manager added the index; part of its id when set (indexID): an
	// index removed and added again is a new one, its init runs again
	Generation int64  `toml:"generation" json:"generation,omitempty"`
	Schema     string `toml:"slave_schema" json:"slaveSchema"`
	Table      string `toml:"slave_table" json:"slaveTable"`
	// MaxKeysPerBatch: the keys one unpack restricts the query to; more are split across
	// unpacks, never dropped; 0: 10000
	MaxKeysPerBatch int `toml:"max_keys_per_batch" json:"maxKeysPerBatch"`
	// Mode: "index" (also when empty), the denormalizing query SQL; "table", the source tables
	// of Tables copied as they are, keyed on their primary key, each into
	// <slave_schema>.<its name> (Table, when one table only, renames it)
	Mode   string   `toml:"mode" json:"mode,omitempty"`
	Tables []string `toml:"tables" json:"tables,omitempty"`
	// Init: where the first fill comes from. "select" (also when empty): SELECT on a consistent
	// snapshot of the source, range by range, the delta from the snapshot's @@gtid_current_pos;
	// "backup" (table mode only): the split dump of BackupDir, chunk by chunk, the delta from
	// its metadata's GTID
	Init      string `toml:"init" json:"init,omitempty"`
	BackupDir string `toml:"backup_dir" json:"backupDir,omitempty"`
	// RangeStep: the rows of one range of a select init (table mode: by primary key); 0: 10000
	RangeStep int `toml:"range_step" json:"rangeStep,omitempty"`
	// The partitioning of the destination, when the destination needs it: PartitionColumn a
	// DATE, DATETIME or TIMESTAMP column of the result, PartitionPeriod day, week (ISO, from
	// Monday), month or year; PartitionsAhead the partitions kept after the current one (0: 3)
	PartitionColumn string `toml:"partition_column" json:"partitionColumn,omitempty"`
	PartitionPeriod string `toml:"partition_period" json:"partitionPeriod,omitempty"`
	PartitionsAhead int    `toml:"partitions_ahead" json:"partitionsAhead,omitempty"`
	// PartitionPurgeAfterDays: 0 (off), or the partitions whose whole range ended more than this
	// many days ago are dropped, and the rows older than that horizon are no longer written
	PartitionPurgeAfterDays int `toml:"partition_purge_after_days" json:"partitionPurgeAfterDays,omitempty"`
	// TargetEngine: the destination table's engine on its target (InnoDB, Aria, S3, DuckDB,
	// as the destination takes them), "" the destination's default; Engine is its alias
	TargetEngine string `toml:"target_engine" json:"targetEngine,omitempty"`
	// ShadowReloadEngine: the engine a new version is loaded in, each table moved to the target
	// engine before the switch (shadow-reload-engine); empty, the target engine
	ShadowReloadEngine string `toml:"shadow_reload_engine,omitempty" json:"shadowReloadEngine,omitempty"`
	Engine             string `toml:"engine" json:"-"`
	// SortKey: the columns (of the index's rows, separated by commas) each part of a version's
	// init is sorted by before it is written (sort-key, CDC_CORE.md "The sort key of a version");
	// "" the rows go in the order the source gives them (its primary key's). A column store only
	// (SortKeyRefusal); the live stream is not sorted.
	SortKey string `toml:"sort_key,omitempty" json:"sortKey,omitempty"`
	// DocID: the index mode's rows carry a document id (DocIDColumn), a 64-bit number computed
	// from the row's primary key, the same in every destination (CDC_CORE.md, "The document id of
	// an index"); nil: off, as an index stored before it existed. Set, it is part of the index's
	// id: turning it on or off is a new index, filled again by its init.
	DocID *bool `toml:"doc_id,omitempty" json:"docId,omitempty"`
	// SharedTable, Slice: an index that fills one slice of a table several indexes fill (its Table
	// is the slice's own, <t>_s<slice>): the shared front <t> replication-manager makes and its
	// slice id. A destination that changes what its slice's table reads (the S3 plugin's repoint,
	// its version switch) repoints the shared front's partitions of its slice too
	// (dbhelper.RepointSharedFrontSlice) before dropping a table the front may read. "" and 0: none
	SharedTable string `toml:"shared_table,omitempty" json:"sharedTable,omitempty"`
	Slice       int    `toml:"slice,omitzero" json:"slice,omitempty"`
}

// EngineAriaPacked is the target engine of packed Aria: per-partition Aria tables packed by
// aria_pack (read-only, compressed) behind a Spider front, written by the S3 destination's
// per-partition path (CDC_S3_STREAM.md, "Packed Aria, per partition")
const EngineAriaPacked = "aria-packed"

// DocIDColumn is the column of an index's document id, the last of its destination table.
const DocIDColumn = "replication_manager_doc_id"

// DocIDOn: the index carries a document id (index mode only: a table copy keeps its own key).
func (i Index) DocIDOn() bool { return i.DocID != nil && *i.DocID && !i.TableMode() }

// TargetEngineName is the index's target_engine, or its alias engine.
func (i Index) TargetEngineName() string {
	if i.TargetEngine != "" {
		return i.TargetEngine
	}
	return i.Engine
}

// Index modes and init sources.
const (
	IndexModeIndex = "index"
	IndexModeTable = "table"
	InitSelect     = "select"
	InitBackup     = "backup"
)

// TableMode: the index copies tables as they are.
func (i Index) TableMode() bool { return strings.EqualFold(i.Mode, IndexModeTable) }

// IndexStream: the link keeps denormalized indexes only (index mode, no rules' copy). An index is
// a stream, not replicated (CDC_CORE.md "An index is a stream, a copy is replicated"): its apply
// writes out of the target's binary log (sql_log_bin=0), and each server of the child that keeps
// the index does it through its own link, its own reader and position. A copy of the source's
// tables (the rules, or an index in table mode) keeps the binary log on: the target's replicas
// follow the copy by their replication, whatever the source's engine (a PostgreSQL source too).
func (c *Config) IndexStream() bool {
	if len(c.Indexes) == 0 || len(c.Rules) > 0 {
		return false
	}
	for _, idx := range c.Indexes {
		if idx.TableMode() {
			return false
		}
	}
	return true
}

// TargetNoBinlog: the link's target sessions run sql_log_bin=0 (IndexStream), only when its target
// is a server with a binary log: a MariaDB or MySQL server (the SQL destinations). An app the index
// is written into over the MySQL protocol (Manticore: "Unknown session variable 'sql_log_bin'",
// every apply failed and its init never ended, 07/12) has none: its sessions set nothing.
func (c *Config) TargetNoBinlog() bool {
	return c.IndexStream() && !c.TargetIsApp()
}

// DDLTimeout is DDLTimeoutMs, def when it is not set.
func (c *Config) DDLTimeout(def time.Duration) time.Duration {
	if c.DDLTimeoutMs > 0 {
		return time.Duration(c.DDLTimeoutMs) * time.Millisecond
	}
	return def
}

// DefaultSwitchTimeout: a switch's deadline when SwitchTimeoutMs is not set.
const DefaultSwitchTimeout = 10 * time.Minute

// SwitchTimeout is SwitchTimeoutMs, DefaultSwitchTimeout when it is not set.
func (c *Config) SwitchTimeout() time.Duration {
	if c.SwitchTimeoutMs > 0 {
		return time.Duration(c.SwitchTimeoutMs) * time.Millisecond
	}
	return DefaultSwitchTimeout
}

// TargetIsApp: the link writes into an app over the MySQL protocol (Manticore), not into a
// MariaDB or MySQL server: an index whose destination kind is not SQL.
func (c *Config) TargetIsApp() bool {
	for _, idx := range c.Indexes {
		if DestinationKindOf(idx.TargetEngine) != DestinationKindSQL {
			return true
		}
	}
	return false
}

// CheckModes refuses a link that mixes a copy (rules, or an index in table mode) with an index in
// index mode: the link's sessions set sql_log_bin once, when they open, from the link's mode
// (IndexStream), and a checkpoint is applied in one transaction, inside which MariaDB refuses to
// change sql_log_bin. replication-manager writes each index its own link (one index per TOML) and
// the rules' copy in the child's own TOML, so only a link written by hand can mix them.
func (c *Config) CheckModes() error {
	var copies, indexes []string
	if len(c.Rules) > 0 {
		copies = append(copies, "the rules' copy")
	}
	for _, idx := range c.Indexes {
		if idx.TableMode() {
			copies = append(copies, "index "+idx.Name+" (table mode)")
		} else {
			indexes = append(indexes, "index "+idx.Name)
		}
	}
	if len(copies) > 0 && len(indexes) > 0 {
		return fmt.Errorf("%s and %s in one link: a copy is applied with the binary log on (the target's replicas follow it), an index out of it (each server keeps its own); give each its own link",
			strings.Join(copies, ", "), strings.Join(indexes, ", "))
	}
	return nil
}

// MergedPath is the file the plugin records the last merge of its staging in.
func MergedPath(configPath string) string {
	return strings.TrimSuffix(configPath, filepath.Ext(configPath)) + ".merged.json"
}

// Tables lists the rules' tables as schema.table; ok false when a rule takes a whole
// schema (no exact list then).
func (c *Config) Tables() (tables []string, ok bool) {
	for _, r := range c.Rules {
		if len(r.Tables) == 0 {
			return nil, false
		}
		for _, t := range r.Tables {
			if t == "*" {
				return nil, false
			}
			tables = append(tables, r.Schema+"."+t)
		}
	}
	return tables, true
}

// Matches tells whether a rule selects schema.table.
func (c *Config) Matches(schema, table string) bool {
	if IsCDCTable(schema, table) {
		return false // the CDC's own tables are never captured (CDC_CORE.md, the tables of the CDC)
	}
	for _, r := range c.Rules {
		if !strings.EqualFold(r.Schema, schema) {
			continue
		}
		if len(r.Tables) == 0 {
			return true
		}
		for _, t := range r.Tables {
			if t == "*" || strings.EqualFold(t, table) {
				return true
			}
		}
	}
	return false
}

// CDCSchema holds the CDC's own tables on a target, beside replication-manager's other tables:
// the position of each reader (CDCPositionTable) and the intermediate tables of each index, every
// one named CDCTablePrefix<index>_<destination schema>_<destination table>_<role> (CDC_CORE.md).
const (
	CDCSchema        = "replication_manager_schema"
	CDCTablePrefix   = "cdc_"
	CDCPositionTable = "cdc_position"
	// StreamAll: the default stream, the whole table pattern with no index named (config's
	// ReplicationStreamAll)
	StreamAll = "all"
)

// IsCDCTable says whether schema.table is one of the CDC's own tables: never captured, never
// replicated by a child's channel (its wild ignore rule CDCSchema.cdc\_%).
func IsCDCTable(schema, table string) bool {
	return strings.EqualFold(schema, CDCSchema) && len(table) >= len(CDCTablePrefix) && strings.EqualFold(table[:len(CDCTablePrefix)], CDCTablePrefix)
}

// CountCheckpoint adds a published checkpoint of n bytes to the State's counters.
func (s *State) CountCheckpoint(n int64) {
	s.LastCheckpointBytes = n
	s.PublishedBytes += n
}

// Plugin states, in Status.State.
const (
	StateStarting = "starting"
	StateRunning  = "running"
	StateError    = "error"
	// StateNeedsInit: the source can no longer give the changes from the feed's position (its
	// retained log was released, or dropped at its bound): the feed stays stopped until a new
	// initial load (State.NeedsInit)
	StateNeedsInit = "needs_init"
)

// Status is one line of a plugin's stdout, printed every batch period and on an error.
type Status struct {
	Wire       int    `json:"wire"`
	Time       string `json:"time"`
	State      string `json:"state"`
	GTID       string `json:"gtid"`       // the last source transaction applied to the target
	LagSeconds int64  `json:"lagSeconds"` // now minus the source time of that transaction
	Inserts    int64  `json:"inserts"`    // rows, since the plugin started
	Updates    int64  `json:"updates"`
	Deletes    int64  `json:"deletes"`
	Truncates  int64  `json:"truncates,omitempty"` // tables emptied by a capture source's TRUNCATE
	Skipped    int64  `json:"skipped"`             // rows of tables no rule selects
	// Packed: rows of an index's source tables, recorded in a micro_checkpoint_pack
	Packed int64 `json:"packed,omitempty"`
	// IndexesReady: the indexes whose init is done
	IndexesReady []string `json:"indexesReady,omitempty"`
	// Versions: the versions of each destination table (current, building, old), as the apply
	// recorded them; VersionNote: the last version dropped or aborted, with the reason
	Versions    []IndexVersions `json:"versions,omitempty"`
	VersionNote string          `json:"versionNote,omitempty"`
	// VersionWaiting: a version's build waits for free space on the target, with the reason
	// (WARN0378), "" none
	VersionWaiting string `json:"versionWaiting,omitempty"`
	// InFlight: the micro checkpoints in flight the reader's self-tuning holds now: what it loads
	// at once, and what its publisher may cut ahead of it
	InFlight int `json:"inFlight,omitempty"`
	// PushInFlight: the checkpoint uploads the publisher's self-tuning runs at once now
	PushInFlight int `json:"pushInFlight,omitempty"`
	// SourceReaders: the sessions the last init read its source with; SourceReadNote: why one only
	// when more were asked (the source refused the lock step: its BACKUP privilege), "" none
	SourceReaders  int    `json:"sourceReaders,omitempty"`
	SourceReadNote string `json:"sourceReadNote,omitempty"`
	// SourceLanes: the lanes the last init's readers read at once (one per destination partition,
	// or equal spans of the driving key: CDC_S3_STREAM.md, "The load speed of a build", 15); 0 one
	SourceLanes int `json:"sourceLanes,omitempty"`
	// Stages: the time each stage of a build took since the plugin started (busy time summed over
	// the goroutines running it, and its count): where a build's time goes (CDC_S3_STREAM.md, "The
	// load speed of a build")
	Stages []StageTime `json:"stages,omitempty"`
	// ReloadRequired: per index (its name), why its build was dropped and built again from scratch
	// (a version a stop interrupted: never resumed), until a new version of its table starts
	ReloadRequired map[string]string `json:"reloadRequired,omitempty"`
	// PkOnlyRefused: per index (its name), why its target keeps one lookup key per joined source
	// table although replication-plugin-index-pk-only is on (a join the source cannot resolve, a
	// foreign key without an index on the source)
	PkOnlyRefused map[string]string `json:"pkOnlyRefused,omitempty"`
	// SortKeyNotes: per index (its name), why the parts of its current build are not all sorted
	// whole by its sort key (a part over the sort's memory sorted in runs, a column not in its
	// rows), until its next build starts (WARN0385)
	SortKeyNotes map[string]string `json:"sortKeyNotes,omitempty"`
	// StoreNotes: per destination table, a repair the store destination made of itself in the
	// last StoreNoteHold (Memcached: its schema key evicted, written again from the reader's copy)
	// (WARN0386)
	StoreNotes map[string]string `json:"storeNotes,omitempty"`
	// StoreLost: per index (its name), why its store lost it and the reader cannot repair it (a
	// store flushed or restarted empty, a Memcached schema key evicted with no copy of it):
	// replication-manager reloads the index (WARN0387)
	StoreLost map[string]string `json:"storeLost,omitempty"`
	// StreamGaps: per index (its name), a checkpoint of its live stream that is gone and the
	// version built beside that replaces the stream: waiting for it, or replaced by reload in the
	// last StreamGapHold (WARN0388)
	StreamGaps map[string]string `json:"streamGaps,omitempty"`
	// Inits: the inits of this run, each destination table's rows read from the source so far
	// against the source's estimate (its driving table's statistics, approximate), done or not
	Inits []InitProgress `json:"inits,omitempty"`
	// Builds: each version being built, as its reader sees it (its phase, the rows loaded into
	// it, its checkpoints applied and waiting): the progress of a build or a reload
	Builds      []BuildProgress `json:"builds,omitempty"`
	Error       string          `json:"error,omitempty"`
	Description string          `json:"description,omitempty"`
	// LastDDL: the last DDL read on the source since the plugin started, which no checkpoint
	// carries: the destination keeps the table's old structure
	LastDDL string `json:"lastDdl,omitempty"`
	// DocIDCollisions: the document id collisions found since the plugin started (two rows of
	// different keys with one id), newest last, at most MaxDocIDCollisions: each names the index,
	// the id and the keys
	DocIDCollisions []string `json:"docIdCollisions,omitempty"`
	// the apply: the last checkpoint applied (to the destination, or to the staging with a
	// merge interval) and its GTID, the error it retries, the checkpoints waiting
	AppliedSeq  int64  `json:"appliedSeq"`
	AppliedGTID string `json:"appliedGtid,omitempty"`
	ApplyError  string `json:"applyError,omitempty"`
	PendingMB   int64  `json:"pendingMb"`
	// the merge of the staging (merge_interval_ms > 0): the checkpoint and GTID it holds up
	// to, when it ended (RFC 3339), how long it took, when the next one is due
	MergedSeq   int64  `json:"mergedSeq,omitempty"`
	MergedGTID  string `json:"mergedGtid,omitempty"`
	MergedAt    string `json:"mergedAt,omitempty"`
	MergeTookMs int64  `json:"mergeTookMs,omitempty"`
	NextMergeAt string `json:"nextMergeAt,omitempty"`
	// the self-tuning of the merge period (MergePeriodMs): the moving average of the merge
	// durations, the period the next merge waits (from the end of the last one), the maximum it
	// may reach, and whether the merges cannot keep up at that maximum (the staging grows)
	MergeAvgMs         int64 `json:"mergeAvgMs,omitempty"`
	MergePeriodMs      int64 `json:"mergePeriodMs,omitempty"`
	MergeIntervalMaxMs int64 `json:"mergeIntervalMaxMs,omitempty"`
	MergeBehind        bool  `json:"mergeBehind,omitempty"`
	// a capture source (Config.SourceKind): its kind, what it makes the source server keep
	// for the feed (a PostgreSQL slot's retained WAL) and its bound, and a warning about the
	// source's settings ("" none)
	SourceKind          string `json:"sourceKind,omitempty"`
	SourceRetainedMB    int64  `json:"sourceRetainedMb,omitempty"`
	SourceRetainedMaxMB int64  `json:"sourceRetainedMaxMb,omitempty"`
	SourceWarning       string `json:"sourceWarning,omitempty"`
	// InitialLoad: the initial load runs (a capture source), the tables it copied so far
	InitialLoad       bool  `json:"initialLoad,omitempty"`
	InitialLoadTables int64 `json:"initialLoadTables,omitempty"`
	// SourceStatements: the last statements the capture source ran on the source server
	// that change it (a publication, a slot created or dropped), oldest first, at most
	// MaxSourceStatements: replication-manager logs each one (F11)
	SourceStatements []string `json:"sourceStatements,omitempty"`
	// the stream (CDC_CORE.md "The S3 stream", #2473): the checkpoint bytes written into the
	// transport (capture) or read from it (apply) since the plugin started, the last checkpoint
	// published, the checkpoints published and not applied yet (apply end), the initial copy's
	// start and end (RFC 3339, from the State: kept across restarts)
	StreamBytes int64 `json:"streamBytes,omitempty"`
	// LastCheckpointBytes, PublishedBytes: the capture's (State), across its restarts
	LastCheckpointBytes int64 `json:"lastCheckpointBytes,omitempty"`
	PublishedBytes      int64 `json:"publishedBytes,omitempty"`
	PublishedSeq        int64 `json:"publishedSeq,omitempty"`
	// StreamPurged: the checkpoints the publisher deleted past its cap (StreamCap) since it
	// started, before a reader applied them
	StreamPurged   int64  `json:"streamPurged,omitempty"`
	LagCheckpoints int64  `json:"lagCheckpoints,omitempty"`
	InitStartedAt  string `json:"initStartedAt,omitempty"`
	InitDoneAt     string `json:"initDoneAt,omitempty"`
	// SourceStatementsTotal counts every such statement the process ran: replication-manager
	// logs each one once, a repeated statement included
	SourceStatementsTotal int64 `json:"sourceStatementsTotal,omitempty"`
	// TargetStatements: the last statements the apply ran on the target that remove data (a
	// partition dropped by its purge), oldest first, at most MaxSourceStatements;
	// TargetStatementsTotal counts them all: replication-manager logs each one once (F11)
	TargetStatements      []string `json:"targetStatements,omitempty"`
	TargetStatementsTotal int64    `json:"targetStatementsTotal,omitempty"`
	// the partition purge: the partitions dropped and the rows older than its horizon not
	// written, since the plugin started
	PartitionsDropped int64 `json:"partitionsDropped,omitempty"`
	PurgedRowsSkipped int64 `json:"purgedRowsSkipped,omitempty"`
	// CpimportRequests: the cpimport loads waiting for replication-manager (a version's init of a
	// ColumnStore table, ColumnstoreCpimport), repeated in every status line until its
	// InputCpimportResult frame answers it
	CpimportRequests []CpimportRequest `json:"cpimportRequests,omitempty"`
}

// CpimportRequest asks replication-manager to run cpimport on the database node of the plugin's
// target into Schema.Table, reading its rows from the plugin's receiver Addr (host:port, the
// host the plugin's: replication-manager's own). The loader sends Token and a newline first; the
// receiver streams the rows (CpimportArgs' format) to that connection only, then closes it.
type CpimportRequest struct {
	ID     string `json:"id"`
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Addr   string `json:"addr"`
	Token  string `json:"token"`
}

// InputCpimportResult is the frame on the plugin's stdin that answers a CpimportRequest: its
// payload a CpimportResult JSON.
const InputCpimportResult = "cpimport-result"

// CpimportResult is the end of a cpimport load: the rows cpimport inserted and refused, its exit
// code and its message. Fallback: the load never started (the database node's preflight failed:
// /dev/shm, the ColumnStore ports, no cpimport; or the task could not be armed): no row was read
// from the receiver, the plugin loads the table with LOAD DATA instead.
type CpimportResult struct {
	ID       string `json:"id"`
	Rows     int64  `json:"rows"`
	Errors   int64  `json:"errors"`
	Exit     int    `json:"exit"`
	Message  string `json:"message,omitempty"`
	Fallback bool   `json:"fallback,omitempty"`
}

// OK: cpimport ended well and refused no row.
func (r CpimportResult) OK() bool {
	return !r.Fallback && r.Exit == 0 && r.Errors == 0
}

// CpimportThreads are cpimport's read and parse threads (-r, -w): measured on a ColumnStore
// child, more add nothing (2.38M rows/s from stdin).
const (
	CpimportReadThreads  = 4
	CpimportParseThreads = 8
)

// CpimportArgs are the options of cpimport for the rows EncodeCpimport writes (before the
// database and the table): fields separated by a tab, enclosed by a double quote when they need
// it (the escape character the default backslash, inside an enclosure only), no error allowed, the
// read and parse threads.
func CpimportArgs() []string {
	return []string{"-s", "\\t", "-E", "\"", "-e", "0",
		"-r", strconv.Itoa(CpimportReadThreads), "-w", strconv.Itoa(CpimportParseThreads)}
}

// EncodeCpimport appends rows, in LOAD DATA's text (EncodeTSV), to buf in cpimport's text
// (CpimportArgs), so ColumnStore stores what LOAD DATA stores (checked on ColumnStore 25.10, 08/12):
// LOAD DATA's escapes undone; NULL as \N; a value holding a tab, a newline, a carriage return or a
// double quote, and the empty string, enclosed in double quotes, a backslash and a quote inside
// escaped by a backslash; any other value as it is (outside an enclosure a backslash is data).
// ColumnStore stores the empty string and the text \N as NULL whatever the loader, as LOAD DATA
// does; a NUL byte is kept (LOAD DATA cut the value there). A row is ended by a newline.
func EncodeCpimport(buf, rows []byte) []byte {
	var scratch []byte
	for len(rows) > 0 {
		line := rows
		if i := bytes.IndexByte(rows, '\n'); i >= 0 {
			line, rows = rows[:i], rows[i+1:]
		} else {
			rows = nil
		}
		for k := 0; ; k++ {
			f := line
			j := bytes.IndexByte(line, '\t')
			if j >= 0 {
				f, line = line[:j], line[j+1:]
			}
			if k > 0 {
				buf = append(buf, '\t')
			}
			switch {
			case len(f) == 2 && f[0] == '\\' && f[1] == 'N':
				buf = append(buf, '\\', 'N') // NULL
			case bytes.IndexByte(f, '\\') < 0:
				buf = appendCpimportField(buf, f)
			default:
				scratch = appendTSVUnescaped(scratch[:0], f)
				buf = appendCpimportField(buf, scratch)
			}
			if j < 0 {
				break
			}
		}
		buf = append(buf, '\n')
	}
	return buf
}

// CpimportVerbatim: rows (LOAD DATA's text) are already cpimport's text, so they are sent as they
// are, never re-encoded: no double quote, and every backslash the start of a NULL field (\N). An
// empty field then reaches cpimport as an empty field, NULL, where EncodeCpimport encloses it: the
// same NULL in ColumnStore, which stores the empty string as NULL whatever the loader. One pass
// with the library's byte search: most parts (numbers, dates, plain text) take this path.
func CpimportVerbatim(rows []byte) bool {
	if bytes.IndexByte(rows, '"') >= 0 {
		return false
	}
	for i := 0; ; {
		k := bytes.IndexByte(rows[i:], '\\')
		if k < 0 {
			return true
		}
		k += i
		if (k > 0 && rows[k-1] != '\t' && rows[k-1] != '\n') || k+1 >= len(rows) || rows[k+1] != 'N' ||
			(k+2 < len(rows) && rows[k+2] != '\t' && rows[k+2] != '\n') {
			return false
		}
		i = k + 2
	}
}

// appendTSVUnescaped appends field f of EncodeTSV's text with its escapes undone.
func appendTSVUnescaped(buf, f []byte) []byte {
	for i := 0; i < len(f); i++ {
		c := f[i]
		if c != '\\' || i+1 == len(f) {
			buf = append(buf, c)
			continue
		}
		i++
		switch f[i] {
		case 't':
			buf = append(buf, '\t')
		case 'n':
			buf = append(buf, '\n')
		case 'r':
			buf = append(buf, '\r')
		case '0':
			buf = append(buf, 0)
		default:
			buf = append(buf, f[i])
		}
	}
	return buf
}

// appendCpimportField appends one value of EncodeCpimport.
func appendCpimportField(buf, f []byte) []byte {
	if len(f) > 0 && bytes.IndexAny(f, "\t\n\r\"") < 0 {
		return append(buf, f...)
	}
	buf = append(buf, '"')
	for _, c := range f {
		if c == '"' || c == '\\' {
			buf = append(buf, '\\')
		}
		buf = append(buf, c)
	}
	return append(buf, '"')
}

// MaxSourceStatements bounds Status.SourceStatements.
const MaxSourceStatements = 20

// MaxDocIDCollisions bounds Status.DocIDCollisions (F4).
const MaxDocIDCollisions = 10

// CreateResult is one line of a plugin run with -create: a table of its rules, made the
// destination's on the target (Created), or left as it is with the Reason.
type CreateResult struct {
	Table   string `json:"table"`
	Engine  string `json:"engine"`
	Created bool   `json:"created"`
	Reason  string `json:"reason,omitempty"`
}

// PluginManifest is what a replication plugin ships next to its binary, replplugin-<name>.manifest.json:
// its destination, the plan it needs and what a child of it takes. A plugin without one is a
// plugin of every plan, with no tag or image of its own.
type PluginManifest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Tier: "enterprise", a commercial plugin: started only with a licence of the instance (config.CommercialPluginsLicensed); "" every plan
	Tier    string `json:"tier,omitempty"`
	License string `json:"license,omitempty"`
	// Tags: the configurator tags the target's servers need (the engine, localinfile)
	Tags []string `json:"tags,omitempty"`
	// Image: the database image of a child of this destination, by default. "{version}" in it
	// stands for the parent master's release (X.Y.Z, as the monitor parsed it): an engine
	// package that must match its server release exactly, the child running the parent's
	// release. A release the registry has no tag for fails at the child's pull, with its state
	Image string `json:"image,omitempty"`
	// Flavor: the database flavor the destination exists for, as utils/version names it
	// (MariaDB, MySQL, Percona); a parent of another flavor is refused at the create plan.
	// Empty: any
	Flavor string `json:"flavor,omitempty"`
	// SingleServer: the destination is written out of the binlog, a child of it has one
	// database (its replicas would not receive the destination's tables)
	SingleServer bool `json:"singleServer,omitempty"`
	// Edition: "public" or "enterprise", the build of a plugin that has both (one name, the
	// enterprise edition built with the enterprise build tag and signed); "" a plugin of one
	// build. The edition alone says what it applies: the public one table mode, the enterprise
	// one table and index mode (no list of modes)
	Edition string `json:"edition,omitempty"`
	// The replication manifest (REPLICATION_INTERFACE.md "The manifest"), in the same file and
	// read by replication-manager into its own type: "type" ("cdc"), "source" and "target"
	// (the engines), "topologies" ([{name, transport, consistency}]), "actions" (beyond status,
	// start, stop and rejoin, the supervisor's: start-copy, stop-copy, start-apply, stop-apply)
	// and "settings" ([{name, type, values, group, default}]). Name is then the plugin's
	// name, repl-<source>-<target>-cdc. All optional: a manifest without them is one of a
	// plugin replication-manager knows by name, or a generic CDC plugin.
}

// EnvEnterprisePlan is "1" in the environment of a plugin when the seat's plan grants the
// enterprise plugins; an enterprise plugin refuses to run without it.
const EnvEnterprisePlan = "REPMAN_REPLPLUGIN_ENTERPRISE_PLAN"

// State is a plugin's position, <name>.state.json next to its TOML: where it restarts.
// RestoreDone: the restore's rows were all received, the binlog streams from GTID; Tables:
// the tables it carries since then (schema.table), told by the restore's end; Seq: the
// last checkpoint written.
type State struct {
	GTID        string   `json:"gtid"`
	RestoreDone bool     `json:"restoreDone"`
	Tables      []string `json:"tables,omitempty"`
	// SourceWildIgnore: the replicate_wild_ignore_table of the source channel the seed set (the
	// channel's own rules, plus the staging schema of the parent: CHILD_CLUSTERS.md)
	SourceWildIgnore string `json:"sourceWildIgnore,omitempty"`
	Seq              int64  `json:"seq"`
	// a capture source (Config.SourceKind): NeedsInit, the source cannot give the changes
	// from GTID any more (Reason says why), the feed runs again only after a new initial load
	// (the State, applied file and checkpoints removed); Owned, what the source created on
	// the source server for this feed and may remove (e.g. "slot:<name>",
	// "publication:<name>"), never anything else
	// InitStartedAt, InitDoneAt: the initial copy of the stream's tables (RFC 3339)
	InitStartedAt string `json:"initStartedAt,omitempty"`
	InitDoneAt    string `json:"initDoneAt,omitempty"`
	NeedsInit     bool   `json:"needsInit,omitempty"`
	// LastCheckpointBytes, PublishedBytes: a capture's last checkpoint size, and the bytes of every
	// checkpoint it published (kept across its restarts, unlike the status' StreamBytes)
	LastCheckpointBytes int64    `json:"lastCheckpointBytes,omitempty"`
	PublishedBytes      int64    `json:"publishedBytes,omitempty"`
	Reason              string   `json:"reason,omitempty"`
	Owned               []string `json:"owned,omitempty"`
	// SourceEpoch: the source's lineage at GTID, for a capture source whose positions restart on
	// a new line after a failover (PostgreSQL: the timeline); a resume on another epoch checks
	// that the position is not past the fork before it streams
	SourceEpoch string `json:"sourceEpoch,omitempty"`
	// Inits: the inits published to the transport, whole (InitKey -> their GTID): a restart
	// publishes again only the others
	Inits map[string]string `json:"inits,omitempty"`
	// InitFrom: the checkpoint the init in progress started at (its -schema element, the
	// init-start), 0 when no init is in progress; found set at start, the init was
	// interrupted: its checkpoints, from InitFrom on, are marked stale for the reader
	// (StaleMarker) and the init is published again
	InitFrom int64 `json:"initFrom,omitempty"`
	// Versions: the versions this capture is building beside the live stream (InitKey -> UUID),
	// each in its own sub-stream; found at a start, they are aborted and built again
	Versions map[string]string `json:"versions,omitempty"`
	// Rebuilding: the indexes a reload asked to build again (their InitKey by index name:
	// <name>|<schema>.<table>), until a version of each is switched in: the live stream's parts of
	// their former init, if it was cut, are skipped (the version rebuilds every row)
	Rebuilding []string `json:"rebuilding,omitempty"`
	// Stream: the version whose path the live stream is published in (<stream>/<uuid>/), "" the
	// stream's root (published before versions)
	Stream string `json:"stream,omitempty"`
	// LiveIndexes: the definitions of the indexes the live stream's versions were built from; an
	// index whose definition changed since is computed in both until its new version is switched in
	LiveIndexes []Index `json:"liveIndexes,omitempty"`
	// TxCuts: a capture source's DDL elements published from inside a source transaction
	// ("<transaction>:<n>", the source's id of the transaction, unique over the stream (PostgreSQL:
	// the commit LSN, never the xid, which wraps), and the number of its DDL elements
	// published), kept until another transaction's DDL replaces it. After a restart from a position
	// before that transaction, the source reads it again from its start and skips what precedes its
	// n-th DDL: the rows before a DDL are never applied again after it (a dropped column). A restart
	// past it never reads that transaction again.
	TxCuts string `json:"txCuts,omitempty"`
}

// What replication-manager writes on a plugin's stdin (#2015): the restore sends the rows of
// the carried tables as it reads them, then its end; the plugin only then streams the
// binlog, from the GTID of the backup restored. A frame: an Input as a JSON line, then Len
// bytes of payload, the statement as the backup holds it (binary values included, which a
// JSON string would not keep).
const (
	InputRestoreRows = "restore_rows"
	InputRestoreDone = "restore_done"
)

// Input is a frame's header: an INSERT ... VALUES of the restore for schema.table (Len
// bytes follow), or the restore's end with the backup's GTID and the tables carried (those
// the restore made ColumnStore; a table it left as it was is not).
type Input struct {
	Type   string   `json:"type"`
	Schema string   `json:"schema,omitempty"`
	Table  string   `json:"table,omitempty"`
	Len    int      `json:"len,omitempty"`
	GTID   string   `json:"gtid,omitempty"`
	Tables []string `json:"tables,omitempty"`
}

// WriteInput writes a frame.
func WriteInput(w io.Writer, in Input, payload []byte) error {
	in.Len = len(payload)
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if _, err := w.Write(b); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err = w.Write(payload)
	}
	return err
}

// ReadInput reads a frame.
func ReadInput(r *bufio.Reader) (Input, []byte, error) {
	var in Input
	line, err := r.ReadBytes('\n')
	if err != nil {
		return in, nil, err
	}
	if err := json.Unmarshal(line, &in); err != nil {
		return in, nil, fmt.Errorf("input frame: %w", err)
	}
	if in.Len < 0 {
		return in, nil, fmt.Errorf("input frame of %d bytes", in.Len)
	}
	payload := make([]byte, in.Len)
	if _, err := io.ReadFull(r, payload); err != nil {
		return in, nil, err
	}
	return in, payload, nil
}

// RulesOf turns schema.table names into rules.
func RulesOf(tables []string) []Rule {
	by := map[string][]string{}
	var order []string
	for _, t := range tables {
		s, n, ok := strings.Cut(t, ".")
		if !ok {
			continue
		}
		if _, seen := by[s]; !seen {
			order = append(order, s)
		}
		by[s] = append(by[s], n)
	}
	rules := make([]Rule, 0, len(order))
	for _, s := range order {
		rules = append(rules, Rule{Schema: s, Tables: by[s]})
	}
	return rules
}

// Applied is what the plugin applied to the target, <name>.applied.json (replication-manager
// applied it before wire 2).
type Applied struct {
	Seq  int64  `json:"seq"`
	GTID string `json:"gtid"`
	// Indexes: the indexes whose init is done (their denormalized table filled once), as
	// <name>@<checksum of the query and the table>: a changed index runs its init again
	Indexes []string `json:"indexes,omitempty"`
	// Inits: per destination table of an index (InitKey), the GTID its init holds: the delta
	// of a checkpoint whose GTID is within it is already in the table
	Inits map[string]string `json:"inits,omitempty"`
	// Paused: the indexes paused (their id), with the reason (a DDL the destination does not
	// map): their parts are not applied until a rebuild
	Paused map[string]string `json:"paused,omitempty"`
	// ReloadRequired: per index (its name), why its build was dropped to be built again from
	// scratch (a version a stop of the reader interrupted: never resumed); cleared when a new
	// version of its table starts. A tracked state, shown in the index status.
	ReloadRequired map[string]string `json:"reloadRequired,omitempty"`
	// Gaps: per index (its name), a checkpoint of the live stream that is gone (a gap the reader
	// never jumps) and the version loaded beside it that replaces the stream (StreamGap)
	Gaps map[string]StreamGap `json:"gaps,omitempty"`
	// DDL: per index (its name), the DDL its destination made its table with (DDLTagged's
	// signature of the target tags): a different signature now marks the index reload required.
	// No entry: made before the tags, with the destination's defaults
	DDL map[string]string `json:"ddl,omitempty"`
	// SourceTime: the source time (unix) of the last transaction applied, from its checkpoint's
	// manifest: the link's delay after a restart, before its next checkpoint is applied
	SourceTime int64 `json:"sourceTime,omitempty"`
	// Versions: per destination table (VersionKey: lower schema.table), its versions: the one
	// clients read, the one being built, the previous one kept for a rollback
	Versions map[string]*IndexVersions `json:"versions,omitempty"`
	// Stream: the version whose path this reader reads as its live stream (<stream>/<uuid>/), ""
	// the stream's root (a stream published before versions)
	Stream string `json:"stream,omitempty"`
}

// InFlightMark is the mark, in a stream's path, of the micro checkpoints in flight its reader
// takes (InFlight): its publisher cuts no checkpoint past that many not applied.
const InFlightMark = "inflight.json"

// InFlight is the content of InFlightMark.
type InFlight struct {
	N  int    `json:"n"`
	At string `json:"at"`
}

// PublishedMark is the mark, in a stream's path, of the highest checkpoint its publisher uploaded
// with every earlier one (Published), written while it uploads several at once: a reader takes a
// gap above it for an upload in flight, a gap at or below it for a missing checkpoint; no mark, a
// gap is missing (CDC_S3_STREAM.md, "Concurrent uploads at the publisher").
const PublishedMark = "published.json"

// Published is the content of PublishedMark.
type Published struct {
	Seq int64  `json:"seq"`
	At  string `json:"at"`
}

// StreamCurrentMark is the mark, at a stream's root, naming the version whose path is the live
// stream (StreamCurrent): where a new reader starts.
const StreamCurrentMark = "current.json"

// StreamCurrent is the content of StreamCurrentMark.
type StreamCurrent struct {
	UUID string `json:"uuid"`
	At   string `json:"at"`
}

// IndexVersion is one build of an index's destination table (CDC_S3_STREAM.md, "The build and
// the reload of an index: versions"): its UUID (32 hex digits), the snapshot GTID its init read,
// when it was made (RFC 3339) and its table (<t>_<uuid>, the front's source once switched in).
type IndexVersion struct {
	UUID  string `json:"uuid"`
	GTID  string `json:"gtid,omitempty"`
	At    string `json:"at"`
	Table string `json:"table"`
	// Index: the index id that built it
	Index string `json:"index,omitempty"`
	// Sub: loaded from its own sub-stream (a reload beside the live stream); Seq and Applied: the
	// sub-stream's position (the last checkpoint applied, its GTID); InitDone: its init-end
	// applied, the catch-up deltas follow
	Sub      bool   `json:"sub,omitempty"`
	Seq      int64  `json:"seq,omitempty"`
	Applied  string `json:"applied,omitempty"`
	InitDone bool   `json:"initDone,omitempty"`
	// Waiting: the reason its load waits (its target short of free space for a second copy)
	Waiting string `json:"waiting,omitempty"`
	// Base: the physical name of the version's objects when its destination keeps them under it
	// for the version's life (S3: its deltas, its S3 tables; only its front is renamed at the
	// switch); "" for a destination whose version's table is renamed to the front
	Base string `json:"base,omitempty"`
	// Rows: the rows its init loaded (the source's rows read, checked at its init's end), 0 unknown:
	// the expected rows of the next build's progress when the source gives no estimate
	Rows int64 `json:"rows,omitempty"`
}

// IndexVersions are the versions of one destination table: Current is what the front <Table>
// reads (nil: a table made before versions, or none yet), Building the version being loaded and
// caught up, Old the table of the version switched out, kept as the rollback (the same RENAME)
// until a live checkpoint after OldAfterSeq is applied or OldDropAt is past, whichever first (an
// idle source sends no checkpoint), then dropped.
type IndexVersions struct {
	Schema      string        `json:"schema"`
	Table       string        `json:"table"`
	Current     *IndexVersion `json:"current,omitempty"`
	Building    *IndexVersion `json:"building,omitempty"`
	Old         string        `json:"old,omitempty"`
	OldAfterSeq int64         `json:"oldAfterSeq,omitempty"`
	// OldDropAt: when Old is dropped at the latest (RFC 3339), with or without a live checkpoint
	OldDropAt string `json:"oldDropAt,omitempty"`
	// OldBase: the physical base of the version switched out (Old), its objects dropped with it
	OldBase string `json:"oldBase,omitempty"`
}

// VersionKey is the key of a destination table's versions in Applied.Versions.
func VersionKey(schema, table string) string { return strings.ToLower(schema + "." + table) }

// InitProgress is the init of one destination table of an index: the index's name, the table,
// the rows read from the source and published, the source's estimate of the total (0 unknown),
// when it started and ended (RFC 3339, "" not yet).
type InitProgress struct {
	Index     string `json:"index"`
	Table     string `json:"table"`
	Rows      int64  `json:"rows"`
	Estimate  int64  `json:"estimate"`
	StartedAt string `json:"startedAt,omitempty"`
	DoneAt    string `json:"doneAt,omitempty"`
	// Waiting: what the init waits for before its first row ("waiting for the source query, N s":
	// a query the source sorts or joins whole before it sends a row), "" when rows flow; the
	// index's badge and card show it instead of 0 rows (dev3, 09/12: two inits looked stuck)
	Waiting string `json:"waiting,omitempty"`
}

// The phases of a version's build (BuildProgress.Phase), as its reader sees it.
const (
	BuildWaiting    = "waiting"     // for room on the target (a second copy), Waiting says
	BuildLoading    = "loading"     // its init parts loaded as they are published
	BuildFinishing  = "finishing"   // its init's end: count, assembly, pack or publication of its partitions
	BuildCatchingUp = "catching-up" // loaded, the changes since its snapshot applied, switched once caught up
)

// BuildProgress is a version being built (a first build, a reload, a reseed), as its reader sees
// it: its index (the name), its table (schema.table, the one clients read), its UUID, its phase,
// the rows of its init loaded so far (RowsKnown false: a process restarted during it and cannot
// tell them), the checkpoints of its stream applied and waiting, its partitions packed or
// published at its init's end, its start (RFC 3339) and what it waits for. The rows read from the source are the init's (InitProgress).
type BuildProgress struct {
	Index      string `json:"index"`
	Table      string `json:"table"`
	UUID       string `json:"uuid"`
	Phase      string `json:"phase"`
	RowsLoaded int64  `json:"rowsLoaded"`
	RowsKnown  bool   `json:"rowsKnown,omitempty"`
	AppliedSeq int64  `json:"appliedSeq"`
	Waiting    int64  `json:"waitingCheckpoints"`
	// PartsDone, PartsTotal: at its init's end (BuildFinishing), the destination's work per
	// partition done and given (a packed or published partition: S3, packed Aria); 0 none
	PartsDone  int64 `json:"partsDone,omitempty"`
	PartsTotal int64 `json:"partsTotal,omitempty"`
	// PreviousRows: the rows of the version it replaces (IndexVersion.Rows), 0 unknown: what the
	// build is expected to load when the source read gives no estimate
	PreviousRows int64 `json:"previousRows,omitempty"`
	// FinishingAt: when its init's end began (RFC 3339), "" not there
	FinishingAt string `json:"finishingAt,omitempty"`
	StartedAt   string `json:"startedAt,omitempty"`
	WaitingFor  string `json:"waitingFor,omitempty"`
}

// InitKey names one destination table of an index in State.Inits and Applied.Inits.
func InitKey(indexID, schema, table string) string { return indexID + "|" + schema + "." + table }

// ReadState reads a State file; an empty State when there is none yet.
func ReadState(path string) (State, error) {
	var s State
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

// WriteState writes a State file atomically (a temporary file renamed over it).
func WriteState(path string, s State) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// StatePath is the State file of a plugin TOML: name.toml -> name.state.json.
func StatePath(configPath string) string {
	return strings.TrimSuffix(configPath, filepath.Ext(configPath)) + ".state.json"
}

// CheckpointDir is the directory of a plugin's checkpoints, <name>.checkpoints next to its TOML.
func CheckpointDir(configPath string) string {
	return strings.TrimSuffix(configPath, filepath.Ext(configPath)) + ".checkpoints"
}

// ReadAppliedFile reads a reader's position file (AppliedPath); none yet is the zero position.
func ReadAppliedFile(path string) (Applied, error) {
	var a Applied
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	return a, json.Unmarshal(b, &a)
}

// RebuildRequestPath is the request, beside a plugin's TOML, to build its indexes again as new
// versions beside the live stream (replication-manager's index reload): the plugin takes it at
// its start, its position kept.
func RebuildRequestPath(configPath string) string {
	return strings.TrimSuffix(configPath, filepath.Ext(configPath)) + ".rebuild"
}

// SchemaCopyPath is the reader's copy of the schema keys its store destination wrote (Memcached:
// one written again from it when the store evicted it), beside the plugin's TOML.
func SchemaCopyPath(configPath string) string {
	return strings.TrimSuffix(configPath, filepath.Ext(configPath)) + ".storeschema.json"
}

// StreamGap is a checkpoint of a reader's live stream that is gone (Seq) and the version built
// beside it (UUID) that replaces the stream at its switch: Replaced, when (RFC 3339) the switch ran
// ("" waiting), GTID the version's position the reader started from.
type StreamGap struct {
	Seq      int64  `json:"seq"`
	UUID     string `json:"uuid"`
	Replaced string `json:"replaced,omitempty"`
	GTID     string `json:"gtid,omitempty"`
}

// StreamGapHold is how long a gap replaced by reload stays in the status (StreamGaps) after the
// switch.
const StreamGapHold = time.Hour

// StoreNoteHold is how long a store's repair of itself stays in the status (StoreNotes): a store
// short of memory evicts again, the note then renewed.
const StoreNoteHold = time.Hour

// AppliedPath is the file replication-manager records the applied checkpoints in.
func AppliedPath(configPath string) string {
	return strings.TrimSuffix(configPath, filepath.Ext(configPath)) + ".applied.json"
}

// CheckpointName is the file of checkpoint seq, sorted by name in the order of seq.
func CheckpointName(seq int64) string {
	return fmt.Sprintf("%012d.tar.gz", seq)
}

// ParseCheckpointName returns the seq of a checkpoint file, false for any other file.
func ParseCheckpointName(name string) (int64, bool) {
	if !strings.HasSuffix(name, ".tar.gz") || len(name) != 12+len(".tar.gz") {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSuffix(name, ".tar.gz"), 10, 64)
	return n, err == nil
}

// ManifestName is the manifest inside a checkpoint tar.gz.
const ManifestName = "manifest.json"

// Manifest describes a checkpoint, a period of what the plugin received: the rows of each
// table to delete (by key) then to load. GTID is the source position the target is at once
// the checkpoint is applied, "" while the restore runs (consistent only at its end).
type Manifest struct {
	Wire int    `json:"wire"`
	Seq  int64  `json:"seq"`
	GTID string `json:"gtid"`
	// SourceTime: unix time of the last source transaction it carries (the delta), or of its
	// read (an init part); what the apply end's lag is measured from
	SourceTime int64        `json:"sourceTime,omitempty"`
	Tables     []TableFiles `json:"tables"`
	// Packs: a micro_checkpoint_pack (denormalize mode): per source table, the primary keys to
	// replace and to delete; its unpack gives the micro checkpoint of each index
	Packs []PackTable `json:"packs,omitempty"`
	// Schema: the schema element of an index's destination table, published first: the
	// apply makes or empties the destination from it (never from the source)
	Schema *SchemaElement `json:"schema,omitempty"`
	// Init: a part of an index's init, the rows of one destination table (Tables[0], rows to
	// load, their keys deleted first: a part applied twice gives the same table); nil for
	// the delta
	Init *InitPart `json:"init,omitempty"`
	// DDL: a DDL read on a source table of an index, its own element between two micro
	// checkpoints (none mixes rows from before and after it)
	DDL *DDLElement `json:"ddl,omitempty"`
	// Version: in the live stream, a version of an index built beside it (a reload while the
	// stream has a position): its start (its sub-stream opened) or its abort (its tables dropped)
	Version *VersionElement `json:"version,omitempty"`
}

// The operations of a VersionElement.
const (
	VersionStart = "start"
	VersionAbort = "abort"
)

// VersionElement announces, in the live stream, a version built in its own sub-stream
// (<stream>/v-<uuid>/): its init parts, then the deltas of a second binlog cursor from its
// snapshot GTID. The reader loads and catches it up beside the live version, then switches it in.
// An abort (the second cursor failed: its binlog purged) drops it, with the reason.
type VersionElement struct {
	Op     string `json:"op"`
	UUID   string `json:"uuid"`
	Index  string `json:"index"`
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Reason string `json:"reason,omitempty"`
}

// DDLElement is a DDL of the source on tables of an index or of the rules: its statement, the
// schema it ran in, the tables it touched (schema.table) and its GTID. The apply hands it to the
// destination, which maps it to its own DDL or pauses the index (the table) with a state.
//
// A capture source that parses its own DDL (a PostgreSQL source: CDC_SOURCES.md "Schema
// changes") gives the change as a list (Changes), in the destination's types, so the core never
// parses another engine's SQL; or, for a change it does not carry, the Reason the tables it
// touches are paused for. A MariaDB source gives the Statement only.
type DDLElement struct {
	Statement string         `json:"statement"`
	Schema    string         `json:"schema,omitempty"`
	Tables    []string       `json:"tables"`
	GTID      string         `json:"gtid"`
	Changes   []ColumnChange `json:"changes,omitempty"`
	Reason    string         `json:"reason,omitempty"`
}

// The operations of a ColumnChange.
const (
	ColumnAdd    = "add"    // Column added: Type, Nullable, Default
	ColumnDrop   = "drop"   // Column dropped
	ColumnRename = "rename" // Column renamed to NewName
	ColumnType   = "type"   // Column's type changed to Type (Nullable kept as given)
	ColumnNull   = "null"   // Column now allows NULL
)

// ColumnChange is one change of a source DDL on one table (schema.table, the source's names),
// a column in the destination's types (a MariaDB column type, as a capture source maps it).
type ColumnChange struct {
	Op        string `json:"op"`
	Table     string `json:"table"`
	Column    string `json:"column"`
	NewName   string `json:"newName,omitempty"`
	Type      string `json:"type,omitempty"`
	Nullable  bool   `json:"nullable,omitempty"`
	Charset   string `json:"charset,omitempty"`
	Collation string `json:"collation,omitempty"`
	// Default: the value the rows already in the table take for an added column (the source's
	// value as the destination stores it, in the core's text), nil when they take NULL
	Default *string `json:"default,omitempty"`
}

// SchemaElement (<index>-schema) is what a consumer of the stream needs to make the
// destination table of an index before its init and its delta: the columns (MariaDB types,
// mapped by the destination plugin), the key, the indexes an unpack looks rows up by, the
// partitioning, and the source GTID of the init that follows.
type SchemaElement struct {
	Name    string   `json:"name"`  // <index name>-schema
	Index   string   `json:"index"` // the index's id (name@checksum)
	Mode    string   `json:"mode"`  // index, table
	Schema  string   `json:"schema"`
	Table   string   `json:"table"`
	Columns []Column `json:"columns"`
	// Key: the destination's primary key (the partition column added when partitioned);
	// DeleteKey: the columns the delta deletes by
	Key       []string   `json:"key"`
	DeleteKey []string   `json:"deleteKey"`
	Indexes   [][]string `json:"indexes,omitempty"`
	// SourceKeys: an index's source tables and the columns of their key (index mode)
	SourceKeys []SourceKeyColumns `json:"sourceKeys,omitempty"`
	// the partitioning, "" none; PartitionFrom the earliest value of the column the init
	// holds, "" none: the first partition starts at the current period
	PartitionColumn string `json:"partitionColumn,omitempty"`
	PartitionPeriod string `json:"partitionPeriod,omitempty"`
	PartitionFrom   string `json:"partitionFrom,omitempty"`
	GTID            string `json:"gtid"`
	Source          string `json:"source"` // select, backup
	// Version: the UUID of the index version this init builds (32 hex digits); empty from a
	// publisher before versions: the reader draws one
	Version string `json:"version,omitempty"`
}

// InitPart is one checkpoint of an init's row stream, after its schema element; the last
// one records the init's GTID: the init travels through the transport as the delta does,
// the apply never reads the source for it.
type InitPart struct {
	Index  string `json:"index"`
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Part   int    `json:"part"`
	Last   bool   `json:"last,omitempty"`
	GTID   string `json:"gtid"` // the source position the init's rows hold (the snapshot's, the backup's)
	// Rows: on the last part (the init-end), the rows the init read on the source, every part
	// counted; the reader checks it against the rows it wrote. 0 from a publisher before it.
	Rows int64 `json:"rows,omitempty"`
}

// StaleMarker is the file (the local queue) or the object (an S3 stream), beside the
// checkpoints, that lists the ranges of checkpoints the reader skips: the checkpoints of an
// init run a publisher's restart interrupted, published again after them (CDC_S3_STREAM.md,
// "The init and the reload of an index").
const StaleMarker = "stale.json"

// MaxStaleRanges bounds the ranges a stale marker keeps (T18): the newest ones.
const MaxStaleRanges = 16

// SeqRange is the checkpoints From to To, both included.
type SeqRange struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

// Contains: seq is in r.
func (r SeqRange) Contains(seq int64) bool { return seq >= r.From && seq <= r.To }

// AddStaleRange is ranges with r added, the newest MaxStaleRanges kept.
func AddStaleRange(ranges []SeqRange, r SeqRange) []SeqRange {
	out := append(append([]SeqRange{}, ranges...), r)
	if len(out) > MaxStaleRanges {
		out = append([]SeqRange{}, out[len(out)-MaxStaleRanges:]...)
	}
	return out
}

// InStaleRanges: seq is in one of ranges.
func InStaleRanges(ranges []SeqRange, seq int64) bool {
	for _, r := range ranges {
		if r.Contains(seq) {
			return true
		}
	}
	return false
}

// Column is a destination column: its name, its MariaDB type, its charset and collation
// ("" the table's), NULL allowed.
type Column struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Charset   string `json:"charset,omitempty"`
	Collation string `json:"collation,omitempty"`
	Nullable  bool   `json:"nullable,omitempty"`
}

// PackTable is one source table of a micro_checkpoint_pack: its primary key columns and
// two files of their values (EncodeTSV), the keys to replace and the keys to delete.
type PackTable struct {
	Schema     string   `json:"schema"`
	Table      string   `json:"table"`
	KeyColumns []string `json:"keyColumns"`
	Replace    string   `json:"replace,omitempty"`
	Delete     string   `json:"delete,omitempty"`
	Keys       int64    `json:"keys"`
}

// TableFiles are the files of one table in a checkpoint, tab-separated in LOAD DATA's
// default format (EncodeTSV). Deletes holds the KeyColumns of the rows to delete, those of
// the loaded rows included (a checkpoint applied twice gives the same table); Inserts holds
// every column, in the table's order.
type TableFiles struct {
	Schema     string   `json:"schema"`
	Table      string   `json:"table"`
	KeyColumns []string `json:"keyColumns"`
	Deletes    string   `json:"deletes,omitempty"`
	DeleteRows int64    `json:"deleteRows"`
	Inserts    string   `json:"inserts,omitempty"`
	InsertRows int64    `json:"insertRows"`
	// Truncate: the source emptied the table during the period (a capture source's TRUNCATE):
	// the destination table is emptied first, in the checkpoint's transaction, then the deletes
	// and inserts that followed it are applied (a checkpoint applied twice gives the same table)
	Truncate bool `json:"truncate,omitempty"`
	// SourceKeys: an index's micro checkpoint for a destination that deletes by source key
	// (cdc.SourceKeyDeleter): per source table, the keys that changed, for the rows they reach to
	// be deleted when older than Seq; no Deletes then, Inserts the rows re-queried after the change
	SourceKeys []SourceKeyFile `json:"sourceKeys,omitempty"`
	// Seq: the checkpoint the rows and keys come from (their order)
	Seq int64 `json:"seq,omitempty"`
	// Partition: the destination partition every row of these files goes to, split by the
	// publisher (one file per partition of a partitioned destination); "" not split
	Partition string `json:"partition,omitempty"`
	// Index: the index id these rows were computed for, by the publisher's unpack of an
	// index-mode delta (the live definition's, or a version's new one): a reader applies only those
	// of the indexes it holds
	Index string `json:"index,omitempty"`
	// KeyPositions: an init part, which carries its rows only (no Deletes file): the places of
	// KeyColumns in a row of Inserts, for a build that deletes the part's keys first (an in-place
	// build's first window, a part applied again after a failed one) to take them from the rows
	KeyPositions []int `json:"keyPositions,omitempty"`
	// Fresh: the rows are new to the table, none of their keys can be there (an init part of a
	// version's build, no delete pass): a plain INSERT, never a REPLACE or an upsert (no key lookup
	// per row; CDC_S3_STREAM.md, "The load speed of a build", 16)
	Fresh bool `json:"fresh,omitempty"`
}

// StageTime is the time one stage of a build took: Ms busy (summed over its goroutines), Count runs.
type StageTime struct {
	Stage string `json:"stage"`
	Ms    int64  `json:"ms"`
	Count int64  `json:"count"`
}

// SourceKeyFile is one source table's changed keys: the destination columns that hold its key
// and a file of their values (EncodeTSV).
type SourceKeyFile struct {
	Table   string   `json:"table"` // schema.table of the source
	Columns []string `json:"columns"`
	Keys    string   `json:"keys"`
}

// SourceKeyColumns is a source table of an index and the destination columns that hold its key.
type SourceKeyColumns struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
}

// PendingBytes is the size of the checkpoints waiting in dir.
func PendingBytes(dir string) int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var n int64
	for _, e := range entries {
		if _, ok := ParseCheckpointName(e.Name()); !ok {
			continue
		}
		if info, err := e.Info(); err == nil {
			n += info.Size()
		}
	}
	return n
}

// EncodeTSV appends one row in LOAD DATA's default format: fields separated by a tab, the
// row ended by a newline, NULL as \N, backslash, tab, newline, carriage return and NUL
// escaped by a backslash. A value is nil, a string or bytes (its text).
func EncodeTSV(buf []byte, fields []interface{}) []byte {
	for i, f := range fields {
		if i > 0 {
			buf = append(buf, '\t')
		}
		switch v := f.(type) {
		case nil:
			buf = append(buf, '\\', 'N')
		case string:
			buf = appendTSVField(buf, []byte(v))
		case []byte:
			buf = appendTSVField(buf, v)
		default:
			buf = appendTSVField(buf, []byte(fmt.Sprint(v)))
		}
	}
	return append(buf, '\n')
}

// EncodeTSVBytes is EncodeTSV of a row of raw values (nil a NULL), as a driver's sql.RawBytes
// give them: no value boxed, no copy but into buf (an init's rows, encoded by its readers).
func EncodeTSVBytes(buf []byte, fields [][]byte) []byte {
	for i, f := range fields {
		if i > 0 {
			buf = append(buf, '\t')
		}
		if f == nil {
			buf = append(buf, '\\', 'N')
			continue
		}
		buf = appendTSVField(buf, f)
	}
	return append(buf, '\n')
}

// appendTSVField appends one value escaped the way EncodeTSV writes it.
func appendTSVField(buf, s []byte) []byte {
	for _, c := range s {
		switch c {
		case '\\':
			buf = append(buf, '\\', '\\')
		case '\t':
			buf = append(buf, '\\', 't')
		case '\n':
			buf = append(buf, '\\', 'n')
		case '\r':
			buf = append(buf, '\\', 'r')
		case 0:
			buf = append(buf, '\\', '0')
		default:
			buf = append(buf, c)
		}
	}
	return buf
}

// DecodeTSV reads one row written by EncodeTSV (without its newline): nil for \N, else
// the bytes.
func DecodeTSV(line []byte) [][]byte {
	var out [][]byte
	var cur []byte
	null := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\t':
			if null {
				out = append(out, nil)
			} else {
				out = append(out, append([]byte{}, cur...))
			}
			cur, null = cur[:0], false
		case c == '\\' && i+1 < len(line):
			i++
			switch line[i] {
			case 'N':
				null = true
			case 't':
				cur = append(cur, '\t')
			case 'n':
				cur = append(cur, '\n')
			case 'r':
				cur = append(cur, '\r')
			case '0':
				cur = append(cur, 0)
			default:
				cur = append(cur, line[i])
			}
		default:
			cur = append(cur, c)
		}
	}
	if null {
		return append(out, nil)
	}
	return append(out, append([]byte{}, cur...))
}

// The roles of an intermediate table.
const (
	// CDCRoleStageRows and CDCRoleStageKeys: the InnoDB staging of a merge (a merge interval, or a
	// non-transactional engine): the rows to put, the keys deleted or replaced
	CDCRoleStageRows = "stage_rows"
	CDCRoleStageKeys = "stage_keys"
	// CDCRoleReplace, CDCRoleDelete and CDCRoleApplied: the delta of a read-only destination rebuilt by
	// partition (Rebuilder): the rows to put, the keys deleted, the per-partition applied order
	CDCRoleReplace = "replace"
	CDCRoleDelete  = "delete"
	CDCRoleApplied = "applied"
	// CDCRoleSourceKeys and CDCRoleDestKeys: the set-based staging's changed keys per source table
	// of an index, and their copy in a column store's engine at the merge; their names end with
	// the checksum (8 hex) of the source table's columns (CDCSummedTablePrefix)
	CDCRoleSourceKeys = "skeys"
	CDCRoleDestKeys   = "dkeys"
)

// CDCSummedTablePrefix starts the name of every CDC table of role whose role is followed by an
// 8-hex checksum (_skeys_<crc>, _dkeys_<crc>): a shortened name keeps the same head for every
// checksum, the role and the checksum taking the same room.
func CDCSummedTablePrefix(index, schema, table, role string) string {
	return strings.TrimSuffix(CDCTableName(index, schema, table, role+"_00000000"), "00000000")
}

// maxCDCTableName is MariaDB's longest table name.
const maxCDCTableName = 64

// CDCTableName is the CDC table of role for the destination schema.table of index:
// cdc_<index>_<schema>_<table>_<role>. A name past 64 characters keeps its head and ends with the
// CRC32 of index, schema and table before the role: cdc_<head>_<crc32>_<role>; the table it stands
// for is in the table's comment (a staging table's: stagingComment).
func CDCTableName(index, schema, table, role string) string {
	n := CDCTablePrefix + index + "_" + schema + "_" + table + "_" + role
	if len(n) <= maxCDCTableName {
		return n
	}
	sum := fmt.Sprintf("_%08x", crc32.ChecksumIEEE([]byte(index+"\x00"+schema+"."+table)))
	head := CDCTablePrefix + index + "_" + schema + "_" + table
	return head[:maxCDCTableName-len(sum)-len("_"+role)] + sum + "_" + role
}

// CDCWorkTables are the CDC tables an index's destination may use, by role: the staging of a
// merge (stage_rows, stage_keys) and the delta of a destination rebuilt by partition (replace,
// delete, applied). They are made at the first change after the init, as the engine needs them.
func CDCWorkTables(index, schema, table string) []string {
	var out []string
	for _, r := range []string{CDCRoleStageRows, CDCRoleStageKeys, CDCRoleReplace, CDCRoleDelete, CDCRoleApplied} {
		out = append(out, CDCTableName(index, schema, table, r))
	}
	return out
}

// MapManifestSchemas maps the schemas a checkpoint's manifest names (its tables' deltas, an init
// part, a schema element, a DDL's default schema) through m (source -> destination); the CDC's own
// tables (IsCDCTable: cdc_* of CDCSchema) are never mapped. A nil or empty m changes nothing.
func MapManifestSchemas(man *Manifest, m map[string]string) {
	if len(m) == 0 || man == nil {
		return
	}
	mapped := func(s, table string) string {
		if d, ok := m[s]; ok && d != "" && !IsCDCTable(s, table) {
			return d
		}
		return s
	}
	for i := range man.Tables {
		man.Tables[i].Schema = mapped(man.Tables[i].Schema, man.Tables[i].Table)
	}
	if man.Init != nil {
		man.Init.Schema = mapped(man.Init.Schema, man.Init.Table)
	}
	if man.Schema != nil {
		man.Schema.Schema = mapped(man.Schema.Schema, man.Schema.Table)
	}
	if man.DDL != nil {
		man.DDL.Schema = mapped(man.DDL.Schema, "")
	}
	if man.Version != nil {
		man.Version.Schema = mapped(man.Version.Schema, man.Version.Table)
	}
}

// ParseSchemaMap reads "src:dst,src2:dst2" (replication-plugin-feed-schema-map); nil when empty.
func ParseSchemaMap(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		src, dst, ok := strings.Cut(p, ":")
		src, dst = strings.TrimSpace(src), strings.TrimSpace(dst)
		if !ok || src == "" || dst == "" || strings.ContainsAny(src+dst, "`.' ") {
			return nil, fmt.Errorf("schema map %q: source:destination, comma separated, plain database names", p)
		}
		if dst == CDCSchema {
			return nil, fmt.Errorf("schema map %q: %s holds each cluster's own tables, no source is written into it", p, CDCSchema)
		}
		out[src] = dst
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// TargetSpaceFile is the file replication-manager writes beside a cluster's plugin TOMLs with the
// free space of its master's datadir, as it knows it (the database jobs' report of the datadir's
// file system, else information_schema.DISKS): a plugin checks the room for a version with it when
// its target's SQL does not tell (no DISKS plugin).
const TargetSpaceFile = "target-space.json"

// TargetSpace is the content of TargetSpaceFile.
type TargetSpace struct {
	FreeBytes int64  `json:"freeBytes"`
	From      string `json:"from"`
	At        int64  `json:"at"` // Unix seconds
}
