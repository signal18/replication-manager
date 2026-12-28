// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/sirupsen/logrus"
)

// A tag's block merged into a Manticore file: its key replaces the base's (in place), a new key is
// added to the block, the base's own repeated key (listen) stays as it is, another block is added.
func TestMergeConfigTextBlocks(t *testing.T) {
	base := "# head\nsearchd {\n    listen = 9312\n    listen = 9306:mysql\n    threads = 4\n    max_open_files = max\n}\n"
	add := "searchd {\n    # slow queries\n    query_log_min_msec = 1000\n    threads = 8\n}\ncommon {\n    lemmatizer_base = /usr/share\n}\n"
	got := mergeConfigText(base, add, genericRules)
	want := "# head\nsearchd {\n    listen = 9312\n    listen = 9306:mysql\n    threads = 8\n    max_open_files = max\n    # slow queries\n    query_log_min_msec = 1000\n}\ncommon {\n    lemmatizer_base = /usr/share\n}\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// An option file: [mysqld] and [MYSQLD] are one section, loose_x replaces x, a plugin to load and
// a replication filter add up (an identical line once), a new section is appended; dropKeys leaves
// out the unknown options.
func TestMergeConfigTextCnf(t *testing.T) {
	base := "[mysqld]\ninnodb_buffer_pool_size = 1G\nplugin_load_add = ha_rocksdb\nreplicate_ignore_table = a.b\n"
	add := "[MYSQLD]\nloose_innodb_buffer_pool_size = 2G\nplugin-load-add = ha_spider\nplugin_load_add = ha_rocksdb\nreplicate_ignore_table = c.d\n[client]\nport = 3306\n"
	got := mergeConfigText(base, add, cnfRules)
	want := "[mysqld]\nloose_innodb_buffer_pool_size = 2G\nplugin_load_add = ha_rocksdb\nreplicate_ignore_table = a.b\nplugin-load-add = ha_spider\nreplicate_ignore_table = c.d\n[client]\nport = 3306\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	out, dropped := dropKeys(got, cnfRules, map[string]bool{"innodb_buffer_pool_size": true})
	if strings.Contains(out, "buffer_pool") || len(dropped) != 1 || dropped[0] != "loose_innodb_buffer_pool_size = 2G" {
		t.Fatalf("%q %v", out, dropped)
	}
}

// effectiveOptions reads option files in order as the server does, last value wins per section and
// option (the repeatable ones collected): what a configuration means, whatever its file layout.
func effectiveOptions(texts []string) map[string][]string {
	out := map[string][]string{}
	for _, text := range texts {
		sec := ""
		for _, l := range strings.Split(text, "\n") {
			tl := strings.TrimSpace(l)
			if strings.HasPrefix(tl, "[") && strings.HasSuffix(tl, "]") {
				sec = strings.ToLower(tl)
				continue
			}
			k := cnfRules.key(l)
			if k == "" {
				continue
			}
			v := ""
			if i := strings.IndexAny(tl, "="); i > 0 {
				v = strings.TrimSpace(tl[i+1:])
			}
			id := sec + " " + k
			if cnfRules.repeatable(k) {
				out[id] = append(out[id], v)
			} else {
				out[id] = []string{v}
			}
		}
	}
	for id, vs := range out {
		if cnfRules.repeatable(strings.Fields(id)[len(strings.Fields(id))-1]) {
			sort.Strings(vs)
			out[id] = vs
		}
	}
	return out
}

// The database's real moduleset, default tags: single-file mode leaves conf.d with one
// replication-manager.cnf, the fragments kept in replication-manager.d, and the options it gives
// the server are exactly those of the fragment mode; an unknown option is left out and said.
func TestGeneratedDBConfigSingleFile(t *testing.T) {
	tags := []string{"semisync", "row", "innodb", "noquerycache", "threadpool", "slow", "pfs", "docker", "linux", "readonly", "diskmonitor", "sqlerror", "compressbinlog"}
	gen := func(single bool, unknown map[string]bool) string {
		var c Configurator
		c.SetLogger(logrus.New())
		c.SetConfig(config.Config{ProvOrchestrator: config.ConstOrchestratorOpenSVC, ProvDBConfig: true, ProvDBConfigSingleFile: single})
		if err := c.loadModule(TypeDB); err != nil {
			t.Fatal(err)
		}
		c.SetTags(TypeDB, tags)
		datadir := t.TempDir()
		if err := c.GenerateDatabaseConfig(datadir, t.TempDir(), "/usr", map[string]string{}, "test", true, &DBConfigFacts{Unknown: unknown}); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(datadir, "init/etc/mysql/conf.d")
	}
	read := func(confd string) []string {
		entries, err := os.ReadDir(confd)
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, e := range entries {
			b, err := os.ReadFile(filepath.Join(confd, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			texts = append(texts, string(b))
		}
		return texts
	}
	fragments := read(gen(false, nil))
	if len(fragments) < 10 {
		t.Fatalf("fragment mode: %d conf.d entries", len(fragments))
	}
	confd := gen(true, nil)
	entries, _ := os.ReadDir(confd)
	if len(entries) != 1 || entries[0].Name() != SingleFileConfName || entries[0].Type()&os.ModeSymlink != 0 {
		t.Fatalf("single-file conf.d: %v", entries)
	}
	if rm, err := os.ReadDir(filepath.Join(confd, "../replication-manager.d")); err != nil || len(rm) < 10 {
		t.Fatalf("fragments kept in replication-manager.d: %d %v", len(rm), err)
	}
	single := read(confd)
	a, b := effectiveOptions(fragments), effectiveOptions(single)
	if len(a) == 0 {
		t.Fatal("no option read")
	}
	for id, v := range a {
		if strings.Join(b[id], ",") != strings.Join(v, ",") {
			t.Errorf("%s: fragments %v, single file %v", id, v, b[id])
		}
	}
	for id := range b {
		if _, ok := a[id]; !ok {
			t.Errorf("%s only in the single file", id)
		}
	}
	// an option the server's check found unknown is left out, and said in the file
	var some string
	for id := range a {
		if f := strings.Fields(id); len(f) == 2 && f[0] == "[mysqld]" && !cnfRules.repeatable(f[1]) {
			some = f[1]
			break
		}
	}
	dropped := gen(true, map[string]bool{some: true})
	text := read(dropped)[0]
	if _, ok := effectiveOptions([]string{text})["[mysqld] "+some]; ok || !strings.Contains(text, "# left out, unknown to this server") {
		t.Fatalf("%s kept:\n%s", some, text)
	}
	// the config check reads check.d: the unfiltered merge, the same whatever the check found
	// before (a check reading the filtered file lost its own marks: the file flipped at every
	// repman restart), and it gives the options of the fragments
	checkOf := func(confd string) string {
		b, err := os.ReadFile(filepath.Join(confd, "..", CheckDirName, SingleFileConfName))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	withMarks, without := checkOf(dropped), checkOf(confd)
	if withMarks != without {
		t.Fatal("the check file depends on the unknown options found before")
	}
	c := effectiveOptions([]string{without})
	if len(c) != len(a) || strings.Join(c["[mysqld] "+some], ",") != strings.Join(a["[mysqld] "+some], ",") {
		t.Fatalf("check file: %d options, fragments %d; %s %v", len(c), len(a), some, c["[mysqld] "+some])
	}
	if _, err := os.Stat(filepath.Join(gen(false, nil), "..", CheckDirName)); !os.IsNotExist(err) {
		t.Fatalf("fragment mode has a check.d: %v", err)
	}
}

// An app of a type without includes: a tag's ruleset writing the base file's path is merged into it
// (before, the configurator script wrote the base file, then the tag's over it): the collector's
// slowlog tag adds its keys to the searchd block, another tag's key replaces the base's in place.
func TestRenderAppFilesMergesSamePath(t *testing.T) {
	var c Configurator
	embedded, err := c.EnsureModule(TypeManticore)
	if err != nil {
		t.Fatal(err)
	}
	comp := embedded.Compliance
	conf := AppPathPrefix + "/etc/manticoresearch/manticore.conf"
	v, _ := json.Marshal(map[string]string{"path": conf, "fmt": "searchd {\n    max_open_files = 4096\n}\n"})
	comp.Rulesets = append(comp.Rulesets, config.ComplianceRuleset{Name: ModulesetOf(TypeManticore) + ".cnf.testfiles", Filter: "manticore.test.testfiles",
		Variables: []config.ComplianceVariable{{Name: "manticore_testfiles", Class: "file", Value: string(v)}}})
	b, _ := json.Marshal(comp)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "moduleset_"+ModulesetOf(TypeManticore)+".json"), b, 0644); err != nil {
		t.Fatal(err)
	}
	pulled := Configurator{PluginDataDir: dir}
	if _, err := pulled.EnsureModule(TypeManticore); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, tok := range []string{"POD", "SVC_CONF_ENV_BASE_DIR", "SVC_CONF_ENV_MANTICORE_THREADS", "SVC_CONF_ENV_MANTICORE_SI_BLOCK_CACHE_MB", "SVC_CONF_ENV_MANTICORE_DOCSTORE_CACHE_MB", "SVC_CONF_ENV_MANTICORE_QCACHE_BYTES", "SVC_CONF_ENV_MANTICORE_PARALLEL_CHUNK_MERGES"} {
		env["%%ENV:"+tok+"%%"] = "1"
	}
	files, tags, err := pulled.RenderAppFiles(TypeManticore, env)
	if err != nil || len(files) != 1 || len(tags) != 0 || strings.Contains(files[0].Content, "query_log") {
		t.Fatalf("without the tag: %v %v %+v", err, tags, files)
	}
	pulled.SetTags(TypeManticore, []string{"slowlog", "testfiles"})
	files, tags, err = pulled.RenderAppFiles(TypeManticore, env)
	if err != nil || len(files) != 1 || len(tags) != 2 {
		t.Fatalf("%v %v %+v", err, tags, files)
	}
	got := files[0].Content
	block := got[strings.Index(got, "searchd {"):]
	if !strings.Contains(block, "    max_open_files = 4096\n") || strings.Contains(got, "max_open_files = max") ||
		!strings.Contains(block, "    query_log_min_msec = 1000\n") || !strings.HasSuffix(block, "}\n") ||
		strings.Count(got, "listen = ") != 3 || strings.Count(got, "searchd {") != 1 {
		t.Fatalf("merged file:\n%s", got)
	}
	if !pulled.SingleFile(TypeManticore) || pulled.SingleFile(TypeClickHouse) || pulled.SingleFile(TypeDB) {
		t.Fatal("single-file modes")
	}
	pulled.SetConfig(config.Config{ProvDBConfigSingleFile: true})
	if !pulled.SingleFile(TypeDB) {
		t.Fatal("db single-file by choice")
	}
}

// An environment file: "export X=..." lines are keyed on X, so a tag's export replaces the base's
// and leaves the others (the Kafka start command sources it).
func TestMergeConfigTextEnvExport(t *testing.T) {
	base := "# sized\nexport KAFKA_HEAP_OPTS=\"-Xms1g\"\nexport KAFKA_NUM_IO_THREADS=8\n"
	add := "# tag retentionshort\nexport KAFKA_LOG_RETENTION_HOURS=24\nexport KAFKA_NUM_IO_THREADS=4\n"
	got := mergeConfigText(base, add, genericRules)
	want := "# sized\nexport KAFKA_HEAP_OPTS=\"-Xms1g\"\nexport KAFKA_NUM_IO_THREADS=4\n# tag retentionshort\nexport KAFKA_LOG_RETENTION_HOURS=24\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	// a Valkey file: "save" lines of a tag replace the base's, other keys kept
	v := mergeConfigText("maxmemory 100mb\nsave 3600 1\nsave 300 100\nappendonly yes\n", "appendonly no\nsave \"\"\n", genericRules)
	if v != "maxmemory 100mb\nsave \"\"\nappendonly no\n" {
		t.Fatalf("valkey merge:\n%s", v)
	}
	if g := ExclusiveGroup(TypeValkey, "cache"); len(g) != 2 || ExclusiveGroup(TypeKafka, "retentionlong") == nil {
		t.Fatal("exclusive groups of valkey and kafka")
	}
}

// What a tag of an app type writes, for Configs > Apps: the files of the rulesets it selects under their
// path; nothing for a DDL tag (Manticore columnar: the CDC destination's tables only).
func TestTypeTagContent(t *testing.T) {
	var c Configurator
	if _, err := c.EnsureModule(TypeValkey); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnsureModule(TypeManticore); err != nil {
		t.Fatal(err)
	}
	got := c.TypeTagContent(TypeValkey, "cache")
	if !strings.HasPrefix(got, "# /tmp/cloud18-valkey.conf\n") || !strings.Contains(got, "appendonly no") {
		t.Fatalf("valkey cache:\n%s", got)
	}
	if c.TypeTagContent(TypeManticore, "columnar") != "" || c.TypeTagContent(TypeValkey, "nosuchtag") != "" {
		t.Fatal("a DDL tag or an unknown tag writes no file")
	}
}
