package cluster

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// sshEnvPushedDistribution is the distribution a back office pushes in the golden cases "pushed":
// a mirror of its own, the apt family without a key, so that the empty values are covered.
const sshEnvPushedDistribution = `{"os_families":[{"filter":"rpm","repo_type":"yum","repo_base_url":"https://mirror.example/yum","repo_key_url":"https://mirror.example/key.asc"},{"filter":"","repo_type":"apt","repo_base_url":"https://mirror.example/repo","repo_key_url":""}],"deploy_methods":[{"filter":"docker","type":"docker"},{"filter":"package","type":"tarball"},{"filter":"","type":"repository"}]}`

// GetSshEnv exports, byte for byte, what it exported before the catalogue held the distributions
// (#2684): testdata/ssh_env_distribution.golden was recorded by the former code (distribution.go,
// the embedded db_distributions.json) for every tag combination, orchestrator and docker image,
// with the embedded data and with a pushed db_distributions.json. The same environment must come
// from each source of the catalogue: the embedded repos.json, a pushed db_distributions.json, a
// pushed repos.json with the block, a pushed repos.json without it next to db_distributions.json.
func TestGetSshEnvDistributionUnchanged(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "ssh_env_distribution.golden"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	legacy := `{"version":"1",` + sshEnvPushedDistribution[1:]
	withBlock := `{"repos":[{"name":"mariadb","image":"mariadb","distribution":` + sshEnvPushedDistribution + `,"tags":{"results":[{"name":"11.8.6"}]}}]}`
	noBlock := `{"repos":[{"name":"mariadb","image":"mariadb","tags":{"results":[{"name":"11.8.6"}]}}]}`
	sources := map[string][]map[string]string{
		"embedded": {{}},
		"pushed": {
			{"db_distributions.json": legacy},
			{"repos.json": withBlock},
			{"repos.json": withBlock, "db_distributions.json": `{"os_families":[],"deploy_methods":[]}`},
			{"repos.json": noBlock, "db_distributions.json": legacy},
		},
	}
	cases := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		col := strings.Split(line, "\t")
		if len(col) != 5 {
			t.Fatalf("golden line: %q", line)
		}
		want, err := strconv.Unquote(col[4])
		if err != nil {
			t.Fatal(err)
		}
		for i, files := range sources[col[0]] {
			dir := t.TempDir()
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cl := newTestCluster("c1")
			cl.Conf.ProvOrchestrator = col[1]
			cl.Conf.ProvTags = col[2]
			cl.Conf.ProvDbImg = col[3]
			cl.Configurator.SetConfig(*cl.Conf)
			cl.Configurator.PluginDataDir = dir
			cl.Configurator.ReloadDBDistribution()
			s := &ServerMonitor{Host: "db1", Port: "3306", ClusterGroup: cl}
			if got := s.GetSshEnv(); got != want {
				t.Fatalf("%s source %d, %s, tags %q, image %q:\n got %q\nwant %q", col[0], i, col[1], col[2], col[3], got, want)
			}
			cases++
		}
	}
	if cases != 36+36*4 {
		t.Fatalf("%d cases checked, the golden file has lost lines", cases)
	}
}
