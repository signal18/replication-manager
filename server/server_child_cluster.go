// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	repmanmcp "github.com/signal18/replication-manager/mcp"
	"github.com/signal18/replication-manager/utils/version"
)

// Child cluster creation (#1988 staging, #1997 child): a cluster seeded from a parent
// and replicating from it, in one call. It lives on the parent's replication-manager
// (its seed reads the parent's backup locally), is provisioned on the parent's
// orchestrator, and is seeded with the parent's data only: it keeps its own system
// tables and release. A staging cluster detaches one replica for the dev team; a child
// cluster keeps every node replicating, to test a migration under the parent's writes.

const (
	childMaxDBCount = 5
	// childColumnstoreImage: a ColumnStore child's database image by default (#2012):
	// MariaDB with ColumnStore and CMAPI (docker/columnstore)
	childColumnstoreImage = "signal18/mariadb-columnstore:11.8"
	// childPostgresImage: a PostgreSQL child's database image by default
	// (repl-mariadb-postgresql-cdc, CDC_POSTGRESQL_DESTINATION.md)
	childPostgresImage = "postgres:17"
	// childPostgresTemplate: the app template of a PostgreSQL child's server, the
	// infrastructure's active-passive PostgreSQL (one instance that moves with its DRBD volume)
	childPostgresTemplate = "postgres/postgres"
	childMasterWait       = 5 * time.Minute
	childNodesWait        = 2 * time.Minute // the new cluster loads its orchestrator node list on its own tick
	stagingDBCount        = 3               // the built-in refresh detaches the first of 2 replicas
)

// childMode is what differs between a staging and a child cluster.
type childMode struct {
	kind          string // in states and logs: Staging, Child
	suffix        string // default name: <parent><suffix>
	ownSourceName string // replication-source-name of the child's internal channel (master to replicas)
	dbCount       int    // default number of databases
	staging       bool   // topology-staging, and the refresh detaches a replica
}

var (
	childModeStaging = childMode{kind: "Staging", suffix: "-staging", ownSourceName: "staging", dbCount: stagingDBCount, staging: true}
	childModeChild   = childMode{kind: "Child", suffix: "-child", ownSourceName: "child", dbCount: 2}
)

// ChildRequest is the body of POST /api/clusters/{parent}/actions/create-staging and
// create-child, defined once with the MCP tools' spec.
type ChildRequest = repmanmcp.ChildClusterSpec

// ChildPlan is what create-staging or create-child will build, returned before anything
// is created.
type ChildPlan struct {
	Kind              string `json:"kind"`
	Parent            string `json:"parent"`
	Name              string `json:"name"`
	Orchestrator      string `json:"orchestrator"`
	DBImage           string `json:"dbImage"`
	DBCount           int    `json:"dbCount"`
	DBUPerNode        int    `json:"dbuPerNode"`
	Proxy             string `json:"proxy"`                 // "" = none
	Domain            string `json:"domain"`                // GTID domain: the one of its name
	SourceName        string `json:"sourceName"`            // channel from the parent's master: the parent's replication-source-name
	OwnSourceName     string `json:"ownSourceName"`         // the new cluster's replication-source-name (its master to its replicas)
	BackupLogicalType string `json:"backupLogicalType"`     // the parent's
	Topology          string `json:"topology,omitempty"`    // the child's topology-target, "" the default (#2012)
	Destination       string `json:"destination,omitempty"` // an analytic child's destination plugin (CDC_CORE.md)
	Tables            string `json:"tables,omitempty"`      // the tables it copies (table mode)
	// Mode, IndexNames: an analytic child's mode (table or index) and its named indexes
	Mode       string   `json:"mode,omitempty"`
	IndexNames []string `json:"indexNames,omitempty"`
	// Indexes: the indexes the child is created with (index mode), the keys of replication-plugin-index
	Indexes []config.ReplicationPluginIndex `json:"indexes,omitempty"`
	// ChildTypes: the kinds of child this parent can have, each enabled or with its reason (the
	// GUI's list: a plugin missing or not granted stays listed, disabled, never hidden)
	ChildTypes []ChildType `json:"childTypes"`
	S3Provider string      `json:"s3Provider,omitempty"` // the parent's S3 provider copied as the child's S3 engine backend
	Backup     string      `json:"backup"`
	Notes      []string    `json:"notes,omitempty"`
}

// AnalyticChildMinDBU: the DBU of each database of an analytic (DWH) child at least (#2473)
const AnalyticChildMinDBU = 4

// maxChildDBU bounds the dbu a child request may ask; the plan pot is checked after
const maxChildDBU = 64

// childDBU is the DBU of each database of a child: the request's, else the parent's, raised
// to the minimum of an analytic child or of a ColumnStore one, with the note that says so.
func childDBU(parentDBU, reqDBU int, analytic, columnstore bool) (int, []string, error) {
	if reqDBU < 0 || reqDBU > maxChildDBU {
		return 0, nil, fmt.Errorf("dbu %d: 1 to %d DBU per database, 0 for the parent's", reqDBU, maxChildDBU)
	}
	dbu := parentDBU
	if reqDBU > 0 {
		dbu = reqDBU
	}
	var notes []string
	if analytic && dbu < AnalyticChildMinDBU {
		dbu = AnalyticChildMinDBU
		notes = append(notes, fmt.Sprintf("%d DBU per server: the minimum of an analytic (DWH) child, whose copies and denormalized tables are rebuilt and queried on it", dbu))
	}
	if columnstore && dbu < cluster.ColumnstoreMinDBU {
		dbu = cluster.ColumnstoreMinDBU
		notes = append(notes, fmt.Sprintf("%d DBU per server: a ColumnStore server runs a UM and a PM, 1 DBU each", dbu))
	}
	return dbu, notes, nil
}

// childProxyType is the parent's first provisionable proxy type, "" when it has none.
func childProxyType(parent *cluster.Cluster) string {
	for _, prx := range parent.GetProxies() {
		switch t := prx.GetType(); t {
		case config.ConstProxyHaproxy, config.ConstProxySqlproxy, config.ConstProxyMaxscale:
			return t
		}
	}
	return ""
}

// childProxyCredential is the parent's admin credential for a proxy type: the
// credential setting and its value (user:password, the secrets the rendered proxy
// config takes its password from), and the user and password as configured (the
// login replication-manager monitors the proxy with). "" for a type without one.
func childProxyCredential(parent *cluster.Cluster, proxyType string) (key, cred, user, confPass string) {
	switch proxyType {
	case config.ConstProxySqlproxy:
		return "proxysql-servers-credential", parent.GetProxysqlUser() + ":" + parent.Conf.Secrets.Get("proxysql-password").Value, parent.GetProxysqlUser(), parent.Conf.ProxysqlPassword
	case config.ConstProxyMaxscale:
		return "maxscale-servers-credential", parent.Conf.MxsUser + ":" + parent.Conf.Secrets.Get("maxscale-pass").Value, parent.Conf.MxsUser, parent.Conf.MxsPass
	}
	return "", "", "", ""
}

// ChildPlanRefusal is the answer of a refused plan (confirm false, HTTP 400): why, and the kinds of
// child the parent can have, so the New Child Cluster still offers them.
type ChildPlanRefusal struct {
	Refusal    string      `json:"refusal"`
	ChildTypes []ChildType `json:"childTypes"`
	// Action: what leads past the refusal, when there is one (a logical backup to take, the
	// quota to raise); the refusal text stays
	Action *ChildRefusalAction `json:"action,omitempty"`
	// Plan: what the plan computed before it was refused (kinds, mode, indexes, notes), so the
	// form shows its options while refused
	Plan *ChildPlan `json:"plan,omitempty"`
}

// ChildRefusalAction is the way past a refused plan, as the New Child Cluster offers it.
type ChildRefusalAction struct {
	// Kind: logical-backup (take one on ServerID, the parent's backup server, then plan again) or
	// capacity (raise the quota, or lower the DBU)
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	Help      string `json:"help"`
	ServerID  string `json:"serverId,omitempty"`
	Setting   string `json:"setting,omitempty"`
	Immutable bool   `json:"immutable,omitempty"` // the setting is set in the configuration under /etc
}

// childRefusal is a refusal of the plan with the action that leads past it.
type childRefusal struct {
	err    error
	action ChildRefusalAction
}

func (r *childRefusal) Error() string { return r.err.Error() }
func (r *childRefusal) Unwrap() error { return r.err }

// childBackupRefusal: a parent without a usable logical backup on its backup server offers to take
// one there (the server's backup-logical action); a type that cannot seed says which can.
func childBackupRefusal(parent *cluster.Cluster, bcksrv *cluster.ServerMonitor, err error) error {
	if bcksrv == nil {
		return err
	}
	if t := parent.Conf.BackupLogicalType; t != config.ConstBackupLogicalTypeMysqldump && t != config.ConstBackupLogicalTypeMydumper && t != "script" {
		return &childRefusal{err: err, action: ChildRefusalAction{Kind: "backup-type", Label: "Set backup-logical-type", Help: "set the parent's backup-logical-type to mysqldump or mydumper (cluster settings, backups), take a logical backup, then check again", Setting: "backup-logical-type"}}
	}
	return &childRefusal{err: err, action: ChildRefusalAction{Kind: "logical-backup", Label: "Take a logical backup now", Help: "runs the " + parent.Conf.BackupLogicalType + " backup of " + bcksrv.URL + " (the parent's backup server); the plan is checked again when it is done", ServerID: bcksrv.Id}}
}

// childCapacityRefusal: the plan pot is the instance's quota of the metal: an admin raises
// resource-manager-infra-quota-pct in the global settings, or in the configuration under /etc
// when it is set there; else the child asks fewer DBU.
func (repman *ReplicationManager) childCapacityRefusal(err error) error {
	const key = "resource-manager-infra-quota-pct"
	a := ChildRefusalAction{Kind: "capacity", Label: "Raise the quota or lower the DBU", Setting: key}
	quota := 0.0
	if repman.Conf != nil {
		quota = repman.Conf.ResourceManagerInfraQuotaPct
		_, a.Immutable = repman.Conf.GetImmuableFlag(key)
	}
	if a.Immutable {
		a.Help = fmt.Sprintf("%s (%.0f%%) is set in the configuration file under /etc: an admin raises it there and restarts replication-manager; or lower the DBU per database of this child (an analytic child takes at least %d)", key, quota, AnalyticChildMinDBU)
	} else {
		a.Help = fmt.Sprintf("an admin raises %s (%.0f%%) in the global settings: Resources, Declared capacity, Quota (no restart); or lower the DBU per database of this child (an analytic child takes at least %d)", key, quota, AnalyticChildMinDBU)
	}
	return &childRefusal{err: err, action: a}
}

// writePlanRefusal answers a refused plan: the same status as before (400), its body JSON, the
// reason and the kinds of child, so the New Child Cluster still offers every kind (a parent
// without a logical backup refuses the plan, not the choice).
func writePlanRefusal(w http.ResponseWriter, parent *cluster.Cluster, plan ChildPlan, err error) {
	kinds := plan.ChildTypes
	if len(kinds) == 0 {
		kinds = childTypesOf(parent)
	}
	answer := ChildPlanRefusal{Refusal: err.Error(), ChildTypes: kinds, Plan: &plan}
	plan.ChildTypes = nil // once, at the top
	var r *childRefusal
	if errors.As(err, &r) {
		answer.Action = &r.action
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	json.NewEncoder(w).Encode(answer)
}

// ChildType is a kind of child a parent can have, as the New Child Cluster lists it: enabled, or
// disabled with its reason (never hidden).
type ChildType struct {
	// Value: the replication plugin the child is fed by (repl-mariadb-mariadb-native,
	// repl-mariadb-mariadb-cdc, repl-columnstore-columnstore-native): a kind of child is a
	// replication plugin type, never a storage engine (the engine is chosen per index)
	Value string `json:"value"`
	Label string `json:"label"` // the plugin manifest's label
	Help  string `json:"help"`
	CDC   bool   `json:"cdc"`
	// Topology: the child's topology-target the kind needs ("" the default), its request's topology
	Topology string `json:"topology,omitempty"`
	// Staging: the kind takes the staging option (a detached copy, the native plugin only)
	Staging bool   `json:"staging,omitempty"`
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason,omitempty"`
	// Engines: the destination engines of an index through this kind (the MariaDB destination)
	Engines []ChildEngine `json:"engines,omitempty"`
}

// ChildEngine is a destination engine of an index of the MariaDB child, as the New Child Cluster
// lists it: the targetEngine it sets, whether it takes the partition option, enabled or with its
// reason. The plugin that writes it is chosen behind the scenes (IndexEngineDestination): the user
// never picks a plugin.
type ChildEngine struct {
	Value        string `json:"value"`
	Label        string `json:"label"`
	TargetEngine string `json:"targetEngine"`
	// Partitionable: the index takes the partition option (a row store); a column store partitions
	// itself
	Partitionable bool   `json:"partitionable,omitempty"`
	Enabled       bool   `json:"enabled"`
	Reason        string `json:"reason,omitempty"`
}

// childEngines are the engines of the MariaDB child, in the order the user sees them: InnoDB,
// Aria, TidesDB, RocksDB, ColumnStore, DuckDB, S3, packed Aria (through the S3 destination). The child's engines are its own: an engine that
// is not built in is enabled when the child's own tag loads it (the engines bundle on the image
// the child runs, the parent's: EnginesBundleLoads; the child gets the tag of each index's engine
// at its creation), or when the parent's master already has it loaded (an image that carries it);
// for DuckDB and S3, also when the enterprise plugin that writes them is on this instance and the
// seat's plan grants it: S3's own destination, DuckDB's apply provider (the DuckDB index stays a link
// of the MariaDB destination). Packed Aria is the S3 destination's, its Spider front loaded by the spider tag.
func childEngines(parent *cluster.Cluster) []ChildEngine {
	m := parent.GetMaster()
	loaded := func(plugin, tag string, builtin bool) (bool, string) {
		if builtin {
			return true, ""
		}
		if _, ok := cluster.EnginesBundleLoads(parent.Conf, parent.Conf.ProvDbImg, tag2engine(tag)); ok {
			return true, ""
		}
		if m != nil && m.Plugins != nil && m.HasInstallPlugin(plugin) {
			return true, ""
		}
		return false, "engine not loadable: the engines bundle is off (prov-db-docker-engines-bundle) or the image is not an official MariaDB one, and the parent's image does not carry it (ENGINES_BUNDLE.md)"
	}
	// the plugin whose binary writes the engine: S3's own, DuckDB's apply provider (the manifests'
	// ApplyProvider); missing or not granted, the engine is greyed with the reason, never written by
	// another engine's apply
	granted := func(engine string) (bool, string) {
		plugin := parent.IndexEngineDestination(engine)
		if plugin == "" {
			return false, "no plugin of this instance applies it"
		}
		if _, err := parent.ReplicationPluginManifest(plugin); err != nil {
			return false, "plugin not installed on this instance (" + plugin + ")"
		}
		if err := parent.ReplicationPluginAllowed(plugin); err != nil {
			return false, "requires the enterprise plan (" + plugin + ")"
		}
		return true, ""
	}
	var out []ChildEngine
	for _, e := range []struct {
		value, label, engine, plugin, tag  string
		builtin, partitionable, enterprise bool
	}{
		{"innodb", "InnoDB", "InnoDB", "InnoDB", "", true, true, false},
		{"aria", "Aria (through the InnoDB staging)", "Aria", "Aria", "", true, true, false},
		{"tidesdb", "TidesDB", "TidesDB", "TIDESDB", "tidesdb", false, true, false},
		{"rocksdb", "RocksDB (MyRocks)", "RocksDB", "ROCKSDB", "myrocks", false, true, false},
		// written by the MariaDB destination itself (consolidated apply: staging, delete then load)
		{"columnstore", "ColumnStore (columnar)", "Columnstore", "Columnstore", "mcs", false, false, false},
		{"duckdb", "DuckDB (columnar)", "DuckDB", "DUCKDB", "duckdb", false, false, true},
		{"s3", "S3 (rebuilt by partition)", "S3", "S3", "s3", false, true, true},
		// the S3 destination's per-partition path, each partition an Aria table packed by the
		// database jobs (aria_pack), read through a Spider front
		{"aria-packed", "Aria, packed (rebuilt by partition, read-only)", "aria-packed", "SPIDER", "spider", false, true, true},
	} {
		ok, why := true, ""
		if e.enterprise {
			ok, why = granted(e.engine)
		}
		if ok {
			ok, why = loaded(e.plugin, e.tag, e.builtin)
		}
		out = append(out, ChildEngine{Value: e.value, Label: e.label, TargetEngine: e.engine, Partitionable: e.partitionable, Enabled: ok, Reason: why})
	}
	return out
}

// tag2engine: the engine a child engine's tag loads (myrocks loads rocksdb, mcs ColumnStore).
func tag2engine(tag string) string {
	switch tag {
	case "myrocks":
		return "rocksdb"
	case "mcs":
		return "columnstore"
	}
	return tag
}

// childEngineTags are the db tags the child needs for its indexes' engines (the bundle's tags:
// myrocks, tidesdb, mcs, duckdb, s3), each once, in the indexes' order. A ColumnStore index is
// loaded with LOAD DATA LOCAL: localinfile with mcs, as the columnstore topology
// (addColumnstoreTag; the default security configuration sets local_infile = 0).
func childEngineTags(conf *config.Config, image string, indexes []config.ReplicationPluginIndex) []string {
	var out []string
	add := func(tag string) {
		if tag != "" && !slices.Contains(out, tag) {
			out = append(out, tag)
		}
	}
	for _, idx := range indexes {
		if tag, ok := cluster.EnginesBundleLoads(conf, image, idx.TargetEngine); ok {
			add(tag)
		}
		if strings.EqualFold(strings.TrimSpace(idx.TargetEngine), "columnstore") {
			add("localinfile")
		}
	}
	// a CDC index destination is an analytic server: its own settings (a version load in one
	// transaction past MyRocks' default row lock limit), never a client server's
	if len(indexes) > 0 {
		add(cluster.AnalyticDBTag)
	}
	return out
}

// childIndexEngines: the target engines an index of the MariaDB child may name (childEngines),
// lower case; "" is InnoDB.
var childIndexEngines = map[string]bool{"": true, "innodb": true, "aria": true, "tidesdb": true, "rocksdb": true, "columnstore": true, "duckdb": true, "s3": true, "aria-packed": true}

// childColumnStores: the engines that partition themselves (no partition option).
var childColumnStores = map[string]bool{"columnstore": true, "duckdb": true}

// childTypeHelp: what each kind of child is for and the minimum it reserves, by plugin type.
var childTypeHelp = map[string]string{
	"native":      "Replicates live from the parent's master with the native replication, to test a migration (another release) under its real writes. 2 databases; with Staging, a copy detached for the dev team.",
	"cdc":         "Fed by CDC from the parent's binlog, in table mode (copies of chosen tables) or index mode (named denormalized indexes), every stream in this one child; each index in the MariaDB engine of its choice (InnoDB, Aria, TidesDB, RocksDB, ColumnStore, DuckDB, S3). At least 4 DBU, 1 database.",
	"postgres":    "Fed by CDC from the parent's binlog into one PostgreSQL server, active-passive on a failover volume: tables copied as they are, or (enterprise edition) named indexes into RANGE-partitioned tables for PostgreSQL's parallel query. At least 4 DBU, 1 database.",
	"columnstore": "Native replication into ColumnStore servers (their own image): the parent's tables converted to ColumnStore at the seed. At least 2 DBU per server, 1 database.",
}

// childTypesOf lists the kinds of child of parent, one per replication plugin type, labelled by
// the plugin's manifest: the native plugin always (with its staging option); the MariaDB CDC
// plugin, its engines listed per index (DuckDB and S3 are engines of its indexes, written by
// enterprise plugins behind the scenes: DuckDB's apply provider, S3's own destination, never a kind: one MariaDB child, every MariaDB engine);
// the ColumnStore native plugin. A plugin missing or not granted stays listed, disabled, with the
// reason.
func childTypesOf(parent *cluster.Cluster) []ChildType {
	native := parent.ChildNativePlugin()
	out := []ChildType{{Value: native, Label: cluster.ReplicationPluginLabel(native), Help: childTypeHelp["native"], Enabled: true, Staging: true}}
	check := func(t ChildType, plugin string) ChildType {
		if _, err := parent.ReplicationPluginManifest(plugin); err != nil {
			t.Reason = "plugin not installed on this instance"
		} else if err := parent.ReplicationPluginAllowed(plugin); err != nil {
			t.Reason = "requires the enterprise plan"
		} else {
			t.Enabled = true
		}
		return t
	}
	cdc := cluster.ReplicationPluginMariaDBMariaDBCDC
	t := check(ChildType{Value: cdc, Label: cluster.ReplicationPluginLabel(cdc), Help: childTypeHelp["cdc"], CDC: true}, cdc)
	t.Engines = childEngines(parent)
	out = append(out, t)
	pg := cluster.ReplicationPluginMariaDBPostgreSQLCDC
	out = append(out, check(ChildType{Value: pg, Label: cluster.ReplicationPluginLabel(pg), Help: childTypeHelp["postgres"], CDC: true, Topology: config.TopoActivePassive}, pg))
	cs := cluster.ReplicationPluginColumnStoreNative
	out = append(out, check(ChildType{Value: cs, Label: cluster.ReplicationPluginLabel(cs), Help: childTypeHelp["columnstore"], Topology: config.TopoColumnstore}, "columnstore"))
	return out
}

// childModeOf checks an analytic child's mode: table mode needs its tables (each keeps its schema
// and name on the child); index mode needs named indexes, each a denormalizing query and its
// destination (the keys of replication-plugin-index), the name all reserved, a destination of its
// own installed and granted.
func childModeOf(parent *cluster.Cluster, plan *ChildPlan, req ChildRequest) error {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if isPostgresChild(plan.Destination) && mode != "index" {
		return fmt.Errorf("a PostgreSQL child is fed by its indexes (mode index): its tables copied by indexes of mode table (tables, slaveSchema), its denormalized tables by indexes of a query (the enterprise edition)")
	}
	switch mode {
	case "", "table":
		plan.Mode = "table"
		if plan.Tables == "" {
			// an incomplete form is planned, refused only at its creation
			if !req.Confirm {
				plan.Notes = append(plan.Notes, "table mode: choose the tables to copy (schema.table or schema.*)")
				return nil
			}
			return fmt.Errorf("an analytic child in table mode needs tables: the tables to copy, schema.table or schema.*")
		}
	case "index":
		plan.Mode, plan.Tables = "index", ""
		if len(req.Indexes) == 0 {
			if !req.Confirm {
				plan.Notes = append(plan.Notes, "index mode: name at least one index")
				return nil
			}
			return fmt.Errorf("an analytic child in index mode needs at least one named index")
		}
		seen := map[string]bool{}
		for _, idx := range req.Indexes {
			// a PostgreSQL child copies its tables through indexes of mode table (no restore of
			// the parent's backup into PostgreSQL); a MariaDB child's indexes are queries
			keepTable := isPostgresChild(plan.Destination) && strings.EqualFold(strings.TrimSpace(idx.Mode), "table")
			idx.Name, idx.Mode = strings.TrimSpace(idx.Name), ""
			if keepTable {
				idx.Mode = "table"
			}
			idx.SQL = strings.TrimRight(strings.TrimSpace(idx.SQL), ";")
			if err := config.ValidateReplicationPluginIndex(idx); err != nil {
				return err
			}
			if seen[idx.Name] {
				return fmt.Errorf("index %s is named twice", idx.Name)
			}
			seen[idx.Name] = true
			if err := childIndexEngineOf(parent, plan, idx); err != nil {
				return err
			}
			plan.Indexes = append(plan.Indexes, idx)
			plan.IndexNames = append(plan.IndexNames, idx.Name)
		}
	default:
		return fmt.Errorf("mode %q: table or index", req.Mode)
	}
	return nil
}

// childIndexEngineOf checks an index's engine on the MariaDB child: one of childEngines (plain
// MyISAM refused), its plugin granted (DuckDB and S3, routed
// behind the scenes), no partition option on a column store; the engine's limits in the plan's
// notes.
func childIndexEngineOf(parent *cluster.Cluster, plan *ChildPlan, idx config.ReplicationPluginIndex) error {
	engine := strings.ToLower(strings.TrimSpace(idx.TargetEngine))
	if isPostgresChild(plan.Destination) {
		// one engine: PostgreSQL's own tables, RANGE-partitioned when the index says so
		if engine != "" && engine != "postgresql" {
			return fmt.Errorf("index %s: target engine %s: a PostgreSQL child has no storage engine to choose", idx.Name, idx.TargetEngine)
		}
		return nil
	}
	if !childIndexEngines[engine] {
		return fmt.Errorf("index %s: target engine %s: the MariaDB child writes InnoDB, Aria, TidesDB, RocksDB, ColumnStore, DuckDB, S3 or aria-packed", idx.Name, idx.TargetEngine)
	}
	if childColumnStores[engine] && idx.PartitionColumn != "" {
		return fmt.Errorf("index %s: %s partitions itself: no partition option", idx.Name, idx.TargetEngine)
	}
	if d := parent.IndexEngineDestination(engine); d != "" {
		if err := parent.ReplicationPluginAllowed(d); err != nil {
			return fmt.Errorf("index %s: %s: %w", idx.Name, idx.TargetEngine, err)
		}
	}
	if d := strings.TrimSpace(idx.Destination); d != "" {
		if err := parent.ReplicationPluginAllowed(d); err != nil {
			return fmt.Errorf("index %s: %w", idx.Name, err)
		}
	}
	switch engine {
	case "columnstore":
		plan.Notes = append(plan.Notes, "index "+idx.Name+" is a ColumnStore table, written by the MariaDB destination with a consolidated apply: its checkpoints go through the InnoDB staging, merged by deleting the changed keys and bulk-loading the rows; the table has no key and ColumnStore's types (widened integers...); the child gets the mcs and localinfile tags and ColumnStore from the engines bundle (ENGINES_BUNDLE.md)")
	case "tidesdb":
		plan.Notes = append(plan.Notes, "index "+idx.Name+" is a TidesDB table: the child gets the tidesdb tag; it needs a MariaDB release with the TidesDB package (ENGINES_BUNDLE.md)")
	case "rocksdb":
		plan.Notes = append(plan.Notes, "index "+idx.Name+" is a RocksDB table: the child gets the myrocks tag; MyRocks takes no gap locks and READ COMMITTED or REPEATABLE READ only, and a checkpoint that changes more rows than rocksdb_max_row_locks (1048576 by default) fails and is retried: keep checkpoints below it (CDC_CORE.md)")
	case "s3":
		if idx.PartitionColumn == "" {
			plan.Notes = append(plan.Notes, "index "+idx.Name+" is an S3 table without the partition option: every round rebuilds the whole table")
		}
	}
	return nil
}

// PlanChildCluster checks a create-staging or create-child request against the parent
// and returns what would be created. The first check is the parent's logical backup:
// without it nothing can be seeded, so nothing is created.
func (repman *ReplicationManager) PlanChildCluster(parent *cluster.Cluster, req ChildRequest, mode childMode) (ChildPlan, error) {
	plan := ChildPlan{Kind: mode.kind, Parent: parent.Name, ChildTypes: childTypesOf(parent)}
	// the parent's logical backup seeds the child: without it nothing is created, but the rest is
	// planned first, so a refused plan still shows the form's options (its kinds, mode, indexes)
	backup, bcksrv, backupErr := parent.ParentLogicalBackup()
	if backupErr != nil {
		backupErr = childBackupRefusal(parent, bcksrv, backupErr)
	}
	plan.Backup = backup
	var err error
	if parent.Conf.TopologyStaging {
		return plan, fmt.Errorf("%s is itself a staging cluster", parent.Name)
	}
	plan.Orchestrator = parent.GetOrchestrator()
	if plan.Orchestrator != config.ConstOrchestratorOpenSVC && plan.Orchestrator != config.ConstOrchestratorKubernetes {
		return plan, fmt.Errorf("%s runs on %s: a %s cluster is provisioned on new servers, only OpenSVC and Kubernetes clusters can", parent.Name, plan.Orchestrator, strings.ToLower(mode.kind))
	}
	name := req.Name
	if name == "" {
		name = parent.Name + mode.suffix
	}
	if plan.Name, err = plainClusterName(name); err != nil {
		return plan, err
	}
	if repman.getClusterByName(plan.Name) != nil {
		return plan, fmt.Errorf("cluster %s already exists", plan.Name)
	}
	plan.Topology = req.Topology
	if plan.Topology != "" {
		if mode.staging {
			return plan, fmt.Errorf("a staging cluster has the staging topology: no topology to choose")
		}
		if _, ok := config.GetTopologyType()[plan.Topology]; !ok {
			return plan, fmt.Errorf("unknown topology %q", plan.Topology)
		}
	}
	columnstore := plan.Topology == config.TopoColumnstore
	plan.Destination, plan.Tables = strings.TrimSpace(req.Destination), strings.TrimSpace(req.Tables)
	postgres := isPostgresChild(plan.Destination)
	var manifest wire.PluginManifest
	if postgres {
		// one PostgreSQL server, active-passive on the failover volume: its own topology
		if mode.staging || (plan.Topology != "" && plan.Topology != config.TopoActivePassive) {
			return plan, fmt.Errorf("a PostgreSQL child is one server of the active-passive topology")
		}
		plan.Topology = config.TopoActivePassive
	}
	if plan.Destination != "" {
		if mode.staging || (plan.Topology != "" && !postgres) {
			return plan, fmt.Errorf("an analytic child is a child cluster of the default topology")
		}
		if err := childModeOf(parent, &plan, req); err != nil {
			return plan, err
		}
		// the plugin installed, and granted by the seat's plan (an enterprise tier)
		if err := parent.ReplicationPluginAllowed(plan.Destination); err != nil {
			return plan, err
		}
		var err error
		if manifest, err = parent.ReplicationPluginManifest(plan.Destination); err != nil {
			return plan, err
		}
		// the index mode into PostgreSQL is the enterprise edition's (one plugin, two editions)
		if postgres && plan.Mode == "index" && manifest.Edition != "enterprise" && slices.ContainsFunc(plan.Indexes, func(i config.ReplicationPluginIndex) bool { return !i.TableMode() }) {
			return plan, fmt.Errorf("the index mode into PostgreSQL needs the enterprise edition of %s: this instance has its public edition (table mode)", cluster.ReplicationPluginMariaDBPostgreSQLCDC)
		}
		// a destination written out of the binlog: a replica of the child would not follow it
		if (manifest.SingleServer || postgres) && req.DBCount > 1 {
			return plan, fmt.Errorf("a child of the destination %s has 1 database: its replicas would not receive the copies", plan.Destination)
		}
	}
	plan.DBCount = req.DBCount
	if plan.DBCount == 0 {
		// ColumnStore: equal servers, each a UM and a PM holding a dbroot (#2021)
		plan.DBCount = mode.dbCount
		if manifest.SingleServer || postgres {
			plan.DBCount = 1
		}
	}
	if plan.DBCount < 1 || plan.DBCount > childMaxDBCount {
		return plan, fmt.Errorf("dbCount must be between 1 and %d", childMaxDBCount)
	}
	if mode.staging && plan.DBCount != stagingDBCount {
		plan.Notes = append(plan.Notes, fmt.Sprintf("the built-in staging refresh needs %d databases (a master and 2 replicas): with %d, set topology-staging-refresh-script", stagingDBCount, plan.DBCount))
	}
	plan.DBImage = req.DBImage
	if plan.DBImage == "" {
		plan.DBImage = parent.Conf.ProvDbImg
		if columnstore {
			plan.DBImage = childColumnstoreImage
		}
		if postgres {
			plan.DBImage = childPostgresImage
		} else if manifest.Image != "" {
			img, err := childDestinationImage(manifest, parent)
			if err != nil {
				return plan, err
			}
			plan.DBImage = img
		}
	}
	if plan.S3Provider, err = childS3Provider(parent, req.S3Provider, mode, plan.Destination, manifest); err != nil {
		return plan, err
	}
	if postgres {
		plan.Notes = append(plan.Notes, "one PostgreSQL server ("+plan.DBImage+"), active-passive: OpenSVC moves it with its data volume (prov-db-volume-data-failover) when its node is lost; the CDC link keeps its position in PostgreSQL and resumes there", "configurator tag: analytic (PostgreSQL's parallel query settings)")
	} else {
		plan.Notes = append(plan.Notes, "configurator tags: the parent's ("+parent.Conf.ProvTags+")")
	}
	if tags := childEngineTags(parent.Conf, plan.DBImage, plan.Indexes); len(tags) > 0 {
		plan.Notes = append(plan.Notes, "configurator tags added for the indexes' engines: "+strings.Join(tags, ", "))
	}
	if plan.S3Provider != "" {
		plan.Notes = append(plan.Notes, "the S3 provider "+plan.S3Provider+" of "+parent.Name+" is copied into the child (keys encrypted) and backs its MariaDB S3 engine: prov-db-s3-provider "+plan.S3Provider+", s3 db tag added")
	}
	if columnstore {
		plan.Notes = append(plan.Notes, "each table of the parent's backup is converted to ColumnStore at the seed: keys removed, types widened or mapped (the log lists every change)")
		plan.Notes = append(plan.Notes, fmt.Sprintf("%d ColumnStore servers, each its own failover service holding a dbroot; the master is seeded, the others replicate its schema", plan.DBCount))
	}
	if plan.Destination != "" && plan.Mode == "index" && len(plan.IndexNames) > 0 {
		plan.Notes = append(plan.Notes, "index mode: the indexes "+strings.Join(plan.IndexNames, ", ")+" are filled by "+cluster.CanonicalReplicationPluginName(plan.Destination)+" (or each index's own destination) from a SELECT on a consistent snapshot of the parent, then its binlog; every table keeps replicating natively")
	} else if plan.Destination != "" && plan.Mode != "index" {
		plan.Notes = append(plan.Notes, "the tables of "+plan.Tables+" are copied on the child at the seed (never on the parent) by the replication plugin "+cluster.CanonicalReplicationPluginName(plan.Destination)+", which feeds them from the parent's binlog (a replication of the child's master, beside its channel from the parent); a table it cannot hold stays as it is, replicated natively, with a state giving the reason")
		if len(manifest.Tags) > 0 {
			plan.Notes = append(plan.Notes, "configurator tags added: "+strings.Join(manifest.Tags, ", "))
		}
		plan.Notes = append(plan.Notes, "replication-plugin-merge-interval 0 applies each checkpoint to the copies; more accumulates them in an InnoDB staging merged at that period, cheaper for large or busy tables")
	}
	dbu, notes, err := childDBU(parent.Conf.ProvDbDbu, req.DBU, plan.Destination != "", columnstore)
	if err != nil {
		return plan, err
	}
	plan.DBUPerNode = dbu
	plan.Notes = append(plan.Notes, notes...)
	plan.Proxy = childProxyType(parent)
	if postgres {
		plan.Proxy = "" // the parent's proxy routes MariaDB; the PostgreSQL child is read directly
	}
	// Its own GTID domain: the child master replicates from the parent and takes its own
	// writes (staging doc, prov-db-domain). The domain of its name, the rule of every
	// cluster, never one derived from the parent's: two children of a parent kept apart, a
	// child moved under another or meshed later keeps its domain. The parent's is the one
	// its configurator renders (an explicit prov-db-domain included).
	plan.Domain = configurator.ReplicationDomainOfName(plan.Name)
	if parentDomain := parent.Configurator.GetConfigReplicationDomain(parent.Name); plan.Domain == parentDomain {
		return plan, fmt.Errorf("the GTID domain of %s (%s) is the one of its parent %s: choose another name", plan.Name, plan.Domain, parent.Name)
	}
	// Two channels, two names (staging doc): the child master replicates from the parent's
	// master through the parent's replication-source-name, the same on both sides; the
	// child's own replicas through the child's, which must differ (the same name made the
	// child master a Relay of the parent's, the cluster masterless: dev3, 2026-10-12).
	plan.SourceName = parent.Conf.MasterConn
	plan.OwnSourceName = mode.ownSourceName
	if plan.OwnSourceName == plan.SourceName {
		return plan, fmt.Errorf("parent %s replicates through replication-source-name %q, the name the %s cluster's own channel would take: change the parent's", parent.Name, plan.SourceName, strings.ToLower(mode.kind))
	}
	plan.BackupLogicalType = parent.Conf.BackupLogicalType
	if backupErr != nil {
		return plan, backupErr
	}
	// last: the plan says yes only when the creation would (childCapacityCheck, both)
	if err := repman.childCapacityCheck(plan); err != nil {
		return plan, err
	}
	return plan, nil
}

// childCapacityCheck is the plan gate of a create-staging or create-child, run by the plan
// (confirm false) and by the creation, before anything is created: the new cluster's
// reservation, DBU per node × databases and the proxy's APU, must fit the plan pot like any
// plan sold (ResourceManager.CanPlanIncrease, the gate of ChangePlanUnits and of an app add).
// An unknown capacity never gates.
func (repman *ReplicationManager) childCapacityCheck(plan ChildPlan) error {
	if repman.resourceManager == nil {
		return nil
	}
	dbu := plan.DBUPerNode
	if dbu < 1 {
		dbu = 1 // the floor of a node's plan (planUnitSpec)
	}
	if ok, why := repman.resourceManager.CanPlanIncrease("", cluster.ProfileDatabase, float64(dbu*plan.DBCount)); !ok {
		return repman.childCapacityRefusal(fmt.Errorf("%s cluster %s refused: %s", strings.ToLower(plan.Kind), plan.Name, why))
	}
	if plan.Proxy != "" && repman.Conf != nil {
		apu := repman.Conf.ProvProxyApu
		if apu < 1 {
			apu = 1
		}
		if ok, why := repman.resourceManager.CanPlanIncrease("", cluster.ProfileCompute, float64(apu)); !ok {
			return repman.childCapacityRefusal(fmt.Errorf("%s cluster %s refused: %s", strings.ToLower(plan.Kind), plan.Name, why))
		}
	}
	return nil
}

// childS3Provider checks a create-child's s3Provider: a provider of the parent that can back
// the child's S3 engine (a bucket, keys of its own), a child only; without one, a destination
// whose plugin needs the s3 tag (the S3 CDC destination) is refused with the parent's names.
func childS3Provider(parent *cluster.Cluster, name string, mode childMode, destination string, manifest wire.PluginManifest) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		if slices.Contains(manifest.Tags, "s3") {
			return "", fmt.Errorf("the destination %s writes S3 tables: s3Provider must name an S3 provider of %s with a bucket, the backend of the child's S3 engine (its S3 providers: %s)",
				destination, parent.Name, strings.Join(parent.S3ProviderNames(), ", "))
		}
		return "", nil
	}
	if mode.staging {
		return "", fmt.Errorf("s3Provider is for a child cluster")
	}
	if _, err := parent.S3EngineProvider(name); err != nil {
		return "", err
	}
	return name, nil
}

// childDumpClients lists the settings that give a child the parent's dump and restore clients
// (a MySQL parent sets its MySQL ones) when it runs the parent's image: the default is the
// MariaDB client, which can not dump MySQL 8.4. Only the paths that differ from the child's,
// as setting name and value. A child on another image keeps the default, the dump client check
// names a mismatch.
func childDumpClients(child, parent *config.Config, image string) [][2]string {
	if image != parent.ProvDbImg {
		return nil
	}
	var set [][2]string
	for _, p := range []struct{ key, child, parent string }{
		{"backup-mysqldump-path", child.BackupMysqldumpPath, parent.BackupMysqldumpPath},
		{"backup-mysqlclient-path", child.BackupMysqlclientPath, parent.BackupMysqlclientPath},
		{"backup-mysqlbinlog-path", child.BackupMysqlbinlogPath, parent.BackupMysqlbinlogPath},
	} {
		if p.child != p.parent {
			set = append(set, [2]string{p.key, p.parent})
		}
	}
	return set
}

// childXtrabackupImage is the XtraBackup image a child gets from its parent: the parent's, when
// the child runs the parent's database image (an explicit image matches one server version);
// empty otherwise, the child keeps its default. On a MySQL/Percona image the jobs container gets
// its tools from it, socat among them, through which dbjobs reaches replication-manager.
func childXtrabackupImage(parent *config.Config, image string) string {
	if image != parent.ProvDbImg {
		return ""
	}
	return parent.ProvDbDockerXtrabackupImg
}

// CreateChildCluster creates the planned cluster for a creator already authorised
// (clusterAddAuthorize), configures it and adds its servers, then provisions and seeds
// it in the background. Every step is recorded on the new cluster (CINF0014 while it
// runs, WARN0239 where it stopped); a cluster left half-built is kept, never dropped
// behind the creator's back.
func (repman *ReplicationManager) CreateChildCluster(parent *cluster.Cluster, plan ChildPlan, mode childMode, username string, sso bool, selfService bool, remoteAddr string) (*cluster.Cluster, error) {
	// the capacity again: the pot may have moved since the plan; a refusal creates nothing
	if err := repman.childCapacityCheck(plan); err != nil {
		return nil, err
	}
	cl, err := repman.createCluster(plan.Name, cluster.ClusterForm{ClusterName: plan.Name, Orchestrator: plan.Orchestrator}, username, sso, selfService, remoteAddr)
	if err != nil {
		return nil, err
	}
	stepName := ""
	step := func(s string) {
		stepName = s
		cl.SetStagingCreation(cluster.StagingCreation{Kind: mode.kind, Parent: parent.Name, Step: s})
	}
	fail := func(err error) error {
		cl.SetStagingCreation(cluster.StagingCreation{Kind: mode.kind, Parent: parent.Name, Step: stepName, Error: err.Error()})
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s cluster %s from %s stopped at %s: %s", mode.kind, cl.Name, parent.Name, stepName, err)
		return err
	}

	step("configuration")
	// the parent's owners own the child: its accounts with their roles and grants (a child
	// created as admin was invisible in the GUI to the parent's own users)
	if added, err := cl.InheritAPIUsers(parent); err != nil {
		return cl, fail(err)
	} else if len(added) > 0 {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Child cluster %s: accounts of %s inherited: %s", cl.Name, parent.Name, strings.Join(added, ", "))
	}
	if parent.Conf.ProvOrchestratorCluster != cl.Conf.ProvOrchestratorCluster {
		if err := cl.SetProvOrchestratorCluster(parent.Conf.ProvOrchestratorCluster); err != nil {
			return cl, fail(err)
		}
	}
	if plan.DBImage != "" && plan.DBImage != cl.Conf.ProvDbImg {
		if err := repman.SetClusterSetting(cl, "prov-db-image", plan.DBImage); err != nil {
			return cl, fail(err)
		}
	}
	// the parent's database nodes: a child placed where its parent may run (a node list the
	// parent narrowed, a destination image present on those nodes only)
	if parent.Conf.ProvAgents != "" && parent.Conf.ProvAgents != cl.Conf.ProvAgents {
		if err := repman.SetClusterSetting(cl, "prov-db-agents", parent.Conf.ProvAgents); err != nil {
			return cl, fail(err)
		}
	}
	if mode.staging {
		if err := repman.SetClusterSetting(cl, "topology-staging", "true"); err != nil {
			return cl, fail(err)
		}
	}
	// the parent's configurator tags (#2013): the child replays its data and writes, it
	// needs its server configuration (preprod: belair's noforcepk, its tables without a
	// primary key refused by the child's default innodb tag); a topology adds its own on
	// top (columnstore: mcs, below)
	postgres := isPostgresChild(plan.Destination)
	if postgres {
		// PostgreSQL's own configuration, with the parallel query settings of an analytic server
		cl.AddDBTagConfig(cluster.AnalyticDBTag)
	} else {
		cl.SetDBTagsConfig(parent.Configurator.Tags(configurator.TypeDB))
	}
	// and its own: the tag of each index's engine (the child's engines are its own, not the parent's)
	for _, tag := range childEngineTags(parent.Conf, plan.DBImage, plan.Indexes) {
		if !cl.Configurator.HaveTag(configurator.TypeDB, tag) {
			cl.AddDBTagConfig(tag)
		}
	}
	if plan.S3Provider != "" {
		if err := cl.UseS3EngineProviderOf(parent, plan.S3Provider); err != nil {
			return cl, fail(err)
		}
	}
	// before the bootstrap: it reads the target (#2012)
	if plan.Topology != "" {
		if err := repman.SetClusterSetting(cl, "topology-target", plan.Topology); err != nil {
			return cl, fail(err)
		}
	}
	if plan.Destination != "" {
		for _, kv := range [][2]string{{"replication-plugin-tables", plan.Tables}, {"replication-plugin-destination", plan.Destination}} {
			if err := repman.SetClusterSetting(cl, kv[0], kv[1]); err != nil {
				return cl, fail(err)
			}
		}
		// index mode: the named indexes, before the seed writes the plugin with them
		for _, idx := range plan.Indexes {
			if err := cl.PutReplicationPluginIndex(idx); err != nil {
				return cl, fail(err)
			}
		}
	}
	// a MariaDB child's GTID domain, channel name and backup tool (a PostgreSQL child has none of
	// them: no channel from the parent, its own backups)
	if !postgres {
		if err := repman.SetClusterSetting(cl, "prov-db-domain", plan.Domain); err != nil {
			return cl, fail(err)
		}
		if err := repman.SetClusterSetting(cl, "replication-source-name", plan.OwnSourceName); err != nil {
			return cl, fail(err)
		}
		// the parent's backup tool: the logical backup started after the seed, and later
		// refreshes, use the parent's (dev3: the default mysqldump failed, the parent runs mydumper)
		if err := repman.SetClusterSetting(cl, "backup-logical-type", plan.BackupLogicalType); err != nil {
			return cl, fail(err)
		}
	}
	// the parent's clients, saved as the child's settings; the setting reads the client versions
	// again, they decide the options (--ssl-mode of a MySQL 8 client, not --ssl)
	for _, s := range childDumpClients(cl.Conf, parent.Conf, plan.DBImage) {
		if err := repman.SetClusterSetting(cl, s[0], s[1]); err != nil {
			return cl, fail(err)
		}
	}
	// before the servers are provisioned: their jobs containers get their tools from it
	if img := childXtrabackupImage(parent.Conf, plan.DBImage); img != "" {
		if err := repman.SetClusterSetting(cl, "prov-db-docker-xtrabackup-img", img); err != nil {
			return cl, fail(err)
		}
	}
	// the DB resource from the plan's DBU before the servers are provisioned (1 DBU = 1 core /
	// 4GB / 20GB / 1000 IOPS): the configurator sizes InnoDB from it (#2124)
	if plan.DBUPerNode > 0 {
		cl.AlignDBResourceToPlan(plan.DBUPerNode)
	}
	// The parent's monitoring and replication accounts, same name same password (staging
	// doc): provisioned identical, nothing to restore from the parent's backup.
	for _, key := range []string{"db-servers-credential", "replication-credential"} {
		if err := repman.SetClusterSetting(cl, key, parent.Conf.Secrets.Get(key).Value); err != nil {
			return cl, fail(err)
		}
	}
	if err := repman.SetClusterSetting(cl, "replication-multisource-head-clusters", parent.Name); err != nil {
		return cl, fail(err)
	}

	step("servers")
	for i := 1; i <= plan.DBCount; i++ {
		if postgres {
			// A PostgreSQL server is an engine app rendered from the infrastructure's postgres
			// template (the Cloud18 PostgreSQL members' path): its service mounts PostgreSQL's
			// data on the template's failover volume and registers itself as the server
			// host:5432/postgres. The database template would render a MariaDB service with
			// PostgreSQL's image (data under /var/lib/mysql, off the volume, MYSQL_* env):
			// RapidSpace 02/12, the first dm-dwh-pg never provisioned.
			if err := cl.AddSeededApp(fmt.Sprintf("db%d", i), "5432", "", childPostgresTemplate, false); err != nil {
				return cl, fail(err)
			}
			// the plan's DBU, never the template's app size
			cl.SizeEngineAppsFromDBPlan()
			continue
		}
		if err := cl.AddSeededServer(fmt.Sprintf("db%d:3306", i)); err != nil {
			return cl, fail(err)
		}
	}
	if plan.Proxy != "" {
		// The parent's proxy admin credential. The rendered ProxySQL config declares
		// admin and external with the password of the credential secrets; ProxySQL
		// accepts admin only locally, so replication-manager must log in with the
		// parent's user (external), not the default admin (dev3, ERR00051): the
		// secrets through the setting the GUI's Set Credentials uses, the login user
		// through the proxy add.
		key, cred, user, confPass := childProxyCredential(parent, plan.Proxy)
		if key != "" {
			if err := repman.SetClusterSetting(cl, key, cred); err != nil {
				return cl, fail(err)
			}
		}
		if err := cl.AddSeededProxy(plan.Proxy, plan.Proxy+"1", "3306", user, confPass); err != nil {
			return cl, fail(err)
		}
	}
	// after the servers: the plan ledger counts DBU per node x nodes
	if delta := plan.DBUPerNode - cl.Conf.ProvDbDbu; plan.DBUPerNode > 0 && delta != 0 {
		step("plan")
		if err := cl.ChangePlanUnits(cluster.PlanUnitDBU, delta); err != nil {
			return cl, fail(err)
		}
	}
	cl.Save()

	// the new cluster dropped meanwhile (or replaced by a reload): stop waiting for it
	gone := func() bool { return repman.getClusterByName(cl.Name) != cl }
	go func() {
		// a panic here must never take replication-manager down (#1998 review)
		defer func() {
			if r := recover(); r != nil {
				fail(fmt.Errorf("panic: %v", r))
			}
		}()
		step("orchestrator nodes")
		if err := cl.WaitOrchestratorNodes(childNodesWait, gone); err != nil {
			fail(err)
			return
		}
		step("provision")
		if err := cl.Bootstrap(); err != nil {
			fail(err)
			return
		}
		step("master")
		deadline := time.Now().Add(childMasterWait)
		for cl.GetMaster() == nil {
			if gone() {
				fail(errors.New("the cluster was dropped"))
				return
			}
			if time.Now().After(deadline) {
				// a release the registry has no image for fails its pull here: the image said
				fail(fmt.Errorf("no master after %s: no database came up from the image %s (a tag the registry does not have fails its pull)", childMasterWait, cl.Conf.ProvDbImg))
				return
			}
			time.Sleep(time.Second)
		}
		step("seed from " + parent.Name)
		seed := cl.SeedChildFromParent
		if mode.staging {
			seed = cl.SeedFromParent
		}
		if err := seed(parent); err != nil {
			fail(err)
			return
		}
		cl.SetStagingCreation(cluster.StagingCreation{Kind: mode.kind, Parent: parent.Name, Step: "done", Done: true})
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "%s cluster %s created from %s", mode.kind, cl.Name, parent.Name)
	}()
	return cl, nil
}

// handlerMuxClusterCreateStaging creates a staging cluster of a cluster (#1988).
//
// @Summary Create a staging cluster of this cluster
// @Description Plans (confirm false) or creates (confirm true) a staging cluster of {clusterName}, named <clusterName>-staging unless a name is given: same orchestrator, database image unless dbImage is given, DBU per node and proxy type, dbCount databases (default 3), topology-staging on, this cluster as head cluster; provisioned, then seeded from this cluster's logical backup, data only (the staging cluster keeps its own accounts). Needs cluster-staging on this cluster and the right to create a cluster. The progress is the state CINF0014 on the new cluster, WARN0239 where it stopped.
// @Tags ClusterActions
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Parent cluster name"
// @Param request body ChildRequest false "name, dbImage, dbCount, topology (child only), destination, mode (table or index), tables (table mode), indexes (index mode: name, sql, slaveSchema, slaveTable, targetEngine, destination), s3Provider, dbu, confirm; the plan lists childTypes, each enabled or with its reason"
// @Success 200 {object} ChildPlan "The plan (confirm false)"
// @Success 202 {object} ChildPlan "Creation started (confirm true)"
// @Failure 400 {object} ChildPlanRefusal "Refused: a plan (confirm false) answers its reason (no logical backup on the parent, orchestrator, name taken...) with the kinds of child; a creation (confirm true) the reason as text"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No cluster"
// @Failure 500 {string} string "Created and kept, then stopped: the cluster name, the step and the reason (WARN0239)"
// @Router /api/clusters/{clusterName}/actions/create-staging [post]
func (repman *ReplicationManager) handlerMuxClusterCreateStaging(w http.ResponseWriter, r *http.Request) {
	repman.createChildClusterRoute(w, r, childModeStaging)
}

// createChildClusterRoute serves create-staging and create-child: the parent's ACL
// (cluster-staging or cluster-replication, by route), the cluster-creation rights, the
// plan, then the creation on confirm.
func (repman *ReplicationManager) createChildClusterRoute(w http.ResponseWriter, r *http.Request, mode childMode) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	parent := repman.getClusterByName(mux.Vars(r)["clusterName"])
	if parent == nil {
		http.Error(w, "No cluster", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, parent); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	username, sso, selfService, status, reason := repman.clusterAddAuthorize(r)
	if status != 0 {
		http.Error(w, reason, status)
		return
	}
	var req ChildRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "Error in request: "+err.Error(), http.StatusBadRequest)
		return
	}
	plan, err := repman.PlanChildCluster(parent, req, mode)
	if err != nil {
		if !req.Confirm {
			writePlanRefusal(w, parent, plan, err)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !req.Confirm {
		repman.jsonResponse(plan, w)
		return
	}
	if cl, err := repman.CreateChildCluster(parent, plan, mode, username, sso, selfService, r.RemoteAddr); err != nil {
		if cl == nil {
			// refused before anything was created
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// created, then stopped: never answered as a refusal, a retry would only meet
		// "already exists" (#1998 review)
		http.Error(w, fmt.Sprintf("cluster %s was created and kept, its creation stopped: %s (WARN0239 on it): fix the cause and reseed it from its parent, or drop it", cl.Name, err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(plan)
}

// handlerMuxClusterCreateChild creates a child cluster of a cluster (#1997).
//
// @Summary Create a child cluster of this cluster
// @Description Plans (confirm false) or creates (confirm true) a child cluster of {clusterName}, named <clusterName>-child unless a name is given, to test a migration under this cluster's writes: same orchestrator, database image unless dbImage is given (a newer release to test), DBU per node, accounts and proxy type, dbCount databases (default 2), GTID domain this cluster's + 1, this cluster as head cluster; provisioned, then seeded from this cluster's logical backup, data only, its master replicating from this cluster's master through the parent's replication-source-name and its replicas following it through the child's own (child). Needs cluster-replication on this cluster and the right to create a cluster. The progress is the state CINF0014 on the new cluster, WARN0239 where it stopped.
// @Tags ClusterActions
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Parent cluster name"
// @Param request body ChildRequest false "name, dbImage, dbCount, topology (child only), destination, mode (table or index), tables (table mode), indexes (index mode: name, sql, slaveSchema, slaveTable, targetEngine, destination), s3Provider, dbu, confirm; the plan lists childTypes, each enabled or with its reason"
// @Success 200 {object} ChildPlan "The plan (confirm false)"
// @Success 202 {object} ChildPlan "Creation started (confirm true)"
// @Failure 400 {object} ChildPlanRefusal "Refused: a plan (confirm false) answers its reason (no logical backup on the parent, orchestrator, name taken...) with the kinds of child; a creation (confirm true) the reason as text"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No cluster"
// @Failure 500 {string} string "Created and kept, then stopped: the cluster name, the step and the reason (WARN0239)"
// @Router /api/clusters/{clusterName}/actions/create-child [post]
func (repman *ReplicationManager) handlerMuxClusterCreateChild(w http.ResponseWriter, r *http.Request) {
	repman.createChildClusterRoute(w, r, childModeChild)
}

// CreateChildClusterAs is the MCP cluster-create-staging and cluster-create-child tools:
// the route (kind staging or child), called over the loopback with the principal's own
// credential, so its checks (the parent's ACL, the right to create a cluster, the
// self-service rules) apply exactly as over REST.
func (repman *ReplicationManager) CreateChildClusterAs(p *repmanmcp.Principal, parent string, kind string, spec repmanmcp.ChildClusterSpec) (int, string, error) {
	if p == nil || p.Bearer == "" {
		return 0, "", errors.New("no credential on this request to act as you on this instance")
	}
	if kind != "staging" && kind != "child" {
		return 0, "", fmt.Errorf("unknown kind %q", kind)
	}
	sess := &peerSession{callBase: repman.loopbackAPI(), token: p.Bearer}
	status, body, err := sess.call(http.MethodPost, "/api/clusters/"+url.PathEscape(parent)+"/actions/create-"+kind, spec)
	return status, strings.TrimSpace(string(body)), err
}

// childDestinationImage is the default image of a child of a destination plugin: its
// manifest's image, "{version}" replaced by the parent master's release as the monitor parsed
// it (DBVersion, X.Y.Z): the child runs the parent's exact release, its engine package built
// for it. No list of releases: when the registry has no such tag, the child's provisioning
// fails on the pull, with its state.
func childDestinationImage(m wire.PluginManifest, parent *cluster.Cluster) (string, error) {
	if !strings.Contains(m.Image, "{version}") {
		return m.Image, nil
	}
	pm := parent.GetMaster()
	if pm == nil || pm.DBVersion == nil {
		return "", fmt.Errorf("the image of the destination %s follows the parent's release, and %s has no master to read it from", m.Name, parent.Name)
	}
	return destinationImageFor(m, parent.Name, pm.DBVersion)
}

// destinationImageFor is the image of manifest m for the parent release v, refused when the
// manifest names a flavor and the parent is of another (a MySQL parent of a MariaDB engine).
func destinationImageFor(m wire.PluginManifest, parent string, v *version.Version) (string, error) {
	if m.Flavor != "" && !strings.EqualFold(m.Flavor, v.Flavor) {
		return "", fmt.Errorf("the destination %s exists for %s, and %s's master runs %s %s", m.Name, m.Flavor, parent, v.Flavor, v.ToString())
	}
	return strings.ReplaceAll(m.Image, "{version}", v.ToString()), nil
}

// isPostgresChild: a child fed by repl-mariadb-postgresql-cdc (any of its names), a PostgreSQL
// server of the active-passive topology.
func isPostgresChild(destination string) bool {
	return destination != "" && cluster.CanonicalReplicationPluginName(destination) == cluster.ReplicationPluginMariaDBPostgreSQLCDC
}
