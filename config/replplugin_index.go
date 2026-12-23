// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// ReplicationPluginIndex is one index of an analytic child's denormalize mode (the CDC core,
// doc/implementation/cluster/CDC_CORE.md "Denormalize"): a denormalizing query, run on the
// source, and the denormalized table it fills on the child. Nothing per source table: the
// plugin derives the query's tables and their primary keys from the query itself.
type ReplicationPluginIndex struct {
	Name        string `mapstructure:"name" toml:"name" json:"name"`
	SQL         string `mapstructure:"sql" toml:"sql" json:"sql"`
	SlaveSchema string `mapstructure:"slave-schema" toml:"slave-schema" json:"slaveSchema"`
	SlaveTable  string `mapstructure:"slave-table" toml:"slave-table" json:"slaveTable"`
	// MaxKeysPerBatch: the packed keys one unpack restricts the query to; 0: the plugin's default
	MaxKeysPerBatch int `mapstructure:"max-keys-per-batch" toml:"max-keys-per-batch" json:"maxKeysPerBatch"`
	// Mode: "index" (or empty), the query SQL; "table", the tables of Tables copied as they are
	// into SlaveSchema (SlaveTable renames a single table)
	Mode   string   `mapstructure:"mode" toml:"mode" json:"mode,omitempty"`
	Tables []string `mapstructure:"tables" toml:"tables" json:"tables,omitempty"`
	// Init: "select" (or empty), a SELECT on a consistent snapshot of the source, range by
	// range; "backup" (table mode), the parent's latest split dump
	Init      string `mapstructure:"init" toml:"init" json:"init,omitempty"`
	RangeStep int    `mapstructure:"range-step" toml:"range-step" json:"rangeStep,omitempty"`
	// the destination's partitioning (BY RANGE), when it needs one: a DATE, DATETIME or TIMESTAMP
	// column of the result by day, week, month or year, an INT or BIGINT column by ranges of ids
	// (1M, 2M, 5M, 10M, 20M, 50M), or any integer column by ranges of a fixed width (a number:
	// 25 for 0-24, 25-49...); the partitions kept ahead (0: 3)
	PartitionColumn string `mapstructure:"partition-column" toml:"partition-column" json:"partitionColumn,omitempty"`
	PartitionPeriod string `mapstructure:"partition-period" toml:"partition-period" json:"partitionPeriod,omitempty"`
	PartitionsAhead int    `mapstructure:"partitions-ahead" toml:"partitions-ahead" json:"partitionsAhead,omitempty"`
	// PartitionPurgeAfterDays: 0 (off, the default), or the destination's partitions whose whole
	// range ended more than this many days ago are dropped (a time period only)
	PartitionPurgeAfterDays int `mapstructure:"partition-purge-after-days" toml:"partition-purge-after-days" json:"partitionPurgeAfterDays,omitempty"`
	// TargetEngine: the destination table's engine, as the destination plugin takes them
	// (InnoDB for repl-mariadb-mariadb-cdc); empty, the plugin's default
	TargetEngine string `mapstructure:"target-engine" toml:"target-engine" json:"targetEngine,omitempty"`
	// ShadowReloadEngine: the engine a new version of the index (a build, a reload) is loaded in
	// before each of its tables is moved to target-engine, before its switch (InnoDB: a fast
	// concurrent load for a target engine that loads slowly); empty, the target engine itself
	ShadowReloadEngine string `mapstructure:"shadow-reload-engine" toml:"shadow-reload-engine" json:"shadowReloadEngine,omitempty"`
	// SortKey: the columns of the index's rows (separated by commas, at most 8) each part of a
	// version (a build, a reload) is sorted by before it is loaded, as a ClickHouse ORDER BY: a
	// column store's dictionary and its extents' min and max then hold each value together
	// (CDC_CORE.md "The sort key of a version"); sorted by replication-manager's plugin, never by an
	// ORDER BY on the source. A column store only (columnstore, duckdb, s3, aria-packed); empty (the
	// default), the rows go in the source's primary-key order. The live stream is not sorted; a
	// change takes effect at the index's next reload.
	SortKey string `mapstructure:"sort-key" toml:"sort-key" json:"sortKey,omitempty"`
	// Destination: the destination plugin this index goes through, as replication-plugin-destination
	// names one (innodb, duckdb, s3, or the binary's name); empty, the child's own. Each destination
	// is a process of its own with its own position, so one child holds InnoDB, S3 and DuckDB
	// indexes side by side (CDC_S3_STREAM.md)
	Destination string `mapstructure:"destination" toml:"destination" json:"destination,omitempty"`
	// Generation: when the index was added (Unix nanoseconds), part of its id in the plugin: an
	// index removed and added again with the same definition is a new index, filled again by its
	// init; replacing an index keeps it (a changed definition has a new id anyway). Set by
	// PutReplicationPluginIndex, never by the caller.
	Generation int64 `mapstructure:"generation" toml:"generation" json:"generation,omitempty"`
	// MergeInterval: the seconds between two merges of the index's InnoDB staging into its
	// destination (0: every checkpoint applied directly), up to 86400; nil, the child's
	// replication-plugin-merge-interval. A column store (DuckDB) merging hourly saves its deletes
	// while the other indexes stay live.
	MergeInterval *int `mapstructure:"merge-interval" toml:"merge-interval" json:"mergeInterval,omitempty"`
	// MergeIntervalMax: the longest merge period the self-tuning may reach, in seconds (the period
	// is the merge interval, or twice the average merge duration when the merges take longer), up to
	// 86400; nil, the child's replication-plugin-merge-interval-max; equal to the merge interval,
	// the self-tuning off; below it, counted as the merge interval.
	MergeIntervalMax *int `mapstructure:"merge-interval-max" toml:"merge-interval-max" json:"mergeIntervalMax,omitempty"`
	// DocID: the index's rows carry a document id (replication_manager_doc_id: its primary key as
	// one 64-bit number, the same in every destination, CDC_CORE.md "The document id of an
	// index"). On for an index added from now on (PutReplicationPluginIndex), nil (off) for one
	// stored before; changing it fills the index again. Index mode only.
	DocID *bool `mapstructure:"doc-id" toml:"doc-id" json:"docId,omitempty"`
	// TargetApp: the app of the cluster the index is written into instead of the child's database
	// (target-engine manticore: a Manticore app, its SphinxQL endpoint app-host:app-port); empty,
	// the child's master
	TargetApp string `mapstructure:"target-app" toml:"target-app" json:"targetApp,omitempty"`
	// Slice: the index's slice of a destination table several indexes fill (CDC_S3_STREAM.md,
	// "Several streams into one destination table"): 1 to 65535, unique among the indexes of that
	// table, given once and kept. The index then fills <slave-table>_s<slice>, its rows carrying
	// cdc_source = slice, and the clients read <slave-table>, the shared front over every slice;
	// 0 (the default): the index alone fills its table. Index mode only.
	Slice int `mapstructure:"slice" toml:"slice" json:"slice,omitempty"`
	// Views: the named aggregate queries replication-manager makes parallel objects for over the
	// index's table (CDC_S3_STREAM.md, "Generated parallel views of an index"): v_<name>,
	// f_<name>, p_<name> in its schema; empty (the default): none
	Views []ReplicationPluginIndexView `mapstructure:"views" toml:"views" json:"views,omitempty"`
	// TargetTTL: target-engine valkey or memcached, the seconds each key written lives; 0 (the
	// default), it never expires (CDC_CORE.md "Valkey and Memcached destinations")
	TargetTTL int `mapstructure:"target-ttl" toml:"target-ttl" json:"targetTtl,omitempty"`
	// TargetHash: target-engine memcached over several apps (target-app a list), the consistent
	// hashing that places each key on one of them: "ketama" (the default, the only one);
	// TargetVnodes, the points of each app on the ring (0: 160)
	TargetHash   string `mapstructure:"target-hash" toml:"target-hash" json:"targetHash,omitempty"`
	TargetVnodes int    `mapstructure:"target-vnodes" toml:"target-vnodes" json:"targetVnodes,omitempty"`
	// TargetFormat: the shape of the stored row (CDC_CORE.md "Payload and format", one capability
	// table in the core, wire.DestinationFormats): columns (the default of a SQL engine,
	// Elasticsearch and Manticore: the row in columns or document fields), json (the default of
	// Valkey, Memcached and Kafka), msgpack or avro (their encoded value); "" the destination's default
	TargetFormat string `mapstructure:"target-format" toml:"target-format" json:"targetFormat,omitempty"`
	// TargetPayload: row (the default, also ""): each value the row itself; event: the change event
	// around it ({op, id, table, gtid, ts, row}), on Valkey, Memcached, Kafka and Elasticsearch
	TargetPayload string `mapstructure:"target-payload" toml:"target-payload" json:"targetPayload,omitempty"`
	// TargetName: the Elasticsearch index, the Kafka topic or the RabbitMQ exchange the index is
	// written into; "" the slave table (lowercased for Elasticsearch; repman-cdc for RabbitMQ)
	TargetName string `mapstructure:"target-name" toml:"target-name" json:"targetName,omitempty"`
	// TargetRoutingKey: target-engine rabbitmq, the routing key of each message: table (the
	// default, also "") the slave table, id the document id
	TargetRoutingKey string `mapstructure:"target-routing-key" toml:"target-routing-key" json:"targetRoutingKey,omitempty"`
	// TargetSchemaRegistry: target-engine kafka with target-format avro, a Confluent schema
	// registry's URL: the schema registered there, each value in Confluent's wire format; "" the
	// schema on <topic>-schema, each value an Avro single-object encoding
	TargetSchemaRegistry string `mapstructure:"target-schema-registry" toml:"target-schema-registry" json:"targetSchemaRegistry,omitempty"`
}

// IsAppIndexEngine: an index of this target engine is written into an app of the cluster
// (target-app), not into the child's database: Manticore, Valkey (or Redis), Memcached,
// Elasticsearch, Kafka, RabbitMQ, ClickHouse.
func IsAppIndexEngine(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "manticore", "valkey", "redis", "memcached", "elasticsearch", "kafka", "rabbitmq", "clickhouse":
		return true
	}
	return false
}

// IsBucketIndexEngine: an index of this target engine is written as files into an object-storage
// bucket (s3files, alias parquet: the enterprise repl-mariadb-s3files-cdc), neither an app of the
// cluster nor the child's database: its bucket and keys are the plugin's settings
// ([[repl-plugin]], the secret encrypted), no target-app.
func IsBucketIndexEngine(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "s3files", "parquet":
		return true
	}
	return false
}

// isAppTableEngine: an app engine whose index is a table of rows with its own key, partitioning
// and copy mode (ClickHouse: a ReplacingMergeTree keyed on the index's primary key, PARTITION BY
// its partition rule), not documents by id: partition-column, mode table and doc-id off are
// taken.
func isAppTableEngine(engine string) bool {
	return strings.EqualFold(strings.TrimSpace(engine), "clickhouse")
}

// IndexTargetApps are the apps of an index's target-app: one name, or several separated by
// commas or spaces (a cluster of memcache).
func IndexTargetApps(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}

// indexTargetName: a name valid both as an Elasticsearch index and as a Kafka topic.
var indexTargetName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,199}$`)

// TableMode: the index copies tables as they are.
func (idx ReplicationPluginIndex) TableMode() bool { return strings.EqualFold(idx.Mode, "table") }

// replPluginIndexMu guards the index list: the save (config-sync goroutine) and the API setters.
var replPluginIndexMu sync.Mutex

// ValidateReplicationPluginIndex checks an index before it is stored.
// ReplicationStreamAll is the stream of a publish with no index named: the whole table
// pattern (replication-plugin-publish-tables). The name is reserved (CDC_S3_STREAM.md).
const ReplicationStreamAll = "all"

func ValidateReplicationPluginIndex(idx ReplicationPluginIndex) error {
	if err := validateEntryName("index", idx.Name); err != nil {
		return err
	}
	if err := validateIndexViews(idx); err != nil {
		return err
	}
	if err := validateIndexSlice(idx); err != nil {
		return err
	}
	if strings.EqualFold(idx.Name, ReplicationStreamAll) {
		return fmt.Errorf("index %s: %q is reserved for the stream of the whole published table pattern", idx.Name, ReplicationStreamAll)
	}
	if idx.MergeInterval != nil && (*idx.MergeInterval < 0 || *idx.MergeInterval > 86400) {
		return fmt.Errorf("index %s: merge-interval %d: 0 to 86400 seconds", idx.Name, *idx.MergeInterval)
	}
	if idx.MergeIntervalMax != nil && (*idx.MergeIntervalMax < 0 || *idx.MergeIntervalMax > 86400) {
		return fmt.Errorf("index %s: merge-interval-max %d: 0 (the child's) to 86400 seconds", idx.Name, *idx.MergeIntervalMax)
	}
	if engine := strings.ToLower(strings.TrimSpace(idx.TargetEngine)); IsAppIndexEngine(engine) {
		apps := IndexTargetApps(idx.TargetApp)
		if len(apps) == 0 {
			return fmt.Errorf("index %s: a %s index names its %s app (target-app)", idx.Name, engine, engine)
		}
		if len(apps) > 1 && engine != "memcached" {
			return fmt.Errorf("index %s: a %s index is written into one app (target-app %s): several apps are a cluster of memcache, target-engine memcached", idx.Name, engine, idx.TargetApp)
		}
		if isAppTableEngine(engine) {
			// the purge drops the partitions of the core's SQL partitioning, which a store
			// target has not (the table partitions itself): not built for ClickHouse yet
			if idx.PartitionPurgeAfterDays > 0 {
				return fmt.Errorf("index %s: partition-purge-after-days is not available on a %s index yet", idx.Name, engine)
			}
		} else {
			if idx.DocID != nil && !*idx.DocID {
				return fmt.Errorf("index %s: a %s index needs its document id (doc-id): it is the key of each row", idx.Name, engine)
			}
			// a Manticore index is one real-time table per partition (its own partitioning, the
			// distributed table on top); its purge is not built yet; the other apps take none
			if strings.TrimSpace(idx.PartitionColumn) != "" && engine != "manticore" {
				return fmt.Errorf("index %s: a %s index is not partitioned", idx.Name, engine)
			}
			if idx.PartitionPurgeAfterDays > 0 {
				return fmt.Errorf("index %s: partition-purge-after-days is not available on a %s index yet", idx.Name, engine)
			}
			if strings.EqualFold(idx.Mode, "table") {
				return fmt.Errorf("index %s: a %s index is an index of a query, not a table copy", idx.Name, engine)
			}
		}
	}
	if idx.TargetTTL < 0 {
		return fmt.Errorf("index %s: target-ttl %d: seconds, 0 for no expiry", idx.Name, idx.TargetTTL)
	}
	kind := wire.DestinationKindOf(idx.TargetEngine)
	if idx.TargetTTL > 0 && kind != wire.DestinationKindValkey && kind != wire.DestinationKindMemcached {
		return fmt.Errorf("index %s: target-ttl: a key's life on Valkey or Memcached only, not on a %s destination", idx.Name, kind)
	}
	if _, err := wire.ResolveTargetFormat(kind, idx.TargetFormat); err != nil {
		return fmt.Errorf("index %s: %w", idx.Name, err)
	}
	format, _ := wire.ResolveTargetFormat(kind, idx.TargetFormat)
	payload, err := wire.ResolveTargetPayload(kind, idx.TargetPayload)
	if err != nil {
		return fmt.Errorf("index %s: %w", idx.Name, err)
	}
	if kind == wire.DestinationKindSQL && (format != wire.TargetFormatColumns || payload == wire.TargetPayloadEvent) {
		if why := wire.RefuseStoreEngine(idx.TargetEngine); why != "" {
			return fmt.Errorf("index %s: %s", idx.Name, why)
		}
		if strings.EqualFold(idx.Mode, "table") {
			return fmt.Errorf("index %s: the key-value shape and the changelog take an index of a query, not a table copy", idx.Name)
		}
		if strings.TrimSpace(idx.PartitionColumn) != "" {
			return fmt.Errorf("index %s: the key-value shape and the changelog are not partitioned", idx.Name)
		}
		if idx.MergeInterval != nil && *idx.MergeInterval > 0 {
			return fmt.Errorf("index %s: the key-value shape and the changelog are applied at once: merge-interval 0", idx.Name)
		}
	}
	if idx.TargetName != "" && kind != wire.DestinationKindElasticsearch && kind != wire.DestinationKindKafka && kind != wire.DestinationKindRabbitMQ {
		return fmt.Errorf("index %s: target-name names an Elasticsearch index, a Kafka topic or a RabbitMQ exchange, not a %s table (slave-table names it)", idx.Name, kind)
	}
	if rk := strings.ToLower(strings.TrimSpace(idx.TargetRoutingKey)); rk != "" {
		if kind != wire.DestinationKindRabbitMQ {
			return fmt.Errorf("index %s: target-routing-key: RabbitMQ only", idx.Name)
		}
		if rk != wire.TargetRoutingKeyTable && rk != wire.TargetRoutingKeyID {
			return fmt.Errorf("index %s: target-routing-key %q: table (the default) or id", idx.Name, idx.TargetRoutingKey)
		}
	}
	if idx.TargetName != "" && !indexTargetName.MatchString(idx.TargetName) {
		return fmt.Errorf("index %s: target-name %q: lowercase letters, digits, '.', '_' and '-', at most 200, not starting with '.', '_' or '-'", idx.Name, idx.TargetName)
	}
	if r := strings.TrimSpace(idx.TargetSchemaRegistry); r != "" {
		if kind != wire.DestinationKindKafka || !strings.EqualFold(strings.TrimSpace(idx.TargetFormat), wire.TargetFormatAvro) {
			return fmt.Errorf("index %s: target-schema-registry: Kafka with target-format avro only", idx.Name)
		}
		if u, err := url.Parse(r); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("index %s: target-schema-registry %q: an http(s) URL", idx.Name, r)
		}
	}
	if h := strings.ToLower(strings.TrimSpace(idx.TargetHash)); h != "" && h != "ketama" {
		return fmt.Errorf("index %s: target-hash %q: ketama is the consistent hashing of a cluster of memcache", idx.Name, idx.TargetHash)
	}
	if idx.TargetVnodes < 0 || idx.TargetVnodes > 4096 {
		return fmt.Errorf("index %s: target-vnodes %d: 0 (160) to 4096 points per app", idx.Name, idx.TargetVnodes)
	}
	switch strings.ToLower(idx.Mode) {
	case "", "index":
		if strings.TrimSpace(idx.SQL) == "" {
			return fmt.Errorf("index %s: the denormalizing query is empty", idx.Name)
		}
		if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(idx.SQL)), "SELECT") {
			return fmt.Errorf("index %s: the denormalizing query is a SELECT", idx.Name)
		}
		if idx.SlaveTable == "" {
			return fmt.Errorf("index %s: slave-table is required", idx.Name)
		}
		if !strings.EqualFold(idx.Init, "") && !strings.EqualFold(idx.Init, "select") {
			return fmt.Errorf("index %s: an index of a query inits by select", idx.Name)
		}
	case "table":
		if strings.TrimSpace(idx.SQL) != "" {
			return fmt.Errorf("index %s: the table mode copies tables, it takes no query", idx.Name)
		}
		if len(idx.Tables) == 0 {
			return fmt.Errorf("index %s: the table mode needs its tables (schema.table)", idx.Name)
		}
		for _, t := range idx.Tables {
			s, n, ok := strings.Cut(strings.TrimSpace(t), ".")
			if !ok || s == "" || n == "" || strings.ContainsAny(t, "`/*") || strings.Contains(n, ".") {
				return fmt.Errorf("index %s: table %q: schema.table", idx.Name, t)
			}
			if strings.EqualFold(s, idx.SlaveSchema) && (idx.SlaveTable == "" || strings.EqualFold(n, idx.SlaveTable)) {
				return fmt.Errorf("index %s: %s would be copied onto itself: another slave-schema", idx.Name, t)
			}
		}
		if idx.SlaveTable != "" && len(idx.Tables) > 1 {
			return fmt.Errorf("index %s: slave-table renames one table, %d are listed", idx.Name, len(idx.Tables))
		}
		switch strings.ToLower(idx.Init) {
		case "", "select", "backup":
		default:
			return fmt.Errorf("index %s: init %q: select or backup", idx.Name, idx.Init)
		}
	default:
		return fmt.Errorf("index %s: mode %q: index or table", idx.Name, idx.Mode)
	}
	for k, v := range map[string]string{"slave-schema": idx.SlaveSchema, "slave-table": idx.SlaveTable} {
		if (v == "" && k == "slave-schema") || len(v) > 64 || strings.ContainsAny(v, "`./") {
			return fmt.Errorf("index %s: %s %q: a MariaDB name, without ` . or /", idx.Name, k, v)
		}
	}
	idRange := false
	switch period := strings.ToLower(idx.PartitionPeriod); period {
	case "", "day", "week", "month", "year":
	case "1m", "2m", "5m", "10m", "20m", "50m":
		idRange = true
	default:
		// a fixed width of an integer column: 25 gives VALUES LESS THAN 25, 50, 75... (RANGE)
		if n, err := strconv.Atoi(period); err == nil && n >= 1 && n <= maxPartitionWidth {
			idRange = true
			break
		}
		return fmt.Errorf("index %s: partition-period %q: day, week, month, year, a range of ids (1M, 2M, 5M, 10M, 20M or 50M), or the width of a range of an integer column (1 to %d)", idx.Name, idx.PartitionPeriod, maxPartitionWidth)
	}
	if idx.PartitionPurgeAfterDays < 0 {
		return fmt.Errorf("index %s: partition-purge-after-days is 0 (off) or more", idx.Name)
	}
	if idRange && idx.PartitionPurgeAfterDays > 0 {
		return fmt.Errorf("index %s: partition-purge-after-days has no meaning on a range of ids (partition-period %s)", idx.Name, idx.PartitionPeriod)
	}
	if idx.PartitionPurgeAfterDays > 0 && idx.PartitionColumn == "" {
		return fmt.Errorf("index %s: partition-purge-after-days needs a partitioned index", idx.Name)
	}
	if (idx.PartitionColumn == "") != (idx.PartitionPeriod == "") {
		return fmt.Errorf("index %s: partition-column and partition-period go together", idx.Name)
	}
	if idx.PartitionColumn != "" && (len(idx.PartitionColumn) > 64 || strings.ContainsAny(idx.PartitionColumn, "`./")) {
		return fmt.Errorf("index %s: partition-column %q: a column name", idx.Name, idx.PartitionColumn)
	}
	if idx.RangeStep < 0 || idx.PartitionsAhead < 0 || idx.PartitionsAhead > 366 {
		return fmt.Errorf("index %s: range-step is 0 or more, partitions-ahead from 0 to 366", idx.Name)
	}
	if strings.ContainsAny(idx.TargetEngine, "`./ ;") || len(idx.TargetEngine) > 64 {
		return fmt.Errorf("index %s: target-engine %q: an engine name", idx.Name, idx.TargetEngine)
	}
	if strings.ContainsAny(idx.ShadowReloadEngine, "`./ ;") || len(idx.ShadowReloadEngine) > 64 {
		return fmt.Errorf("index %s: shadow-reload-engine %q: an engine name", idx.Name, idx.ShadowReloadEngine)
	}
	if err := validateIndexSortKey(idx); err != nil {
		return err
	}
	if idx.MaxKeysPerBatch < 0 {
		return fmt.Errorf("index %s: max-keys-per-batch is 0 (the default) or more", idx.Name)
	}
	if d := idx.Destination; len(d) > 64 || strings.ContainsAny(d, "`./ ;\\") {
		return fmt.Errorf("index %s: destination %q: a replication plugin's name", idx.Name, d)
	}
	return nil
}

// ReplicationPluginRestoreBatchMB is replication-plugin-restore-batch-gb in MB, the plugin's
// restore_batch_mb (0: the plugin's default).
func (conf *Config) ReplicationPluginRestoreBatchMB() int {
	if conf.ReplicationPluginRestoreBatchGB <= 0 {
		return 0
	}
	return max(1, int(conf.ReplicationPluginRestoreBatchGB*1024+0.5))
}

// ReplicationPluginInitWriterMemoryMBOf is the plugin's init_writer_memory_mb:
// replication-plugin-init-writer-memory-mb, or 0 an eighth of prov-db-memory (the memory left
// beside the engines' caches in a plan's profile); 0 when neither is known (no bound).
func (conf *Config) ReplicationPluginInitWriterMemoryMBOf() int {
	if conf.ReplicationPluginInitWriterMemoryMB > 0 {
		return conf.ReplicationPluginInitWriterMemoryMB
	}
	mb, err := strconv.Atoi(strings.TrimSpace(conf.ProvMem))
	if err != nil || mb <= 0 {
		return 0
	}
	return mb / 8
}

// ReplicationPluginMaxPendingMBOf is the plugin's max_pending_mb: replication-plugin-max-pending-mb,
// or 0 its default, max(1024, threads x 512). The queue must hold two load windows of the reader's
// (one applied, the next one ready, aheadOfReader), a window being threads parts of a gigabyte that
// compress to about a quarter: at the fixed 1024 a queue held four checkpoints, and the reader's
// window three or four parts whatever its threads (08/12). Always bounded (F3).
func (conf *Config) ReplicationPluginMaxPendingMBOf() int {
	if conf.ReplicationPluginMaxPendingMB > 0 {
		return conf.ReplicationPluginMaxPendingMB
	}
	return max(1024, conf.ReplicationPluginThreads*512)
}

// ReplicationPluginSpoolMaxMB is replication-plugin-spool-max-gb in MB, the plugin's spool_max_mb
// (0: no streamed read by one session, the ranges as before).
func (conf *Config) ReplicationPluginSpoolMaxMB() int {
	if conf.ReplicationPluginSpoolMaxGB <= 0 {
		return 0
	}
	return max(1, int(conf.ReplicationPluginSpoolMaxGB*1024+0.5))
}

// ReplicationPluginIndexList is a copy of the index list.
func (conf *Config) ReplicationPluginIndexList() []ReplicationPluginIndex {
	replPluginIndexMu.Lock()
	defer replPluginIndexMu.Unlock()
	return append([]ReplicationPluginIndex(nil), conf.ReplicationPluginIndexes...)
}

// PutReplicationPluginIndex adds idx, or replaces the index of its name; refused when another
// index fills the same denormalized table.
func (conf *Config) PutReplicationPluginIndex(idx ReplicationPluginIndex) error {
	idx.SQL = strings.TrimRight(strings.TrimSpace(idx.SQL), ";")
	if err := ValidateReplicationPluginIndex(idx); err != nil {
		return err
	}
	replPluginIndexMu.Lock()
	defer replPluginIndexMu.Unlock()
	next := make([]ReplicationPluginIndex, 0, len(conf.ReplicationPluginIndexes)+1)
	found := false
	idx.Generation = time.Now().UnixNano() // added: a new index
	for _, e := range conf.ReplicationPluginIndexes {
		if e.Name == idx.Name {
			idx.Generation = e.Generation // replaced: the same index
			if idx.DocID == nil {
				idx.DocID = e.DocID // not said: kept as it was
			}
			next, found = append(next, idx), true
			continue
		}
		// a view's objects are named in the schema: one name per schema
		if strings.EqualFold(e.SlaveSchema, idx.SlaveSchema) {
			for _, a := range e.Views {
				for _, b := range idx.Views {
					if strings.EqualFold(a.Name, b.Name) {
						return fmt.Errorf("index %s: view %s of %s is index %s's: give another name", idx.Name, b.Name, idx.SlaveSchema, e.Name)
					}
				}
			}
		}
		// several streams into one table: each its own slice (CDC_S3_STREAM.md, "Several streams
		// into one destination table")
		for _, d := range indexDestTables(idx) {
			if !slices.Contains(indexDestTables(e), d) {
				continue
			}
			switch {
			case idx.Slice == 0 || e.Slice == 0:
				return fmt.Errorf("index %s already fills %s: several indexes into one table each take a slice (slice, 1 to 65535), %s and %s both", e.Name, d, e.Name, idx.Name)
			case idx.Slice == e.Slice:
				return fmt.Errorf("index %s: slice %d of %s is index %s's: give another one", idx.Name, idx.Slice, d, e.Name)
			}
		}
		next = append(next, e)
	}
	if !found {
		if idx.DocID == nil && !idx.TableMode() {
			on := true // a new index carries its document id unless told otherwise
			idx.DocID = &on
		}
		next = append(next, idx)
	}
	conf.ReplicationPluginIndexes = next
	return nil
}

// indexDestTables are the destination tables of e (lower schema.table): its table, or in table
// mode each table it copies (slave-table renames a single one).
// sliceQueryStart is the start of a query a slice's column is put into: a plain SELECT and its
// first expression (no DISTINCT, ALL or other modifier before the select list).
var sliceQueryStart = regexp.MustCompile(`(?is)^\s*SELECT\s+`)
var sliceQueryModifier = regexp.MustCompile(`(?i)^(DISTINCT|DISTINCTROW|ALL|STRAIGHT_JOIN|HIGH_PRIORITY|SQL_[A-Z_]+)\b`)

// validateIndexSlice: a slice is 1 to 65535, of an index of a query starting with a plain SELECT
// (its column cdc_source is put first in the select list), its table name with _s<slice> within 64
// characters.
func validateIndexSlice(idx ReplicationPluginIndex) error {
	if idx.Slice == 0 {
		return nil
	}
	if idx.Slice < 0 || idx.Slice > 65535 {
		return fmt.Errorf("index %s: slice %d: 1 to 65535", idx.Name, idx.Slice)
	}
	if idx.TableMode() {
		return fmt.Errorf("index %s: a slice is an index of a query's (a table copy carries no slice column)", idx.Name)
	}
	if _, err := SliceQuery(idx.SQL, idx.Slice); err != nil {
		return fmt.Errorf("index %s: %w", idx.Name, err)
	}
	if n := len(idx.SlaveTable) + len("_s") + len(strconv.Itoa(idx.Slice)); n > 64 {
		return fmt.Errorf("index %s: %s_s%d is longer than 64 characters", idx.Name, idx.SlaveTable, idx.Slice)
	}
	return nil
}

// SliceQuery is query with the slice's column first in its select list: SELECT <slice> AS
// cdc_source, ... Refused for a query that does not start with a plain SELECT.
func SliceQuery(query string, slice int) (string, error) {
	loc := sliceQueryStart.FindStringIndex(query)
	if loc == nil {
		return "", fmt.Errorf("a sliced index's query starts with SELECT")
	}
	if sliceQueryModifier.MatchString(query[loc[1]:]) {
		return "", fmt.Errorf("a sliced index's query starts with a plain SELECT (no DISTINCT or other modifier): its slice column goes first in the select list")
	}
	return "SELECT " + strconv.Itoa(slice) + " AS cdc_source, " + query[loc[1]:], nil
}

// SliceTable is the table a sliced index fills: <table>_s<slice>; table itself for an index alone.
func (e ReplicationPluginIndex) SliceTable() string {
	if e.Slice <= 0 {
		return e.SlaveTable
	}
	return e.SlaveTable + "_s" + strconv.Itoa(e.Slice)
}

func indexDestTables(e ReplicationPluginIndex) []string {
	if !e.TableMode() {
		return []string{strings.ToLower(e.SlaveSchema + "." + e.SlaveTable)}
	}
	var out []string
	for _, name := range e.tableModeDestNames() {
		out = append(out, strings.ToLower(e.SlaveSchema+"."+name))
	}
	return out
}

// tableModeDestNames: the tables a table-mode index writes in SlaveSchema (SlaveTable renames a
// single table; a wildcard names none).
func (e ReplicationPluginIndex) tableModeDestNames() []string {
	var out []string
	for _, t := range e.Tables {
		_, name, _ := strings.Cut(t, ".")
		if e.SlaveTable != "" && len(e.Tables) == 1 {
			name = e.SlaveTable
		}
		if name == "" || name == "*" {
			continue
		}
		out = append(out, name)
	}
	return out
}

// WrittenTables are the tables of SlaveSchema the index's process writes and keeps (its own
// stream's table: SliceTable for an index, each copied table in table mode), as named, not
// lowercased. A Reload looks for them on the child: one gone (the child reprovisioned) is
// rebuilt from scratch, not as a version beside it.
func (e ReplicationPluginIndex) WrittenTables() []string {
	if !e.TableMode() {
		if t := e.SliceTable(); t != "" {
			return []string{t}
		}
		return nil
	}
	return e.tableModeDestNames()
}

// DeleteReplicationPluginIndex removes the index name; false when there is none. Its
// denormalized table stays on the child (F1: the child's data is dropped by hand only).
func (conf *Config) DeleteReplicationPluginIndex(name string) bool {
	replPluginIndexMu.Lock()
	defer replPluginIndexMu.Unlock()
	next := make([]ReplicationPluginIndex, 0, len(conf.ReplicationPluginIndexes))
	for _, e := range conf.ReplicationPluginIndexes {
		if e.Name != name {
			next = append(next, e)
		}
	}
	found := len(next) != len(conf.ReplicationPluginIndexes)
	conf.ReplicationPluginIndexes = next
	return found
}

// sortKeyColumn: a column name of a sort key
var sortKeyColumn = regexp.MustCompile(`^[A-Za-z0-9_$]{1,64}$`)

// validateIndexSortKey checks sort-key: column names, at most wire.SortKeyMax, none twice, on an
// engine that takes it (wire.SortKeyRefusal), and no shadow engine in between (the shadow table
// moved to the target engine by an ALTER is copied in its primary key's order: the sort lost).
func validateIndexSortKey(idx ReplicationPluginIndex) error {
	cols := wire.SortKeyColumns(idx.SortKey)
	if len(cols) == 0 {
		return nil
	}
	if len(cols) > wire.SortKeyMax {
		return fmt.Errorf("index %s: sort-key: at most %d columns", idx.Name, wire.SortKeyMax)
	}
	seen := map[string]bool{}
	for _, c := range cols {
		if !sortKeyColumn.MatchString(c) {
			return fmt.Errorf("index %s: sort-key %q: column names of the index's rows, separated by commas", idx.Name, idx.SortKey)
		}
		if seen[strings.ToLower(c)] {
			return fmt.Errorf("index %s: sort-key: column %s twice", idx.Name, c)
		}
		seen[strings.ToLower(c)] = true
	}
	engine := idx.TargetEngine
	if strings.TrimSpace(engine) == "" {
		engine = idx.Destination // a DuckDB or S3 destination's own engine
	}
	if why := wire.SortKeyRefusal(engine); why != "" {
		return fmt.Errorf("index %s: %s", idx.Name, why)
	}
	if se := strings.TrimSpace(idx.ShadowReloadEngine); se != "" && !strings.EqualFold(se, strings.TrimSpace(idx.TargetEngine)) {
		return fmt.Errorf("index %s: sort-key with shadow-reload-engine %s: the version moved to %s by an ALTER is copied in its primary key's order, the sort lost; leave one of them empty", idx.Name, se, idx.TargetEngine)
	}
	return nil
}

// maxPartitionWidth: the widest fixed-width range partition-period takes as a number (wider: 1M...)
const maxPartitionWidth = 999999

// ReplicationPluginIndexesToml renders the list as [[<section>.replication-plugin-index]]
// tables for the saved config.
func (conf *Config) ReplicationPluginIndexesToml(section string) (string, error) {
	replPluginIndexMu.Lock()
	defer replPluginIndexMu.Unlock()
	var b strings.Builder
	for _, e := range conf.ReplicationPluginIndexes {
		part := map[string]interface{}{"name": e.Name, "slave-schema": e.SlaveSchema}
		for k, v := range map[string]string{"sql": e.SQL, "slave-table": e.SlaveTable, "mode": e.Mode, "init": e.Init, "partition-column": e.PartitionColumn, "partition-period": e.PartitionPeriod, "target-engine": e.TargetEngine, "shadow-reload-engine": e.ShadowReloadEngine, "sort-key": e.SortKey, "destination": e.Destination} {
			if v != "" {
				part[k] = v
			}
		}
		// slice: the table the index fills (<t>_s<slice>) and its query; lost at a restart, two
		// sliced indexes became two indexes of one table (dev3, 04/12)
		for k, v := range map[string]int{"max-keys-per-batch": e.MaxKeysPerBatch, "range-step": e.RangeStep, "partitions-ahead": e.PartitionsAhead, "partition-purge-after-days": e.PartitionPurgeAfterDays, "slice": e.Slice} {
			if v > 0 {
				part[k] = int64(v)
			}
		}
		// the generation is part of the index's id in its plugin (its position, its init): lost at a
		// restart, the id changed, the apply forgot the init its capture had done, and the index sat
		// in init with no row for ever (a test child, 2026-12-02)
		if e.Generation != 0 {
			part["generation"] = e.Generation
		}
		if e.MergeInterval != nil {
			part["merge-interval"] = int64(*e.MergeInterval)
		}
		if e.MergeIntervalMax != nil {
			part["merge-interval-max"] = int64(*e.MergeIntervalMax)
		}
		// doc-id is part of the index's id too, when set: kept as set, never dropped
		if e.DocID != nil {
			part["doc-id"] = *e.DocID
		}
		if e.TargetApp != "" {
			part["target-app"] = e.TargetApp
		}
		if e.TargetTTL != 0 {
			part["target-ttl"] = int64(e.TargetTTL)
		}
		if e.TargetHash != "" {
			part["target-hash"] = e.TargetHash
		}
		if e.TargetVnodes != 0 {
			part["target-vnodes"] = int64(e.TargetVnodes)
		}
		for k, v := range map[string]string{"target-format": e.TargetFormat, "target-payload": e.TargetPayload, "target-name": e.TargetName, "target-schema-registry": e.TargetSchemaRegistry, "target-routing-key": e.TargetRoutingKey} {
			if v != "" {
				part[k] = v
			}
		}
		if len(e.Tables) > 0 {
			part["tables"] = append([]string(nil), e.Tables...)
		}
		if err := writeEntryToml(&b, section, "replication-plugin-index", part); err != nil {
			return "", err
		}
		// the parallel views: an inline array of inline tables, in the index's own table (lost at a
		// restart otherwise, dev3 04/12)
		if len(e.Views) > 0 {
			b.WriteString("views = " + indexViewsToml(e.Views) + "\n")
		}
	}
	return b.String(), nil
}

// indexViewsToml is views as a TOML inline array of inline tables.
func indexViewsToml(views []ReplicationPluginIndexView) string {
	list := func(l []string) string {
		q := make([]string, len(l))
		for i, v := range l {
			q[i] = tomlBasicString(v)
		}
		return "[" + strings.Join(q, ", ") + "]"
	}
	out := make([]string, len(views))
	for i, v := range views {
		t := "{name = " + tomlBasicString(v.Name) + ", group = " + list(v.Group) + ", measures = " + list(v.Measures)
		if v.Where != "" {
			t += ", where = " + tomlBasicString(v.Where)
		}
		out[i] = t + "}"
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// tomlBasicString is s as a TOML basic string: backslash, quote and control characters escaped.
func tomlBasicString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// ReplicationPluginIndexView is one named aggregate query over an index's table: its group items
// (a column, or an expression AS alias), its measures (COUNT, SUM, MIN, MAX or AVG of an expression
// AS alias), an optional condition.
type ReplicationPluginIndexView struct {
	Name     string   `mapstructure:"name" toml:"name" json:"name"`
	Group    []string `mapstructure:"group" toml:"group" json:"group,omitempty"`
	Measures []string `mapstructure:"measures" toml:"measures" json:"measures"`
	Where    string   `mapstructure:"where" toml:"where" json:"where,omitempty"`
}

// Parsed is v parsed (dbhelper.ParseParallelView), refused with the reason.
func (v ReplicationPluginIndexView) Parsed() (dbhelper.ParallelView, error) {
	return dbhelper.ParseParallelView(v.Name, v.Group, v.Measures, v.Where)
}

// validateIndexViews refuses an index's views that cannot be generated: a table-mode index (a copy
// of several tables), a view that does not parse, a name twice.
func validateIndexViews(idx ReplicationPluginIndex) error {
	if len(idx.Views) == 0 {
		return nil
	}
	if idx.TableMode() {
		return fmt.Errorf("index %s: parallel views are an index-mode index's (one destination table)", idx.Name)
	}
	seen := map[string]bool{}
	for _, v := range idx.Views {
		if _, err := v.Parsed(); err != nil {
			return fmt.Errorf("index %s: %w", idx.Name, err)
		}
		if seen[strings.ToLower(v.Name)] {
			return fmt.Errorf("index %s: view %s twice", idx.Name, v.Name)
		}
		seen[strings.ToLower(v.Name)] = true
	}
	return nil
}
