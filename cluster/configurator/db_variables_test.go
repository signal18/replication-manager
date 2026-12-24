// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbvariables"
	"github.com/signal18/replication-manager/utils/version"
	"github.com/sirupsen/logrus"
)

func strp(s string) *string { return &s }

// The precedence of one option (the maintainer's rule, #2696): unknown to the series → never
// written, even preserved (said); preserved → wins over imposed; imposed → over the template.
func TestResolveConfigValue(t *testing.T) {
	server := &PreservedValue{Value: "8G", Source: "server-specific", Priority: 1}
	cluster := &PreservedValue{Value: "4G", Source: "cluster-level", Priority: 2}
	notPreserved := &PreservedValue{Value: "2G", Source: "", Priority: 3}
	cases := []struct {
		name string
		in   ConfigValueInput
		want ConfigValueDecision
	}{
		{"template", ConfigValueInput{Listed: true, InTemplate: true, Template: "1G"}, ConfigValueDecision{Write: true, Value: "1G", From: ValueFromTemplate}},
		{"imposed over template", ConfigValueInput{Listed: true, InTemplate: true, Template: "1G", Imposed: strp("2G")}, ConfigValueDecision{Write: true, Value: "2G", From: ValueFromImposed}},
		{"imposed, not in template", ConfigValueInput{Listed: true, Imposed: strp("2G")}, ConfigValueDecision{Write: true, Value: "2G", From: ValueFromImposed}},
		{"server preserved over imposed", ConfigValueInput{Listed: true, InTemplate: true, Template: "1G", Imposed: strp("2G"), Preserved: server}, ConfigValueDecision{Write: true, Value: "8G", From: ValueFromPreserved}},
		{"cluster preserved over imposed", ConfigValueInput{Listed: true, Imposed: strp("2G"), Preserved: cluster}, ConfigValueDecision{Write: true, Value: "4G", From: ValueFromPreserved}},
		{"priority 3 is no preserve", ConfigValueInput{Listed: true, Imposed: strp("2G"), Preserved: notPreserved}, ConfigValueDecision{Write: true, Value: "2G", From: ValueFromImposed}},
		{"unknown to the series", ConfigValueInput{Listed: false, InTemplate: true, Template: "1G", Imposed: strp("2G")}, ConfigValueDecision{}},
		{"unknown to the series, preserved: dropped and said", ConfigValueInput{Listed: false, InTemplate: true, Preserved: server}, ConfigValueDecision{PreservedDropped: true}},
		{"nothing sets it", ConfigValueInput{Listed: true}, ConfigValueDecision{}},
	}
	for _, c := range cases {
		if got := ResolveConfigValue(c.in); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

func testFilter(t *testing.T, ver string, names string, facts *DBConfigFacts) *dbOptionFilter {
	t.Helper()
	return &dbOptionFilter{version: mariadb(t, ver), list: dbvariables.Parse("mariadb", "11.4", []byte(names)), facts: facts}
}

func TestFilterCnfBySeries(t *testing.T) {
	f := testFilter(t, "11.4.5", "innodb_buffer_pool_size\nname_resolve\nencrypt\nown_series\nplugin_load_add\nreported_x\n", &DBConfigFacts{Runtime: map[string]bool{"reported_by_server": true}})
	in := `# a comment
[mysqld]
innodb_buffer_pool_size = 1G
loose_innodb_log_files_in_group = 2
skip-name-resolve
reported-by-server = 1
!includedir /etc/mysql/custom.d
[client]
not_a_server_option = 1
[mysqld-8.0]
another_series_option = 1
[mariadb-11.4]
own_series_option = 1
`
	got, left := f.filterCnfBySeries(in)
	if !reflect.DeepEqual(left, []string{"innodb_log_files_in_group", "own_series_option"}) {
		t.Fatalf("left out %v", left)
	}
	for _, want := range []string{"innodb_buffer_pool_size = 1G", "\nskip-name-resolve\n", "reported-by-server = 1", "not_a_server_option = 1", "another_series_option = 1", "!includedir",
		"# loose_innodb_log_files_in_group = 2 # not an option of MariaDB 11.4, left out by replication-manager"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	// an option of a family the list does not know (a plugin the capture did not load) is kept
	plugin := "[mariadb]\nplugin-load-add=ha_tidesdb.so\nloose_tidesdb_cache_size=1G\nspider_bka_mode = 0\n"
	if got, left := f.filterCnfBySeries(plugin); got != plugin || left != nil {
		t.Fatalf("plugin file changed: %v\n%s", left, got)
	}
	// no list: nothing filtered
	none := &dbOptionFilter{version: mariadb(t, "11.4.5")}
	if got, left := none.filterCnfBySeries(in); got != in || left != nil {
		t.Fatal("no list must filter nothing")
	}
	var nilFilter *dbOptionFilter
	if got, _ := nilFilter.filterCnfBySeries(in); got != in {
		t.Fatal("a nil filter must filter nothing")
	}
}

func TestFilterPreservedBySeries(t *testing.T) {
	facts := &DBConfigFacts{Preserved: map[string]PreservedValue{
		"innodb_log_files_in_group": {Value: "2", Source: "cluster-level", Priority: 2},
		"innodb_buffer_pool_size":   {Value: "8G", Source: "server-specific", Priority: 1},
	}}
	f := testFilter(t, "11.4.5", "innodb_buffer_pool_size\nmax_connections\nold_x\n", facts)
	in := "[mysqld]\n# preserved:cluster-level\ninnodb_log_files_in_group = 2\ninnodb_buffer_pool_size = 8G\nmax_connections = 300\nold_delta_option = 1\n"
	got, dropped := f.filterPreservedBySeries(in)
	if want := "[mysqld]\n# preserved:cluster-level\ninnodb_buffer_pool_size = 8G\nmax_connections = 300\n"; got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
	if !reflect.DeepEqual(dropped, map[string]PreservedValue{"innodb_log_files_in_group": facts.Preserved["innodb_log_files_in_group"]}) {
		t.Fatalf("dropped %v", dropped)
	}
}

func TestImposeValues(t *testing.T) {
	content := "[mysqld]\nloose-innodb-log-file-size = 256M\nmax_connections = 100\n[client]\nport = 3306\n"
	imposed := []ImposedValue{
		{Flavor: "MariaDB", From: "11.4", Name: "innodb_log_file_size", Value: "1G"},
		{Flavor: "MariaDB", From: "10.6", To: "11.4", Name: "max_connections", Value: "500"},
		{Flavor: "MySQL", Name: "max_connections", Value: "700"},
		{Flavor: "MariaDB", From: "11.0", Name: "thread_cache_size", Value: "%%ENV:THREADS%%"},
		{Flavor: "MariaDB", Name: "innodb_log_files_in_group", Value: "2"},
	}
	names := "innodb_log_file_size\nmax_connections\nthread_cache_size\nport\n"
	env := map[string]string{"%%ENV:THREADS%%": "64"}

	got, set := testFilter(t, "11.4.5", names, &DBConfigFacts{}).imposeValues(content, imposed, env)
	want := "[mysqld]\nloose-innodb-log-file-size = 1G\nmax_connections = 100\nthread_cache_size = 64\n[client]\nport = 3306\n"
	if got != want {
		t.Fatalf("11.4:\n%q\nwant\n%q", got, want)
	}
	if !reflect.DeepEqual(set, []string{"innodb_log_file_size=1G", "thread_cache_size=64"}) {
		t.Fatalf("set %v", set)
	}
	// 10.11: the range [10.6, 11.4) applies, [11.4, ...) and [11.0, ...) do not
	got, _ = testFilter(t, "10.11.9", names, &DBConfigFacts{}).imposeValues(content, imposed, env)
	if !strings.Contains(got, "max_connections = 500") || strings.Contains(got, "= 1G") || strings.Contains(got, "thread_cache_size") {
		t.Fatalf("10.11:\n%s", got)
	}
	// a preserved value wins: nothing imposed on it
	facts := &DBConfigFacts{Preserved: map[string]PreservedValue{"innodb_log_file_size": {Value: "4G", Source: "server-specific", Priority: 1}}}
	got, set = testFilter(t, "11.4.5", names, facts).imposeValues(content, imposed[:1], env)
	if got != content || set != nil {
		t.Fatalf("preserved must win: %v\n%s", set, got)
	}
	// an unknown version gets nothing imposed
	if got, set := (&dbOptionFilter{}).imposeValues(content, imposed, env); got != content || set != nil {
		t.Fatal("unknown version: nothing imposed")
	}
}

// The file variable's value carries "imposed" beside path and fmt; a value without it reads as
// before.
func TestRuleFileImposedField(t *testing.T) {
	var f ruleFile
	if err := json.Unmarshal([]byte(`{"path":"/a.cnf","fmt":"[mysqld]\n","imposed":[{"flavor":"MariaDB","from":"11.4","name":"x","value":"1"}]}`), &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Imposed) != 1 || f.Imposed[0].Name != "x" || f.Imposed[0].From != "11.4" {
		t.Fatalf("imposed %+v", f.Imposed)
	}
	var g ruleFile
	json.Unmarshal([]byte(`{"path":"/a.cnf","fmt":"[mysqld]\n"}`), &g)
	if g.Imposed != nil {
		t.Fatal("no imposed field: nil")
	}
}

// The real moduleset: a version unknown, or a series without a list, renders exactly what the
// rendering of before gives (nil facts); the result says why.
func TestGenerateDatabaseConfigSeriesUnfiltered(t *testing.T) {
	tags := []string{"semisync", "row", "innodb", "noquerycache", "threadpool", "slow", "pfs", "docker", "linux", "readonly", "diskmonitor", "sqlerror", "compressbinlog"}
	gen := func(env map[string]string, facts *DBConfigFacts) string {
		return genDBConfigTree(t, tags, true, env, facts)
	}
	before := gen(map[string]string{}, nil)
	facts := &DBConfigFacts{}
	if got := gen(map[string]string{}, facts); got != before {
		t.Fatal("unknown version: the rendering must be the one of before")
	}
	if facts.Result.Series != "" || facts.Result.NoList {
		t.Fatalf("unknown version: result %+v", facts.Result)
	}
	facts = &DBConfigFacts{}
	if got := gen(map[string]string{DBVersionEnv: "Percona 8.0.36"}, facts); got != before {
		t.Fatal("no list: the rendering must be the one of before")
	}
	if !facts.Result.NoList || facts.Result.Series != "Percona 8.0" {
		t.Fatalf("no list: result %+v", facts.Result)
	}
}

// genDBConfigTree renders a database configuration with tags, the series filter on or off
// (prov-db-config-series-filter), and returns its init/etc/mysql tree.
func genDBConfigTree(t *testing.T, tags []string, seriesFilter bool, env map[string]string, facts *DBConfigFacts) string {
	t.Helper()
	var c Configurator
	c.SetLogger(logrus.New())
	c.SetConfig(config.Config{ProvOrchestrator: config.ConstOrchestratorOpenSVC, ProvDBConfig: true, ProvDBConfigSeriesFilter: seriesFilter})
	if err := c.loadModule(TypeDB); err != nil {
		t.Fatal(err)
	}
	c.SetTags(TypeDB, tags)
	datadir := t.TempDir()
	if err := c.GenerateDatabaseConfig(datadir, t.TempDir(), "/usr", env, "test", true, facts); err != nil {
		t.Fatal(err)
	}
	return readTree(t, filepath.Join(datadir, "init/etc/mysql"))
}

// prov-db-config-series-filter off: every series renders the configuration of before #2696 byte
// for byte (the one of an unknown version), and the result names no series, so no config state
// is raised; on, the same servers lose the options their series does not know.
func TestGenerateDatabaseConfigSeriesFilterOff(t *testing.T) {
	tags := []string{"semisync", "row", "innodb", "noquerycache", "threadpool", "slow", "pfs", "docker", "linux", "readonly", "diskmonitor", "sqlerror", "compressbinlog"}
	before := genDBConfigTree(t, tags, false, map[string]string{}, nil)
	for _, ver := range []string{"MariaDB 10.6.21", "MariaDB 11.4.5", "MariaDB 11.8.2", "MySQL 8.0.41", "MySQL 8.4.4"} {
		env := map[string]string{DBVersionEnv: ver}
		facts := &DBConfigFacts{}
		if got := genDBConfigTree(t, tags, false, env, facts); got != before {
			t.Errorf("%s, filter off: the rendering must be the one of before", ver)
		}
		if facts.Result.Series != "" || facts.Result.NoList || len(facts.Result.LeftOut) > 0 || len(facts.Result.PreservedLeftOut) > 0 {
			t.Errorf("%s, filter off: result %+v", ver, facts.Result)
		}
		on := &DBConfigFacts{}
		if got := genDBConfigTree(t, tags, true, env, on); got == before || len(on.Result.LeftOut) == 0 {
			t.Errorf("%s, filter on: options left out expected, got %v", ver, on.Result.LeftOut)
		}
	}
}

// A version guessed from an image tag without one (latest gives MariaDB 99.0): the series filter
// judges by no version (nothing left out, no CINF0045 asked for), the result asking to be
// rendered again; the same server once its version is known is filtered.
func TestGenerateDatabaseConfigVersionGuessed(t *testing.T) {
	tags := []string{"semisync", "row", "innodb", "noquerycache", "threadpool", "slow", "pfs", "docker", "linux", "readonly", "diskmonitor", "sqlerror", "compressbinlog"}
	// the guess still drives what is not the series filter (optimizer_switch, S3 lines): the
	// rendering is the one of the filter off for the same environment
	guessed := map[string]string{DBVersionEnv: "MariaDB 99.0.0"}
	before := genDBConfigTree(t, tags, false, guessed, nil)
	facts := &DBConfigFacts{VersionGuessed: true}
	if got := genDBConfigTree(t, tags, true, guessed, facts); got != before {
		t.Error("guessed version: the series filter must leave the rendering as it is")
	}
	if facts.Result.NoList || facts.Result.Series != "" || !facts.Result.VersionUnknown || len(facts.Result.LeftOut) > 0 {
		t.Errorf("guessed version: result %+v", facts.Result)
	}
	pg := &DBConfigFacts{}
	genDBConfigTree(t, tags, true, map[string]string{DBVersionEnv: "PostgreSQL 17.11"}, pg)
	if pg.Result.NoList || pg.Result.VersionUnknown || pg.Result.Series != "" {
		t.Errorf("PostgreSQL: not judged by a series, no state: result %+v", pg.Result)
	}
	known := &DBConfigFacts{}
	if genDBConfigTree(t, tags, true, map[string]string{DBVersionEnv: "MariaDB 11.8.2"}, known); len(known.Result.LeftOut) == 0 || known.Result.VersionUnknown {
		t.Errorf("known version: filtered render expected, result %+v", known.Result)
	}
}

// readTree: every regular file under dir, path and content, in name order.
func readTree(t *testing.T, dir string) string {
	t.Helper()
	var b bytes.Buffer
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		data, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		b.WriteString("== " + rel + "\n")
		b.Write(data)
		return nil
	})
	return b.String()
}

// The embedded lists: a captured series is found by its version (any patch), its options are
// those of the capture; a series never captured, Percona, an unknown version have none.
func TestEmbeddedSeriesLists(t *testing.T) {
	l, ok := SeriesVariables(mariadb(t, "11.4.99"))
	if !ok || l.Len() < 500 || !l.Knows("innodb_buffer_pool_size") || l.Knows("innodb_log_files_in_group") {
		t.Fatalf("MariaDB 11.4: %v %d", ok, l.Len())
	}
	if l, ok := SeriesVariables(mariadb(t, "10.5.1")); !ok || !l.Knows("innodb_log_files_in_group") {
		t.Fatal("MariaDB 10.5 knows innodb_log_files_in_group")
	}
	mysql, _ := version.NewVersionFromString("MySQL", "8.0.36")
	if l, ok := SeriesVariables(mysql); !ok || !l.Knows("gtid_mode") || l.Knows("gtid_domain_id") {
		t.Fatal("MySQL 8.0: gtid_mode, not gtid_domain_id")
	}
	percona, _ := version.NewVersionFromString("Percona", "8.0.36")
	for _, v := range []*version.Version{nil, percona, mariadb(t, "5.5.68")} {
		if _, ok := SeriesVariables(v); ok {
			t.Fatalf("%v: no list expected", v)
		}
	}
}
