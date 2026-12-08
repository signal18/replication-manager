package cluster

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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

// The embedded PostgreSQL moduleset renders for an app: every token it uses is provided,
// the files land on absolute paths, and the script writes them byte for byte.
func TestAppConfiguratorPostgresModuleset(t *testing.T) {
	module, err := loadAppConfiguratorModule("", "postgres")
	if err != nil {
		t.Fatal(err)
	}
	files, err := renderAppConfiguratorFiles(module, "postgres", appConfiguratorSizing(2048, 2, 1000))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Path != "/etc/postgresql/replication-manager.d/01_memory.conf" || files[1].Path != "/etc/postgresql/replication-manager.d/02_vacuum.conf" {
		t.Fatalf("files: %+v", files)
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
	if _, err := loadAppConfiguratorModule("", "../etc"); err == nil {
		t.Fatal("an engine name is a plain word")
	}
	if _, err := loadAppConfiguratorModule("", "nosuchengine"); err == nil {
		t.Fatal("an engine without a moduleset is refused")
	}
	module, _ := loadAppConfiguratorModule("", "postgres")
	if _, err := renderAppConfiguratorFiles(module, "postgres", map[string]string{}); err == nil || !strings.Contains(err.Error(), "SVC_CONF_ENV_MAX_CONNECTIONS") {
		t.Fatalf("a token the app does not provide refuses the render, naming it: %v", err)
	}
}

// The copy the back office pushes into ShareDir/plugins/data wins over the embedded
// export when it parses and has rulesets, like the database configurator; a broken or
// empty copy falls back to the embedded one.
func TestAppConfiguratorPrefersPluginDataCopy(t *testing.T) {
	dir := t.TempDir()
	embedded, err := loadAppConfiguratorModule(dir, "php")
	if err != nil {
		t.Fatal(err)
	}
	if len(embedded.Rulesets) == 0 {
		t.Fatal("embedded php moduleset has no ruleset")
	}
	b, _ := json.Marshal(embedded)
	refreshed := strings.Replace(string(b), "pm.max_requests = 500", "pm.max_requests = 777", 1)
	if refreshed == string(b) {
		t.Fatal("embedded php moduleset no longer carries pm.max_requests = 500")
	}
	file := filepath.Join(dir, "moduleset_php.svc.mrm.db.json")
	if err := os.WriteFile(file, []byte(refreshed), 0644); err != nil {
		t.Fatal(err)
	}
	module, err := loadAppConfiguratorModule(dir, "php")
	if err != nil {
		t.Fatal(err)
	}
	files, err := renderAppConfiguratorFiles(module, "php", appConfiguratorSizing(1024, 1, 0))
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
		module, err := loadAppConfiguratorModule(dir, "php")
		if err != nil || len(module.Rulesets) != len(embedded.Rulesets) {
			t.Fatalf("%q: no fallback to the embedded export: %v", broken, err)
		}
	}
	cluster := &Cluster{Conf: &config.Config{ShareDir: "/share"}}
	if got := cluster.appConfiguratorPluginDataDir(); got != "/share/plugins/data" {
		t.Fatalf("plugin data dir %q", got)
	}
}

// A php configurator configures an application runtime: the app is never a database engine
// server, so it renders from its own APU plan (the php tokens), even next to a monitored
// server on its host and port, takes no database placement and no database priority.
// postgres stays an engine server.
func TestAppConfiguratorPhpIsNotAnEngineServer(t *testing.T) {
	for engine, want := range map[string]bool{"postgres": true, "mariadb": true, "mysql": true, "php": false, "": false} {
		if got := isDatabaseEngineApp(&config.AppConfig{ProvAppConfigurator: engine}); got != want {
			t.Fatalf("isDatabaseEngineApp(%q) = %v", engine, got)
		}
	}
	cl := &Cluster{Conf: &config.Config{MasterSlavePgStream: true, ProvAgents: "n1,n2,n3"}}
	cl.Name = "c1"
	php := &config.AppConfig{AppHost: "php1", AppPort: "80", ProvAppConfigurator: "php", ProvAppMem: "2048", ProvAppCpuCores: "2", ProvAppAgents: "n1,n2,n3"}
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

// The configurator view of an app: its engine, the moduleset's copy, the plan it was sized from
// and its values, the tokens and the rendered files (the script is made from the same render); an
// app without an engine has none, an unknown engine says why.
func TestAppConfiguratorView(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.Name = "c1"
	php := &config.AppConfig{AppHost: "php1", AppPort: "80", ProvAppConfigurator: "php", ProvAppMem: "2048", ProvAppCpuCores: "2"}
	app := &App{Name: "php1", Host: "php1", Port: "80", AppConfig: php}
	v := cl.AppConfiguratorView(app)
	if v.Error != "" || v.Engine != "php" || v.Source != appConfiguratorSourceEmbedded || v.Plan != "app" || v.MemoryMB != 2048 || v.Cores != 2 || len(v.Files) == 0 {
		t.Fatalf("%+v", v)
	}
	// the tokens the moduleset uses, never the path tokens
	if v.Tokens["SVC_CONF_ENV_PHP_FPM_MAX_CHILDREN"] == "" || v.Tokens["POD"] != "" || v.Tokens["SVC_CONF_ENV_BASE_DIR"] != "" || len(v.Files) != 2 || !strings.HasSuffix(v.Files[1].Path, ".conf") {
		t.Fatalf("tokens %v files %v", v.Tokens, v.Files)
	}
	script, err := cl.AppConfiguratorScript(app)
	if err != nil || !strings.Contains(script, v.Files[0].Content) {
		t.Fatalf("the script is the view's render: %v", err)
	}
	php.ProvAppConfigurator = ""
	if v := cl.AppConfiguratorView(app); v.Engine != "" || v.Error != "" || len(v.Files) != 0 {
		t.Fatalf("no engine: %+v", v)
	}
	php.ProvAppConfigurator = "nosuch"
	if v := cl.AppConfiguratorView(app); !strings.Contains(v.Error, "no moduleset") {
		t.Fatalf("unknown engine: %+v", v)
	}
}

// ClickHouse from its app plan (the clickhouse moduleset, a collector export): an 8 GB, 4 cores app
// stops at 85% of its memory, a query at 60% spilling past a quarter, over its 4 cores, in bytes.
func TestAppConfiguratorClickHouse(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.Name = "c1"
	ch := &config.AppConfig{AppHost: "ch1", AppPort: "8123", ProvAppConfigurator: "clickhouse", ProvAppMem: "8192", ProvAppCpuCores: "4"}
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
	mt := &config.AppConfig{AppHost: "manticore1", AppPort: "9306", ProvAppConfigurator: "manticore", ProvAppMem: "16384", ProvAppCpuCores: "16"}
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
		"listen = 127.0.0.1:9306:mysql",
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
	for engine, want := range map[string][]string{
		"elasticsearch": {"/usr/share/elasticsearch/config/jvm.options.d/cloud18-heap.options", "-Xms2048m\n-Xmx2048m"},
		"kafka":         {"/opt/kafka/config/cloud18-sizing.env", `KAFKA_HEAP_OPTS="-Xms1365m -Xmx1365m"`, "KAFKA_NUM_NETWORK_THREADS=3", "KAFKA_NUM_IO_THREADS=8"},
		"memcached":     {"/tmp/cloud18-sizing.env", "MEMCACHED_MEMORY=3072", "MEMCACHED_THREADS=4"},
		"valkey":        {"/tmp/cloud18-valkey.conf", "maxmemory 2867mb", "io-threads 2"},
		"rabbitmq":      {"/etc/rabbitmq/conf.d/90-cloud18-sizing.conf", "vm_memory_high_watermark.absolute = 2457MB"},
	} {
		ac := &config.AppConfig{AppHost: "a1", AppPort: "1", ProvAppConfigurator: engine, ProvAppMem: "4096", ProvAppCpuCores: "2"}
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
