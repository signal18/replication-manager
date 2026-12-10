// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Stephane Varoqui <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
)

// App configurator (#1850; CONFIGURATOR_TYPES.md): an app's configurator type is the one its monitor
// declares (App.ConfiguratorType: its database server's, rdbms db, postgres postgres, a product
// monitor's). The cluster's configurator part of that type (configurator.Module: its moduleset, the
// embedded export or the back office's pull copy, its tags in force) renders the app's files with
// tokens computed from a plan, handed to the container as one config key, appConfiguratorScriptKey:
// a shell script that writes every file at its path. The template's start command runs it before
// the engine, so a resize followed by a restart re-renders the files.

const appConfiguratorScriptKey = "APP_CONFIGURATOR_SCRIPT"

// AppMonitorModePostgres: the app-monitor-mode of a PostgreSQL engine app, a server of the cluster
// watched by the rdbms-family monitor (its server row), configurator type postgres.
const AppMonitorModePostgres = "postgres"

// appConfiguratorTypeOf is the configurator type the monitor mode of an app's configuration
// declares: rdbms db, postgres postgres, a product monitor its own, "" for a check without one
// (port, ping, http...). App.ConfiguratorType prefers the running server's.
func appConfiguratorTypeOf(cnf *config.AppConfig) string {
	if cnf == nil {
		return ""
	}
	switch mode := strings.ToLower(strings.TrimSpace(cnf.AppMonitorMode)); mode {
	case AppMonitorModeRDBMS:
		return configurator.TypeDB
	case AppMonitorModePostgres:
		return configurator.TypePostgres
	default:
		if m, ok := appProductMonitorByName(mode); ok {
			return m.ConfiguratorType()
		}
	}
	return ""
}

// PostgresWalSizingTag is the postgres tag of the WAL base sizing (collector ruleset
// postgres.svc.mrm.db.cnf.walsizing), which the PostgreSQL monitor relies on (appMonitorTags).
const PostgresWalSizingTag = "walsizing"

// appMonitorTags are the configurator tags an app's monitor relies on and the consumer that claims
// them: a product monitor's (AppProductMonitorTags: the php pool status), the PostgreSQL monitor's
// WAL base sizing (a 1 GB max_wal_size is wrong for any sized server). Tags a 3.1 instance never
// matches, so a 4.0.1 configuration reaches only the 4.0.1 apps.
func appMonitorTags(app *App) (string, []string) {
	mode := strings.ToLower(strings.TrimSpace(app.AppConfig.AppMonitorMode))
	if mode == AppMonitorModePostgres || app.ConfiguratorType() == configurator.TypePostgres {
		return "monitor:postgres", []string{PostgresWalSizingTag}
	}
	if m, ok := appProductMonitorByName(mode); ok {
		if mt, ok := m.(AppProductMonitorTags); ok {
			return "monitor:" + m.Product(), mt.ConfiguratorTags()
		}
	}
	return "", nil
}

// appMonitorModeOfEngine is the monitor mode of an app whose configuration named the engine of the
// former prov-app-configurator: the monitor that declares that configurator type ("" none).
func appMonitorModeOfEngine(engine string) string {
	switch engine {
	case "postgres":
		return AppMonitorModePostgres
	case "mariadb", "mysql":
		return AppMonitorModeRDBMS
	}
	for _, name := range AppProductMonitorNames() {
		if m, _ := appProductMonitorByName(name); m != nil && m.ConfiguratorType() == engine {
			return name
		}
	}
	return ""
}

// migrateAppConfigurator (CONFIGURATOR_TYPES.md section 6, no compatibility layer): an app
// configuration or a template written before the configurator types names its engine with
// prov-app-configurator; the engine becomes the app's monitor mode, the monitor that declares that
// type, and the key is cleared (a load-only field, never written back). It returns what it did for
// the log, "" when there was nothing to migrate.
func migrateAppConfigurator(cnf *config.AppConfig) string {
	if cnf == nil {
		return ""
	}
	engine := strings.ToLower(strings.TrimSpace(cnf.ProvAppConfigurator))
	if engine == "" {
		return ""
	}
	cnf.ProvAppConfigurator = ""
	mode := appMonitorModeOfEngine(engine)
	if mode == "" {
		return fmt.Sprintf("prov-app-configurator %q dropped: no monitor declares that configurator type", engine)
	}
	cur := strings.ToLower(strings.TrimSpace(cnf.AppMonitorMode))
	if appConfiguratorTypeOf(cnf) == appConfiguratorTypeOf(&config.AppConfig{AppMonitorMode: mode}) {
		return fmt.Sprintf("prov-app-configurator %q dropped: app-monitor-mode %s declares it", engine, cur)
	}
	cnf.AppMonitorMode = mode
	if cur == "" {
		cur = "port"
	}
	return fmt.Sprintf("prov-app-configurator %q replaced by app-monitor-mode %s (was %s)", engine, mode, cur)
}

// appConfiguratorSizing derives the sizing tokens from an app plan. The token names are
// the ones the moduleset was written with (the MariaDB names); the values follow the
// usual split of a dedicated instance: a quarter of the memory for the shared cache, a
// quarter shared between the sessions, a sixteenth for maintenance.
func appConfiguratorSizing(memMB, cores, iops int) map[string]string {
	if memMB < 256 {
		memMB = 256
	}
	if cores < 1 {
		cores = 1
	}
	if iops < 1 {
		iops = 200
	}
	connections := 100
	if memMB < 1024 {
		connections = 50
	}
	clamp := func(v, lo, hi int) int {
		if v < lo {
			return lo
		}
		if v > hi {
			return hi
		}
		return v
	}
	phpOpcache := clamp(memMB/16, 64, 256)
	phpPool := max(0, memMB-128-phpOpcache)
	phpChildren := clamp(phpPool/64, 2, 8*cores)
	phpMinSpare := max(1, phpChildren/8)
	phpMaxSpare := max(phpMinSpare, phpChildren/2)
	s := strconv.Itoa
	mb := func(v int) string { return strconv.FormatInt(int64(v)*1024*1024, 10) } // bytes
	return map[string]string{
		// ClickHouse (clickhouse ruleset), in bytes: the server stops at 85% of the app memory
		// (the rest for the process outside its tracker); the caches a sixteenth each (marks,
		// uncompressed blocks), the index marks a sixty-fourth, the query cache a thirty-second;
		// one query up to 60% of the memory, its GROUP BY and ORDER BY spilling to disk past a
		// quarter; a query over every core. The merge pool keeps its default (16): under 20 free
		// entries a MergeTree table refuses its mutations
		"%%ENV:SVC_CONF_ENV_CLICKHOUSE_MAX_SERVER_MEMORY%%":  mb(memMB * 85 / 100),
		"%%ENV:SVC_CONF_ENV_CLICKHOUSE_MARK_CACHE%%":         mb(clamp(memMB/16, 64, 5120)),
		"%%ENV:SVC_CONF_ENV_CLICKHOUSE_INDEX_MARK_CACHE%%":   mb(clamp(memMB/64, 16, 5120)),
		"%%ENV:SVC_CONF_ENV_CLICKHOUSE_UNCOMPRESSED_CACHE%%": mb(clamp(memMB/16, 64, 8192)),
		"%%ENV:SVC_CONF_ENV_CLICKHOUSE_QUERY_CACHE%%":        mb(clamp(memMB/32, 16, 1024)),
		"%%ENV:SVC_CONF_ENV_CLICKHOUSE_MAX_QUERY_MEMORY%%":   mb(memMB * 60 / 100),
		"%%ENV:SVC_CONF_ENV_CLICKHOUSE_EXTERNAL_SPILL%%":     mb(memMB / 4),
		"%%ENV:SVC_CONF_ENV_CLICKHOUSE_MAX_THREADS%%":        s(cores),
		// Elasticsearch (elasticsearch ruleset): the JVM heap half the app memory (the rest for the
		// file system cache Lucene reads through), at most 31 GB (compressed object pointers)
		"%%ENV:SVC_CONF_ENV_ES_HEAP%%": s(clamp(memMB/2, 256, 31744)),
		// Kafka (kafka ruleset): the broker's heap a third of the memory, at most 6 GB (the log is
		// read through the page cache, not the heap); network threads one per core from 3, I/O
		// threads two per core from 8 (the broker's defaults)
		"%%ENV:SVC_CONF_ENV_KAFKA_HEAP%%":            s(clamp(memMB/3, 256, 6144)),
		"%%ENV:SVC_CONF_ENV_KAFKA_NETWORK_THREADS%%": s(clamp(cores, 3, 32)),
		"%%ENV:SVC_CONF_ENV_KAFKA_IO_THREADS%%":      s(clamp(2*cores, 8, 64)),
		// Memcached (memcached ruleset): the item memory 75% of the app memory in MB, a worker
		// thread per core from 4 (its default)
		"%%ENV:SVC_CONF_ENV_MEMCACHED_MEMORY%%":  s(memMB * 75 / 100),
		"%%ENV:SVC_CONF_ENV_MEMCACHED_THREADS%%": s(clamp(cores, 4, 64)),
		// Valkey (valkey ruleset): maxmemory 70% of the app memory in MB (the rest for the fork of
		// a rewrite of its append-only file and the buffers), an I/O thread per core up to 8
		"%%ENV:SVC_CONF_ENV_VALKEY_MAXMEMORY%%":  s(memMB * 70 / 100),
		"%%ENV:SVC_CONF_ENV_VALKEY_IO_THREADS%%": s(clamp(cores, 1, 8)),
		// RabbitMQ (rabbitmq ruleset): its memory alarm at 60% of the app memory in MB, an absolute
		// value: without a container memory limit the relative default reads the host's memory
		"%%ENV:SVC_CONF_ENV_RABBITMQ_MEMORY%%":         s(memMB * 60 / 100),
		"%%ENV:SVC_CONF_ENV_MAX_CONNECTIONS%%":         s(connections),
		"%%ENV:SVC_CONF_ENV_INNODB_BUFFER_POOL_SIZE%%": s(memMB / 4),
		"%%ENV:SVC_CONF_ENV_JOIN_BUFFER_SIZE%%":        s(clamp(memMB/4/connections, 1, 64)),
		"%%ENV:SVC_CONF_ENV_TMP_TABLE_SIZE%%":          s(clamp(memMB/128, 8, 64)),
		"%%ENV:SVC_CONF_ENV_MAX_SESSION_MEM_USED%%":    s(clamp(memMB/16, 16, 2048)),
		"%%ENV:SVC_CONF_ENV_MAX_CORES%%":               s(clamp(cores, 2, 64)),
		"%%ENV:NODES_CPU_CORES%%":                      s(cores),
		"%%ENV:SVC_CONF_ENV_INNODB_READ_IO_THREADS%%":  s(clamp(iops/50, 1, 256)),
		"%%ENV:SVC_CONF_ENV_INNODB_WRITE_IO_THREADS%%": s(clamp(iops/50, 1, 256)),
		"%%ENV:SVC_CONF_ENV_INNODB_PURGE_THREADS%%":    s(clamp(cores, 1, 5)),
		"%%ENV:CHECKPOINTIOPS%%":                       s(iops),
		"%%ENV:SVC_CONF_ENV_MAX_IOPS%%":                s(iops * 2),
		// PHP (php ruleset): opcache memory/16 in [64,256] MB, workers of 64 MB in what
		// is left after 128 MB for the web server and the master, 2 to 8 per core,
		// memory_limit 4 workers in [128 MB, half the pool]
		"%%ENV:SVC_CONF_ENV_PHP_OPCACHE_MEMORY%%":        s(phpOpcache),
		"%%ENV:SVC_CONF_ENV_PHP_FPM_MAX_CHILDREN%%":      s(phpChildren),
		"%%ENV:SVC_CONF_ENV_PHP_FPM_MIN_SPARE_SERVERS%%": s(phpMinSpare),
		"%%ENV:SVC_CONF_ENV_PHP_FPM_MAX_SPARE_SERVERS%%": s(phpMaxSpare),
		"%%ENV:SVC_CONF_ENV_PHP_FPM_START_SERVERS%%":     s(phpMinSpare + (phpMaxSpare-phpMinSpare)/2),
		"%%ENV:SVC_CONF_ENV_PHP_MEMORY_LIMIT%%":          s(clamp(4*64, 128, max(128, phpPool/2))),
	}
}

// appConfiguratorScript is the POSIX shell script that writes the rendered files. Each
// file travels in a quoted here-document, so nothing in a content is expanded. The files are
// readable by all (umask 022): the start command writes them as root, the engine reads them as
// its own user, and an image entrypoint may leave umask 0077 (Valkey's: its server could not
// open its configuration file).
func appConfiguratorScript(files []configurator.AppFile) string {
	var b strings.Builder
	b.WriteString("set -e\numask 022\n")
	for i, f := range files {
		marker := fmt.Sprintf("__REPMAN_CONFIGURATOR_EOF_%d__", i)
		fmt.Fprintf(&b, "mkdir -p '%s'\ncat > '%s' <<'%s'\n%s", path.Dir(f.Path), f.Path, marker, f.Content)
		if !strings.HasSuffix(f.Content, "\n") {
			b.WriteString("\n")
		}
		b.WriteString(marker + "\n")
	}
	return b.String()
}

// appConfiguratorEnv is the token map of one app: its identity plus the sizing from
// its own plan.
func (cluster *Cluster) appConfiguratorEnv(app *App) map[string]string {
	memMB, _ := config.ParseUnitMeasurementToInt("M,bytes,required", cluster.GetAppMemory(app.AppConfig), true)
	cores, _ := strconv.Atoi(strings.TrimSpace(cluster.GetAppCores(app.AppConfig)))
	iops, _ := strconv.Atoi(strings.TrimSpace(app.AppConfig.ProvAppDiskIops))
	env := appConfiguratorSizing(memMB, cores, iops)
	for k, v := range manticoreConfiguratorSizing(int(memMB), cores) {
		env[k] = v
	}
	diskGB, _ := config.ParseUnitMeasurementToInt("G,bytes,required", cluster.GetAppDisk(app.AppConfig), true)
	env["%%ENV:SVC_CONF_ENV_PG_MAX_WAL_SIZE%%"] = strconv.FormatInt(configurator.PGMaxWalSizeMB(int64(diskGB)), 10)
	env["%%ENV:SVC_NAMESPACE%%"] = cluster.Name
	env["%%ENV:SVC_NAME%%"] = app.Name
	env["%%ENV:SERVER_PORT%%"] = app.Port
	return env
}

// isDatabaseEngineApp tells whether an app is a database ENGINE SERVER of the cluster (a
// monitored server, its agents in prov-db-agents, the database plan, the database priority): its
// monitor is the rdbms family's (app-monitor-mode rdbms or postgres), the one rule every "engine
// server" decision goes through. Any other app (php, a product) stays an app, sized by its own plan.
func isDatabaseEngineApp(appcnf *config.AppConfig) bool {
	if appcnf == nil {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(appcnf.AppMonitorMode))
	return mode == AppMonitorModeRDBMS || mode == AppMonitorModePostgres
}

// engineServerOfApp returns the monitored server an engine app runs, nil when the app is
// not a server of the cluster (a PostgreSQL that is an application's own store).
func (cluster *Cluster) engineServerOfApp(app *App) *ServerMonitor {
	if app == nil || !isDatabaseEngineApp(app.AppConfig) {
		return nil
	}
	for _, s := range cluster.Servers {
		if s != nil && s.Port == app.Port && (s.Host == app.Host || s.Name == app.Name) {
			return s
		}
	}
	return nil
}

// AppConfiguratorScript renders the configuration of an app whose monitor declares a configurator
// type ("" for an app without one).
func (cluster *Cluster) AppConfiguratorScript(app *App) (string, error) {
	v := cluster.appConfiguratorRender(app, false)
	if v.Error != "" {
		return "", fmt.Errorf("%s", v.Error)
	}
	if v.Type == "" {
		return "", nil
	}
	return appConfiguratorScript(v.Files), nil
}

// AppConfiguratorView is an app's configurator as the API and the GUI show it, rendered without
// restarting anything: its type (the one its monitor declares, "" none), the moduleset and its copy
// (pull, embedded, accepted), the tags of the type that selected a ruleset, the plan it was sized
// from (the app's, or the database plan for an engine server) and its values, the tokens, the files
// the start command writes, and the error that stops the render, if any.
type AppConfiguratorView struct {
	Type      string `json:"type"`
	Moduleset string `json:"moduleset,omitempty"`
	Source    string `json:"source,omitempty"`
	// SingleFile: the type deploys one configuration file, its tags merged into it (a product
	// without includes, #1495); false: one fragment file per tag
	SingleFile bool                   `json:"singleFile"`
	Tags       []string               `json:"tags"`
	Plan       string                 `json:"plan,omitempty"`
	MemoryMB   int                    `json:"memoryMb"`
	Cores      int                    `json:"cores"`
	Iops       int                    `json:"iops"`
	Tokens     map[string]string      `json:"tokens,omitempty"`
	Files      []configurator.AppFile `json:"files"`
	Error      string                 `json:"error,omitempty"`
}

// AppConfiguratorView renders the configuration of an app, as the API shows it: the script's
// render, where a token whose name says it is a secret (config.IsSecretVariableName: password,
// secret, key...) reads <redacted> in the tokens and in the files (F10). The tokens are the ones the
// type's moduleset uses, not the whole environment.
func (cluster *Cluster) AppConfiguratorView(app *App) AppConfiguratorView {
	return cluster.appConfiguratorRender(app, true)
}

// appConfiguratorRender renders the configuration of an app through the cluster's configurator
// part of its type (Configurator.RenderAppFiles, filtered by the type's tags): the view (redacted)
// and the script (AppConfiguratorScript, not redacted) come from it.
//
// A monitored server renders from the DATABASE configurator (server.GetEnv(), the prov-db-*
// plan): the database plan is the source of truth for a server's sizing, its moduleset and
// its DBU; the app plan only initialized it (initDBSizingFromEngineApp). An app that is not a
// server renders from its app plan.
func (cluster *Cluster) appConfiguratorRender(app *App, redact bool) AppConfiguratorView {
	v := AppConfiguratorView{Files: []configurator.AppFile{}, Tags: []string{}}
	if app == nil || app.AppConfig == nil {
		v.Error = "no app"
		return v
	}
	v.Type = app.ConfiguratorType()
	if v.Type == "" {
		return v
	}
	module, err := cluster.Configurator.EnsureModule(v.Type)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	v.Moduleset, v.Source = module.Moduleset, module.Source
	v.SingleFile = cluster.Configurator.SingleFile(v.Type)
	mem, _ := config.ParseUnitMeasurementToInt("M,bytes,required", cluster.GetAppMemory(app.AppConfig), true)
	v.MemoryMB = int(mem)
	v.Cores, _ = strconv.Atoi(strings.TrimSpace(cluster.GetAppCores(app.AppConfig)))
	v.Iops, _ = strconv.Atoi(strings.TrimSpace(app.AppConfig.ProvAppDiskIops))
	v.Plan = "app"
	env := cluster.appConfiguratorEnv(app)
	if server := cluster.engineServerOfApp(app); server != nil {
		env = server.GetEnv()
		env["%%ENV:SVC_NAMESPACE%%"] = cluster.Name
		env["%%ENV:SVC_NAME%%"] = app.Name
		env["%%ENV:SERVER_PORT%%"] = app.Port
		v.Plan = "database"
		dbMem, _ := config.ParseUnitMeasurementToInt("M,bytes,required", cluster.Conf.ProvMem, true)
		v.MemoryMB = int(dbMem)
		v.Cores, _ = strconv.Atoi(strings.TrimSpace(cluster.Conf.ProvCores))
		v.Iops, _ = strconv.Atoi(strings.TrimSpace(cluster.Conf.ProvIops))
	}
	if redact {
		for k := range env {
			if config.IsSecretVariableName(k) {
				env[k] = config.RedactedValue
			}
		}
	}
	v.Tokens = cluster.Configurator.AppTokens(v.Type, env)
	files, tags, err := cluster.Configurator.RenderAppFiles(v.Type, env)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	if len(files) == 0 {
		v.Error = fmt.Sprintf("moduleset %s renders no file for an app", v.Moduleset)
		return v
	}
	v.Files, v.Tags = files, tags
	return v
}

// initDBSizingFromEngineApp initializes the database plan of the cluster from the plan of
// the first engine app that becomes one of its servers: prov-db-memory, prov-db-cpu-cores,
// prov-db-disk-size, prov-db-disk-iops and prov-db-agents. Once only, and only a plan nobody
// set: it is called at every config push of the app (a tag push, a resize, a template push),
// so the "once" is the plan itself, never the server count. The plan is initialized only while
// prov-db-memory was never set (dbPlanValueNeverSet: still the setting's default, which the
// saved config does not even keep, and not in the cluster configuration file); the
// initialization sets it, so no later push initializes again. Within it, a key is taken from
// the app plan only when it was never set either: a value the operator, the API or the file
// set is kept. With an engine server already there, the database plan is the one in force and
// the app plan is not consulted. The initialization is saved (Save: the config change events
// record it) and logged once. Before this guard, a single-server PostgreSQL cluster pushing a
// configurator tag had its operator-set prov-db-memory replaced by the app's at every push.
func (cluster *Cluster) initDBSizingFromEngineApp(app *App) {
	server := cluster.engineServerOfApp(app)
	if server == nil {
		return
	}
	for _, s := range cluster.Servers {
		if s != nil && s != server && cluster.appIsEngineServer(s) {
			return
		}
	}
	if !cluster.dbPlanValueNeverSet("prov-db-memory", cluster.Conf.ProvMem) {
		return // the database plan is set: the one in force
	}
	var done []string
	set := func(key, current, v string, apply func(string)) {
		v = strings.TrimSpace(v)
		if v == "" || v == strings.TrimSpace(current) {
			return
		}
		if cluster.IsVariableImmutable(key) {
			// a value defined in the cluster's configuration file (immutable) is the
			// operator's: the file would win again at the next restart, so it is kept and said
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "%s is defined in the cluster configuration file: kept, the plan of %s would have set %s", key, app.Name, v)
			return
		}
		if !cluster.dbPlanValueNeverSet(key, current) {
			return // set by the operator or the API: kept
		}
		apply(v)
		done = append(done, key+" "+v)
	}
	set("prov-db-memory", cluster.Conf.ProvMem, cluster.GetAppMemory(app.AppConfig), cluster.SetDBMemorySize)
	set("prov-db-cpu-cores", cluster.Conf.ProvCores, cluster.GetAppCores(app.AppConfig), cluster.SetDBCores)
	set("prov-db-disk-size", cluster.Conf.ProvDisk, cluster.GetAppDisk(app.AppConfig), cluster.SetDBDiskSize)
	set("prov-db-disk-iops", cluster.Conf.ProvIops, cluster.GetAppDiskIops(app.AppConfig), cluster.SetDBDiskIOPS)
	set("prov-db-agents", cluster.Conf.ProvAgents, cluster.GetAppAgents(app.AppConfig), func(v string) { cluster.SetProvDbAgents(v) })
	if len(done) == 0 {
		return
	}
	cluster.Save()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Database plan of the cluster initialized once from the plan of %s: %s", app.Name, strings.Join(done, ", "))
}

// dbPlanValueNeverSet: a database plan key still holds the setting's default (the saved config
// keeps only the values that differ from it, SaveConfigFile) and is not defined in the cluster's
// configuration file. Memory and disk compare by size, whatever the unit they were written in
// ("4G" and "4096" are the same plan). A key without a known default is never set while empty.
func (cluster *Cluster) dbPlanValueNeverSet(key, current string) bool {
	if cluster.IsVariableImmutable(key) {
		return false
	}
	current = strings.TrimSpace(current)
	def, ok := cluster.Conf.DefaultFlagMap[key]
	if !ok || def == nil {
		return current == ""
	}
	d := strings.TrimSpace(fmt.Sprintf("%v", def))
	if d == current {
		return true
	}
	unit := ""
	switch key {
	case "prov-db-memory":
		unit = "M,bytes,required"
	case "prov-db-disk-size":
		unit = "G,bytes,required"
	}
	if unit == "" || current == "" {
		return false
	}
	dv, derr := config.ParseUnitMeasurementToInt(unit, d, true)
	cv, cerr := config.ParseUnitMeasurementToInt(unit, current, true)
	return derr == nil && cerr == nil && dv == cv
}

// manticoreConfiguratorSizing is the searchd sizing of a Manticore app (moduleset manticore,
// manticore.conf), from its plan. searchd has no memory cap of its own: what it holds is the
// tables' RAM chunks (each table's rt_mem_limit, set by the CDC: an eighth of the memory shared by
// the partitions of an index, as much again for a version reloading beside it), and caches whose
// worst case multiplies by the disk chunks: secondary_index_block_cache is per attribute AND per
// disk chunk (8 MB by default: 14 attributes over 29 partitions of several chunks each passed the
// 16 GB of a 16 GB app with a live index and a version, OOM-killed, a test host 07-08/12), so it
// is 1 MB per 16 GB; the docstore and query caches a 128th each; one chunk merge at a time
// (parallel_chunk_merges) beside the loads; the threads the cores.
func manticoreConfiguratorSizing(memMB, cores int) map[string]string {
	if memMB < 256 {
		memMB = 256
	}
	if cores < 1 {
		cores = 1
	}
	s := strconv.Itoa
	return map[string]string{
		"%%ENV:SVC_CONF_ENV_MANTICORE_THREADS%%":               s(min(cores, 64)),
		"%%ENV:SVC_CONF_ENV_MANTICORE_SI_BLOCK_CACHE_MB%%":     s(min(max(memMB/16384, 1), 8)),
		"%%ENV:SVC_CONF_ENV_MANTICORE_DOCSTORE_CACHE_MB%%":     s(min(max(memMB/128, 8), 256)),
		"%%ENV:SVC_CONF_ENV_MANTICORE_QCACHE_BYTES%%":          strconv.FormatInt(int64(min(max(memMB/128, 16), 256))<<20, 10),
		"%%ENV:SVC_CONF_ENV_MANTICORE_PARALLEL_CHUNK_MERGES%%": "1",
	}
}
