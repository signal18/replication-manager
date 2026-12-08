// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Stephane Varoqui <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/misc"
)

// App configurator (#1850, first step): an app template names an engine with
// prov-app-configurator; the engine's moduleset (collector export, embedded as
// share/opensvc/moduleset_<engine>.svc.mrm.db.json) is rendered with tokens computed
// from the APP's plan (its memory, cores, iops) and handed to the container as one
// config key, appConfiguratorScriptKey: a shell script that writes every file at its
// path. The template's start command runs it before the engine, so a resize followed
// by a restart re-renders the files. Only the unfiltered rulesets are rendered: tags
// are the next step.

const (
	appConfiguratorScriptKey  = "APP_CONFIGURATOR_SCRIPT"
	appConfiguratorPathPrefix = "%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%"
)

var (
	appConfiguratorEngineRe = regexp.MustCompile(`^[a-z0-9]+$`)
	appConfiguratorTokenRe  = regexp.MustCompile(`%%ENV:[A-Z0-9_]+%%`)
)

type appConfiguratorFile struct {
	Path    string
	Content string
}

// loadAppConfiguratorModule reads the moduleset of an engine. Like the database
// configurator (Configurator.ReloadComplianceFromDataDir), it prefers the copy the back
// office pushes through the pull repo (pluginDataDir/moduleset_<engine>.svc.mrm.db.json,
// synced by syncPluginDataFromPull) when it parses and carries rulesets, so a ruleset
// changed on the collector reaches the apps without a new binary; otherwise it reads the
// embedded export. pluginDataDir empty = embedded only. Read at each render, no cache: a
// refreshed copy applies to the next render.
func loadAppConfiguratorModule(pluginDataDir, engine string) (*config.Compliance, error) {
	module, _, err := loadAppConfiguratorModuleFrom(pluginDataDir, engine)
	return module, err
}

// appConfiguratorSourcePull, appConfiguratorSourceEmbedded: where a render's moduleset came
// from (AppConfiguratorView).
const (
	appConfiguratorSourcePull     = "pull"
	appConfiguratorSourceEmbedded = "embedded"
)

// loadAppConfiguratorModuleFrom is loadAppConfiguratorModule, and which copy it read: the back
// office's pull copy or the embedded export.
func loadAppConfiguratorModuleFrom(pluginDataDir, engine string) (*config.Compliance, string, error) {
	if !appConfiguratorEngineRe.MatchString(engine) {
		return nil, "", fmt.Errorf("prov-app-configurator %q: an engine name such as postgres is expected", engine)
	}
	name := "moduleset_" + engine + ".svc.mrm.db.json"
	if pluginDataDir != "" {
		if b, err := os.ReadFile(filepath.Join(pluginDataDir, name)); err == nil {
			module := &config.Compliance{}
			if json.Unmarshal(b, module) == nil && len(module.Rulesets) > 0 {
				return module, appConfiguratorSourcePull, nil
			}
		}
	}
	file := "opensvc/" + name
	b, err := share.EmbededDbModuleFS.ReadFile(file)
	if err != nil {
		return nil, "", fmt.Errorf("prov-app-configurator %q: no moduleset %s", engine, file)
	}
	module := &config.Compliance{}
	if err := json.Unmarshal(b, module); err != nil {
		return nil, "", fmt.Errorf("prov-app-configurator %q: %s does not parse: %w", engine, file, err)
	}
	return module, appConfiguratorSourceEmbedded, nil
}

// appConfiguratorPluginDataDir is where the back office's moduleset copies land
// (ShareDir/plugins/data), the directory the database configurator reloads from.
func (cluster *Cluster) appConfiguratorPluginDataDir() string {
	if cluster == nil || cluster.Conf == nil || cluster.Conf.ShareDir == "" {
		return ""
	}
	return filepath.Join(cluster.Conf.ShareDir, "plugins", "data")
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

// renderAppConfiguratorFiles renders the file variables of the engine's unfiltered
// rulesets. A token the app cannot resolve refuses the render: an empty value in a
// configuration file is worse than no file.
func renderAppConfiguratorFiles(module *config.Compliance, engine string, env map[string]string) ([]appConfiguratorFile, error) {
	type fileVar struct {
		Path    string `json:"path"`
		Content string `json:"fmt"`
	}
	files := []appConfiguratorFile{}
	missing := map[string]bool{}
	for _, rule := range module.Rulesets {
		if !strings.HasPrefix(rule.Name, engine+".svc.mrm.db.cnf") || rule.Filter != "" {
			continue
		}
		for _, variable := range rule.Variables {
			if variable.Class != "file" {
				continue
			}
			var f fileVar
			if err := json.Unmarshal([]byte(variable.Value), &f); err != nil {
				return nil, fmt.Errorf("moduleset %s variable %s does not parse: %w", engine, variable.Name, err)
			}
			if !strings.HasPrefix(f.Path, appConfiguratorPathPrefix+"/") || strings.HasSuffix(f.Path, "/") {
				continue
			}
			fpath := path.Clean(strings.TrimPrefix(f.Path, appConfiguratorPathPrefix))
			for _, token := range appConfiguratorTokenRe.FindAllString(fpath+f.Content, -1) {
				if _, ok := env[token]; !ok {
					missing[token] = true
				}
			}
			files = append(files, appConfiguratorFile{Path: misc.ExtractKey(fpath, env), Content: misc.ExtractKey(f.Content, env)})
		}
	}
	if len(missing) > 0 {
		tokens := make([]string, 0, len(missing))
		for t := range missing {
			tokens = append(tokens, t)
		}
		sort.Strings(tokens)
		return nil, fmt.Errorf("moduleset %s uses tokens an app does not provide: %s", engine, strings.Join(tokens, ", "))
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// appConfiguratorScript is the POSIX shell script that writes the rendered files. Each
// file travels in a quoted here-document, so nothing in a content is expanded. The files are
// readable by all (umask 022): the start command writes them as root, the engine reads them as
// its own user, and an image entrypoint may leave umask 0077 (Valkey's: its server could not
// open its configuration file).
func appConfiguratorScript(files []appConfiguratorFile) string {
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
	env["%%ENV:SVC_NAMESPACE%%"] = cluster.Name
	env["%%ENV:SVC_NAME%%"] = app.Name
	env["%%ENV:SERVER_PORT%%"] = app.Port
	return env
}

// appConfiguratorDatabaseEngines are the configurator engines that are databases: an app
// naming one is a database ENGINE SERVER of the cluster (a monitored server, its agents in
// prov-db-agents, the database plan, the database priority). Any other engine (php)
// configures an application runtime: the app stays an app, sized by its own APU plan.
var appConfiguratorDatabaseEngines = map[string]bool{"postgres": true, "mariadb": true, "mysql": true}

// isDatabaseEngineApp tells whether an app's configurator names a database engine, the
// one rule every "engine server" decision goes through.
func isDatabaseEngineApp(appcnf *config.AppConfig) bool {
	return appcnf != nil && appConfiguratorDatabaseEngines[strings.TrimSpace(appcnf.ProvAppConfigurator)]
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

// AppConfiguratorScript renders the configuration of an app that names an engine.
//
// A monitored server renders from the DATABASE configurator (server.GetEnv(), the prov-db-*
// plan): the database plan is the source of truth for a server's sizing, its moduleset and
// its DBU; the app plan only initialized it (initDBSizingFromEngineApp). An engine app that
// is not a server (an application's own store) renders from its app plan.
func (cluster *Cluster) AppConfiguratorScript(app *App) (string, error) {
	v := cluster.renderAppConfigurator(app, false)
	if v.Error != "" {
		return "", fmt.Errorf("%s", v.Error)
	}
	files := make([]appConfiguratorFile, len(v.Files))
	for i, f := range v.Files {
		files[i] = appConfiguratorFile(f)
	}
	return appConfiguratorScript(files), nil
}

// AppConfiguratorFile is one file a configurator renders: its path in the container and its
// content.
type AppConfiguratorFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// AppConfiguratorView is an app's configurator as the API and the GUI show it, rendered without
// restarting anything: its engine (prov-app-configurator, "" none), the moduleset's copy (pull,
// embedded), the plan it was sized from (the app's, or the database plan for an engine server)
// and its values, the tokens, the files the start command writes, and the error that stops the
// render, if any.
type AppConfiguratorView struct {
	Engine   string                `json:"engine"`
	Source   string                `json:"source,omitempty"`
	Plan     string                `json:"plan,omitempty"`
	MemoryMB int                   `json:"memoryMb"`
	Cores    int                   `json:"cores"`
	Iops     int                   `json:"iops"`
	Tokens   map[string]string     `json:"tokens,omitempty"`
	Files    []AppConfiguratorFile `json:"files"`
	Error    string                `json:"error,omitempty"`
}

// AppConfiguratorView renders the configuration of an app that names an engine, as the API
// shows it: the script's render, where a token whose name says it is a secret
// (config.IsSecretVariableName: password, secret, key...) reads <redacted> in the tokens and in the
// files (F10). The tokens are the ones the engine's moduleset uses, not the whole environment.
func (cluster *Cluster) AppConfiguratorView(app *App) AppConfiguratorView {
	return cluster.renderAppConfigurator(app, true)
}

// renderAppConfigurator renders the configuration of an app that names an engine: the view
// (redacted) and the script (AppConfiguratorScript, not redacted) come from it.
//
// A monitored server renders from the DATABASE configurator (server.GetEnv(), the prov-db-*
// plan): the database plan is the source of truth for a server's sizing, its moduleset and
// its DBU; the app plan only initialized it (initDBSizingFromEngineApp). An engine app that
// is not a server (an application's own store) renders from its app plan.
func (cluster *Cluster) renderAppConfigurator(app *App, redact bool) AppConfiguratorView {
	v := AppConfiguratorView{Files: []AppConfiguratorFile{}}
	if app == nil || app.AppConfig == nil {
		v.Error = "no app"
		return v
	}
	v.Engine = strings.TrimSpace(app.AppConfig.ProvAppConfigurator)
	if v.Engine == "" {
		return v
	}
	module, source, err := loadAppConfiguratorModuleFrom(cluster.appConfiguratorPluginDataDir(), v.Engine)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	v.Source = source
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
	// the tokens the moduleset uses (the path tokens excepted), with the values rendered
	v.Tokens = map[string]string{}
	for _, rule := range module.Rulesets {
		for _, variable := range rule.Variables {
			for _, token := range appConfiguratorTokenRe.FindAllString(variable.Value, -1) {
				if val, ok := env[token]; ok && token != "%%ENV:POD%%" && token != "%%ENV:SVC_CONF_ENV_BASE_DIR%%" {
					v.Tokens[strings.TrimSuffix(strings.TrimPrefix(token, "%%ENV:"), "%%")] = val
				}
			}
		}
	}
	files, err := renderAppConfiguratorFiles(module, v.Engine, env)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	if len(files) == 0 {
		v.Error = fmt.Sprintf("moduleset %s renders no file for an app", v.Engine)
		return v
	}
	for _, f := range files {
		v.Files = append(v.Files, AppConfiguratorFile(f))
	}
	return v
}

// initDBSizingFromEngineApp initializes the database plan of the cluster from the plan of
// the first engine app that becomes one of its servers: prov-db-memory, prov-db-cpu-cores,
// prov-db-disk-size, prov-db-disk-iops and prov-db-agents. Once only: with an engine server
// already there, the database plan is the one in force and the app plan is not consulted.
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
	// a value defined in the cluster's configuration file (immutable) is the operator's:
	// the file would win again at the next restart, so it is kept and said
	set := func(key, v string, apply func(string)) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if cluster.IsVariableImmutable(key) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "%s is defined in the cluster configuration file: kept, the plan of %s would have set %s", key, app.Name, v)
			return
		}
		apply(v)
	}
	set("prov-db-memory", cluster.GetAppMemory(app.AppConfig), cluster.SetDBMemorySize)
	set("prov-db-cpu-cores", cluster.GetAppCores(app.AppConfig), cluster.SetDBCores)
	set("prov-db-disk-size", cluster.GetAppDisk(app.AppConfig), cluster.SetDBDiskSize)
	set("prov-db-disk-iops", cluster.GetAppDiskIops(app.AppConfig), cluster.SetDBDiskIOPS)
	set("prov-db-agents", cluster.GetAppAgents(app.AppConfig), func(v string) { cluster.SetProvDbAgents(v) })
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Database plan of the cluster initialized from the plan of %s: memory %s, cores %s, disk %s, iops %s, agents %s", app.Name, cluster.Conf.ProvMem, cluster.Conf.ProvCores, cluster.Conf.ProvDisk, cluster.Conf.ProvIops, cluster.Conf.ProvAgents)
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
