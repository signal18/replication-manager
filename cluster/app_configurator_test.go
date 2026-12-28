package cluster

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	phpmon "github.com/signal18/replication-manager/plugins/monitors/php"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
)

func TestAppConfiguratorSizing(t *testing.T) {
	env := appConfiguratorSizing(4096, 2, 0)
	for token, want := range map[string]string{
		"%%ENV:SVC_CONF_ENV_INNODB_BUFFER_POOL_SIZE%%": "1024", // a quarter of the memory
		"%%ENV:SVC_CONF_ENV_MAX_CONNECTIONS%%":         "100",
		"%%ENV:SVC_CONF_ENV_JOIN_BUFFER_SIZE%%":        "10",  // a quarter shared by the sessions
		"%%ENV:SVC_CONF_ENV_MAX_SESSION_MEM_USED%%":    "256", // a sixteenth
		"%%ENV:SVC_CONF_ENV_INNODB_PURGE_THREADS%%":    "2",
		"%%ENV:CHECKPOINTIOPS%%":                       "200", // no declared iops
	} {
		if env[token] != want {
			t.Fatalf("%s = %s, want %s", token, env[token], want)
		}
	}
	small := appConfiguratorSizing(512, 0, 0)
	if small["%%ENV:SVC_CONF_ENV_MAX_CONNECTIONS%%"] != "50" || small["%%ENV:SVC_CONF_ENV_INNODB_BUFFER_POOL_SIZE%%"] != "128" || small["%%ENV:SVC_CONF_ENV_INNODB_PURGE_THREADS%%"] != "1" {
		t.Fatalf("small plan: %v", small)
	}
}

// The embedded PostgreSQL moduleset renders for an app through the configurator part of type
// postgres: every token it uses is provided, the files land on absolute paths, and the script writes
// them byte for byte.
func TestAppConfiguratorPostgresModuleset(t *testing.T) {
	var c configurator.Configurator
	if _, err := c.EnsureModule(configurator.TypePostgres); err != nil {
		t.Fatal(err)
	}
	files, tags, err := c.RenderAppFiles(configurator.TypePostgres, appConfiguratorSizing(2048, 2, 1000))
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 0 || len(files) != 2 || files[0].Path != "/etc/postgresql/replication-manager.d/01_memory.conf" || files[1].Path != "/etc/postgresql/replication-manager.d/02_vacuum.conf" {
		t.Fatalf("files: %+v tags %v", files, tags)
	}
	// the WAL base sizing comes with the tag walsizing (its monitor ensures it), never without
	c.AddTag(configurator.TypePostgres, PostgresWalSizingTag)
	env := appConfiguratorSizing(2048, 2, 1000)
	env["%%ENV:SVC_CONF_ENV_PG_MAX_WAL_SIZE%%"] = strconv.FormatInt(configurator.PGMaxWalSizeMB(500), 10)
	wal, tags, err := c.RenderAppFiles(configurator.TypePostgres, env)
	if err != nil || len(wal) != 3 || tags[0] != PostgresWalSizingTag || !strings.Contains(wal[2].Content, "max_wal_size = 25600MB") || !strings.Contains(wal[2].Content, "wal_compression = lz4") {
		t.Fatalf("walsizing: %v %v %+v", err, tags, wal)
	}
	if configurator.PGMaxWalSizeMB(10) != 4096 || configurator.PGMaxWalSizeMB(10000) != 65536 {
		t.Fatal("max_wal_size bounded to [4 GB, 64 GB]")
	}
	for _, want := range []string{"shared_buffers = 512MB", "max_connections = 100", "maintenance_work_mem = 128MB"} {
		if !strings.Contains(files[0].Content, want) {
			t.Fatalf("memory file misses %q:\n%s", want, files[0].Content)
		}
	}
	for _, want := range []string{"autovacuum_max_workers = 2", "autovacuum_vacuum_cost_limit = 1000"} {
		if !strings.Contains(files[1].Content, want) {
			t.Fatalf("vacuum file misses %q:\n%s", want, files[1].Content)
		}
	}
	for _, f := range files {
		if strings.Contains(f.Content, "%%") {
			t.Fatalf("unresolved token in %s:\n%s", f.Path, f.Content)
		}
	}

	// the script, run by a real shell under a scratch root, writes the same bytes
	root := t.TempDir()
	for i := range files {
		files[i].Path = filepath.Join(root, files[i].Path)
	}
	cmd := exec.Command("sh")
	cmd.Stdin = strings.NewReader(appConfiguratorScript(files))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script failed: %v %s", err, out)
	}
	for _, f := range files {
		got, err := os.ReadFile(f.Path)
		want := f.Content
		if !strings.HasSuffix(want, "\n") {
			want += "\n"
		}
		if err != nil || string(got) != want {
			t.Fatalf("%s: %v\n%q\nwant\n%q", f.Path, err, got, want)
		}
	}
}

func TestAppConfiguratorRefusals(t *testing.T) {
	var c configurator.Configurator
	if _, err := c.EnsureModule("../etc"); err == nil {
		t.Fatal("a type is one of the registry")
	}
	if _, _, err := c.RenderAppFiles(configurator.TypePHP, nil); err == nil {
		t.Fatal("a type whose moduleset is not loaded does not render")
	}
	c.EnsureModule(configurator.TypePostgres)
	if _, _, err := c.RenderAppFiles(configurator.TypePostgres, map[string]string{}); err == nil || !strings.Contains(err.Error(), "SVC_CONF_ENV_MAX_CONNECTIONS") {
		t.Fatalf("a token the app does not provide refuses the render, naming it: %v", err)
	}
}

// The copy the back office pushes into ShareDir/plugins/data wins over the embedded export when it
// parses and has rulesets, as for every type; a broken or empty copy falls back to the embedded one.
func TestAppConfiguratorPrefersPluginDataCopy(t *testing.T) {
	dir := t.TempDir()
	var c configurator.Configurator
	embedded, err := c.EnsureModule(configurator.TypePHP)
	if err != nil || len(embedded.Compliance.Rulesets) == 0 {
		t.Fatalf("embedded php moduleset: %v", err)
	}
	b, _ := json.Marshal(embedded.Compliance)
	refreshed := strings.Replace(string(b), "pm.max_requests = 500", "pm.max_requests = 777", 1)
	if refreshed == string(b) {
		t.Fatal("embedded php moduleset no longer carries pm.max_requests = 500")
	}
	file := filepath.Join(dir, "moduleset_php.svc.mrm.db.json")
	if err := os.WriteFile(file, []byte(refreshed), 0644); err != nil {
		t.Fatal(err)
	}
	pulled := configurator.Configurator{PluginDataDir: dir}
	m, err := pulled.EnsureModule(configurator.TypePHP)
	if err != nil || m.Source != "pull" {
		t.Fatalf("source %v %v", m, err)
	}
	files, _, err := pulled.RenderAppFiles(configurator.TypePHP, appConfiguratorSizing(1024, 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	joined := ""
	for _, f := range files {
		joined += f.Content
	}
	if !strings.Contains(joined, "pm.max_requests = 777") {
		t.Fatalf("the plugins/data copy was not used:\n%s", joined)
	}
	for _, broken := range []string{"{not json", `{"rulesets":[]}`} {
		os.WriteFile(file, []byte(broken), 0644)
		fallback := configurator.Configurator{PluginDataDir: dir}
		m, err := fallback.EnsureModule(configurator.TypePHP)
		if err != nil || m.Source != "embedded" || len(m.Compliance.Rulesets) != len(embedded.Compliance.Rulesets) {
			t.Fatalf("%q: no fallback to the embedded export: %v", broken, err)
		}
	}
}

// A php app configures an application runtime: the app is never a database engine server, so it
// renders from its own APU plan (the php tokens), even next to a monitored server on its host and
// port, takes no database placement and no database priority.
func TestAppConfiguratorPhpIsNotAnEngineServer(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{MasterSlavePgStream: true, ProvAgents: "n1,n2,n3"}}
	cl.Name = "c1"
	php := &config.AppConfig{AppHost: "php1", AppPort: "80", AppMonitorMode: "php", ProvAppMem: "2048", ProvAppCpuCores: "2", ProvAppAgents: "n1,n2,n3"}
	app := &App{Name: "php1", Host: "php1", Port: "80", AppConfig: php}
	cl.Apps = append(cl.Apps, app)
	// what an earlier build registered: a server on the app's host and port
	server := &ServerMonitor{Name: "php1", Host: "php1", Port: "80"}
	cl.Servers = append(cl.Servers, server)
	if cl.engineServerOfApp(app) != nil || cl.engineAppOfServer(server) != nil || cl.appIsEngineServer(server) {
		t.Fatal("a php app is matched as an engine server")
	}
	cl.placeReplicatedEngineMember(php)
	if php.ProvAppAgents != "n1,n2,n3" {
		t.Fatalf("a php app takes a replicated member placement: %q", php.ProvAppAgents)
	}
	if prio := cl.OpenSVCGetAppDefaultSection(app)["priority"]; prio == openSVCPriorityDatabase {
		t.Fatal("a php app takes the database priority")
	}
	script, err := cl.AppConfiguratorScript(app)
	if err != nil {
		t.Fatal(err)
	}
	sizing := appConfiguratorSizing(2048, 2, 0)
	for _, want := range []string{
		"/etc/php/8.4/fpm/pool.d/zzz-cloud18-sizing.conf",
		"pm.max_children = " + sizing["%%ENV:SVC_CONF_ENV_PHP_FPM_MAX_CHILDREN%%"],
		"opcache.memory_consumption = " + sizing["%%ENV:SVC_CONF_ENV_PHP_OPCACHE_MEMORY%%"],
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("php render misses %q:\n%s", want, script)
		}
	}
}

// The configurator view of an app: the type its monitor declares, the moduleset and its copy, the
// plan it was sized from and its values, the tokens and the rendered files (the script is made from
// the same render); an app whose monitor declares no type has none.
func TestAppConfiguratorView(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.Name = "c1"
	php := &config.AppConfig{AppHost: "php1", AppPort: "80", AppMonitorMode: "php", ProvAppMem: "2048", ProvAppCpuCores: "2"}
	app := &App{Name: "php1", Host: "php1", Port: "80", AppConfig: php}
	v := cl.AppConfiguratorView(app)
	if v.Error != "" || v.Type != configurator.TypePHP || v.Moduleset != "php.svc.mrm.db" || v.Source != "embedded" || v.Plan != "app" || v.MemoryMB != 2048 || v.Cores != 2 || len(v.Files) == 0 {
		t.Fatalf("%+v", v)
	}
	// the tokens the moduleset uses, never the path tokens
	if v.Tokens["SVC_CONF_ENV_PHP_FPM_MAX_CHILDREN"] == "" || v.Tokens["POD"] != "" || v.Tokens["SVC_CONF_ENV_BASE_DIR"] != "" || len(v.Files) < 2 {
		t.Fatalf("tokens %v files %v", v.Tokens, v.Files)
	}
	script, err := cl.AppConfiguratorScript(app)
	if err != nil || !strings.Contains(script, v.Files[0].Content) {
		t.Fatalf("the script is the view's render: %v", err)
	}
	// the pool status the php monitor reads comes with the tag it ensures, never without
	if strings.Contains(script, "pm.status_path") || len(v.Tags) != 0 {
		t.Fatalf("the pool status is rendered without its tag:\n%s", script)
	}
	if err := cl.AddTypeTag(configurator.TypePHP, phpmon.StatusTag, "monitor:php"); err != nil {
		t.Fatal(err)
	}
	v = cl.AppConfiguratorView(app)
	script, _ = cl.AppConfiguratorScript(app)
	if !strings.Contains(script, "listen "+phpmon.FPMStatusPort+";") || !strings.Contains(script, "pm.status_path = /fpm-status") || len(v.Tags) != 1 || v.Tags[0] != phpmon.StatusTag {
		t.Fatalf("the php render with the tag status serves no pool status on %s (tags %v):\n%s", phpmon.FPMStatusPort, v.Tags, script)
	}
	php.AppMonitorMode = "http"
	if v := cl.AppConfiguratorView(app); v.Type != "" || v.Error != "" || len(v.Files) != 0 {
		t.Fatalf("no type: %+v", v)
	}
	if s, err := cl.AppConfiguratorScript(app); s != "" || err != nil {
		t.Fatalf("no type, no script: %q %v", s, err)
	}
}

// The migration of prov-app-configurator (CONFIGURATOR_TYPES.md section 6): the engine becomes the
// monitor mode that declares its type, the key is cleared, a mode already declaring it is kept.
func TestMigrateAppConfigurator(t *testing.T) {
	for _, c := range []struct{ engine, mode, want string }{
		{"postgres", "", AppMonitorModePostgres},
		{"postgres", AppMonitorModeRDBMS, AppMonitorModePostgres},
		{"mariadb", "", AppMonitorModeRDBMS},
		{"php", "port", "php"},
		{"php", "http", "php"},
		{"clickhouse", "port", "clickhouse"},
		{"valkey", "", "redis"},
		{"manticore", "manticore", "manticore"},
		{"nosuch", "http", "http"},
	} {
		cnf := &config.AppConfig{ProvAppConfigurator: c.engine, AppMonitorMode: c.mode}
		if msg := migrateAppConfigurator(cnf); msg == "" || cnf.ProvAppConfigurator != "" || cnf.AppMonitorMode != c.want {
			t.Fatalf("%s/%s: %q mode %q, want %q", c.engine, c.mode, msg, cnf.AppMonitorMode, c.want)
		}
	}
	if msg := migrateAppConfigurator(&config.AppConfig{AppMonitorMode: "php"}); msg != "" {
		t.Fatalf("nothing to migrate: %q", msg)
	}
}

// ClickHouse from its app plan (the clickhouse moduleset, a collector export): an 8 GB, 4 cores app
// stops at 85% of its memory, a query at 60% spilling past a quarter, over its 4 cores, in bytes.
func TestAppConfiguratorClickHouse(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.Name = "c1"
	ch := &config.AppConfig{AppHost: "ch1", AppPort: "8123", AppMonitorMode: "clickhouse", ProvAppMem: "8192", ProvAppCpuCores: "4"}
	v := cl.AppConfiguratorView(&App{Name: "ch1", Host: "ch1", Port: "8123", AppConfig: ch})
	if v.Error != "" || len(v.Files) != 2 {
		t.Fatalf("%+v", v)
	}
	all := v.Files[0].Path + v.Files[0].Content + v.Files[1].Path + v.Files[1].Content
	for _, want := range []string{"/etc/clickhouse-server/config.d/zz-cloud18-sizing.xml", "/etc/clickhouse-server/users.d/zz-cloud18-sizing.xml",
		"<max_server_memory_usage>7301234688</max_server_memory_usage>", "<max_memory_usage>5153751040</max_memory_usage>",
		"<max_threads>4</max_threads>", "<max_bytes_before_external_sort>2147483648</max_bytes_before_external_sort>", "<mark_cache_size>536870912</mark_cache_size>"} {
		if !strings.Contains(all, want) {
			t.Fatalf("%s missing in\n%s", want, all)
		}
	}
}

// The searchd sizing of a Manticore app from its plan: threads the cores, the secondary-index
// block cache 1 MB per 16 GB (per attribute and per disk chunk: its 8 MB default passed a 16 GB app),
// the docstore and query caches a 128th, one chunk merge at a time.
func TestManticoreConfiguratorSizing(t *testing.T) {
	s := manticoreConfiguratorSizing(16384, 16)
	for k, want := range map[string]string{
		"%%ENV:SVC_CONF_ENV_MANTICORE_THREADS%%":               "16",
		"%%ENV:SVC_CONF_ENV_MANTICORE_SI_BLOCK_CACHE_MB%%":     "1",
		"%%ENV:SVC_CONF_ENV_MANTICORE_DOCSTORE_CACHE_MB%%":     "128",
		"%%ENV:SVC_CONF_ENV_MANTICORE_QCACHE_BYTES%%":          "134217728",
		"%%ENV:SVC_CONF_ENV_MANTICORE_PARALLEL_CHUNK_MERGES%%": "1",
	} {
		if s[k] != want {
			t.Errorf("%s = %s, want %s", k, s[k], want)
		}
	}
	if s := manticoreConfiguratorSizing(262144, 128); s["%%ENV:SVC_CONF_ENV_MANTICORE_SI_BLOCK_CACHE_MB%%"] != "8" || s["%%ENV:SVC_CONF_ENV_MANTICORE_THREADS%%"] != "64" || s["%%ENV:SVC_CONF_ENV_MANTICORE_DOCSTORE_CACHE_MB%%"] != "256" {
		t.Fatalf("large plan: %v", s)
	}
	if s := manticoreConfiguratorSizing(0, 0); s["%%ENV:SVC_CONF_ENV_MANTICORE_THREADS%%"] != "1" || s["%%ENV:SVC_CONF_ENV_MANTICORE_DOCSTORE_CACHE_MB%%"] != "8" {
		t.Fatalf("no plan: %v", s)
	}
}

// A Manticore app renders its searchd configuration from the manticore moduleset (the collector's
// export), sized from its plan, at the path the image reads.
func TestAppConfiguratorManticoreModuleset(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.Name = "c1"
	mt := &config.AppConfig{AppHost: "manticore1", AppPort: "9306", AppMonitorMode: "manticore", ProvAppMem: "16384", ProvAppCpuCores: "16"}
	app := &App{Name: "manticore1", Host: "manticore1", Port: "9306", AppConfig: mt}
	script, err := cl.AppConfiguratorScript(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"cat > '/etc/manticoresearch/manticore.conf'",
		"threads = 16",
		"secondary_index_block_cache = 1M",
		"docstore_cache_size = 128M",
		"qcache_max_bytes = 134217728",
		"parallel_chunk_merges = 1",
		"listen = 9306:mysql",
		"data_dir = /var/lib/manticore",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("manticore render misses %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "%%ENV:") {
		t.Fatalf("a token left:\n%s", script)
	}
}

// The product engines from their app plan (collector exports): a 4 GB, 2 cores app gets its
// Elasticsearch heap at half, its Kafka heap at a third with the broker's threads, memcached 75%
// with 4 threads, Valkey maxmemory 70% with 2 I/O threads, RabbitMQ's memory alarm at 60%.
func TestAppConfiguratorProductEngines(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.Name = "c1"
	for mode, want := range map[string][]string{
		"elasticsearch": {"/usr/share/elasticsearch/config/jvm.options.d/cloud18-heap.options", "-Xms2048m\n-Xmx2048m"},
		"kafka":         {"/opt/kafka/config/cloud18-sizing.env", `KAFKA_HEAP_OPTS="-Xms1365m -Xmx1365m"`, "KAFKA_NUM_NETWORK_THREADS=3", "KAFKA_NUM_IO_THREADS=8"},
		"memcached":     {"/tmp/cloud18-sizing.env", "MEMCACHED_MEMORY=3072", "MEMCACHED_THREADS=4"},
		"redis":         {"/tmp/cloud18-valkey.conf", "maxmemory 2867mb", "io-threads 2"},
		"rabbitmq":      {"/etc/rabbitmq/conf.d/90-cloud18-sizing.conf", "vm_memory_high_watermark.absolute = 2457MB"},
	} {
		ac := &config.AppConfig{AppHost: "a1", AppPort: "1", AppMonitorMode: mode, ProvAppMem: "4096", ProvAppCpuCores: "2"}
		engine := appConfiguratorTypeOf(ac)
		v := cl.AppConfiguratorView(&App{Name: "a1", Host: "a1", Port: "1", AppConfig: ac})
		if v.Error != "" || len(v.Files) != 1 {
			t.Fatalf("%s: %+v", engine, v)
		}
		for _, w := range want {
			if !strings.Contains(v.Files[0].Path+"\n"+v.Files[0].Content, w) {
				t.Errorf("%s: %q missing in %s\n%s", engine, w, v.Files[0].Path, v.Files[0].Content)
			}
		}
	}
}
