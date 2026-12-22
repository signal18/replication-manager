package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/signal18/replication-manager/share"
)

// formerDBDistributions is share/plugins/data/db_distributions.json as it was embedded before the
// catalogue held the distributions (#2684), and as the back office still pushes it.
const formerDBDistributions = `{
  "version": "1",
  "generated_at": "2026-05-19T00:00:00Z",
  "os_families": [
    {
      "filter": "rpm",
      "repo_type": "yum",
      "repo_base_url": "https://mirror.mariadb.org/yum",
      "repo_key_url": "https://mariadb.org/mariadb_release_signing_key.asc",
      "os_versions": ["8", "9"],
      "url_pattern": "{repo_base_url}/{major_minor}/rhel/{os_version}/x86_64"
    },
    {
      "filter": "",
      "repo_type": "apt",
      "repo_base_url": "https://mirror.mariadb.org/repo",
      "repo_key_url": "https://mariadb.org/mariadb_release_signing_key.pgp",
      "codenames": ["bookworm", "trixie", "jammy", "noble"],
      "url_pattern": "{repo_base_url}/{major_minor}/{os_id}"
    }
  ],
  "deploy_methods": [
    {
      "filter": "docker",
      "type": "docker",
      "image": "mariadb"
    },
    {
      "filter": "package",
      "type": "tarball",
      "tarball_base_url": "https://downloads.mariadb.org/interstitial"
    },
    {
      "filter": "",
      "type": "repository",
      "comment": "uses os_family repo to install via apt-get or yum/dnf"
    }
  ]
}`

func mustDistribution(t *testing.T, s string) *Distribution {
	t.Helper()
	var d Distribution
	if err := json.Unmarshal([]byte(s), &d); err != nil {
		t.Fatal(err)
	}
	return &d
}

// The MariaDB block of the embedded catalogue is the former embedded file, field for field.
func TestEmbeddedCatalogueCarriesTheFormerDistribution(t *testing.T) {
	got, source, _, err := LoadDistribution("", "mariadb")
	if err != nil || source != "embedded" {
		t.Fatal(source, err)
	}
	if want := mustDistribution(t, formerDBDistributions); !reflect.DeepEqual(got, want) {
		t.Fatalf("embedded MariaDB distribution differs from the former file:\n got %+v\nwant %+v", got, want)
	}
	if _, _, _, err := LoadDistribution("", "mysql"); !errors.Is(err, ErrNoDistribution) {
		t.Fatal("no other product has a distribution yet")
	}
}

// The sources in order: the pushed repos.json block, the pushed db_distributions.json, the
// embedded catalogue; an unreadable source is passed over.
func TestLoadDistributionSources(t *testing.T) {
	embedded := mustDistribution(t, formerDBDistributions)
	legacy := `{"version":"1","os_families":[{"filter":"","repo_type":"apt","repo_base_url":"https://legacy.example/repo"}],"deploy_methods":[{"filter":"","type":"repository"}]}`
	catalogue := `{"repos":[{"name":"mysql","image":"mysql","tags":{"results":[]}},{"name":"mariadb","image":"mariadb","distribution":{"os_families":[{"filter":"","repo_type":"apt","repo_base_url":"https://catalogue.example/repo"}],"deploy_methods":[{"filter":"","type":"repository"}]},"tags":{"results":[{"name":"11.8"}]}}]}`
	noBlock := `{"repos":[{"name":"mariadb","image":"mariadb","tags":{"results":[{"name":"11.8"}]}}]}`

	for _, c := range []struct {
		name, repos, legacy, wantURL, wantSource string
		wantSkipped                              int
	}{
		{"nothing pushed", "", "", embedded.OsFamilies[1].RepoBaseURL, "embedded", 0},
		{"legacy file only", "", legacy, "https://legacy.example/repo", "db_distributions.json", 0},
		{"catalogue without block + legacy", noBlock, legacy, "https://legacy.example/repo", "db_distributions.json", 0},
		{"catalogue without block", noBlock, "", embedded.OsFamilies[1].RepoBaseURL, "embedded", 0},
		{"catalogue block wins over legacy", catalogue, legacy, "https://catalogue.example/repo", "repos.json", 0},
		{"broken catalogue + legacy", "{", legacy, "https://legacy.example/repo", "db_distributions.json", 1},
		{"broken legacy", "", "{", embedded.OsFamilies[1].RepoBaseURL, "embedded", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.repos != "" {
				os.WriteFile(filepath.Join(dir, "repos.json"), []byte(c.repos), 0o644)
			}
			if c.legacy != "" {
				os.WriteFile(filepath.Join(dir, legacyDistributionFile), []byte(c.legacy), 0o644)
			}
			d, source, skipped, err := LoadDistribution(dir, "mariadb")
			if err != nil || source != c.wantSource || len(skipped) != c.wantSkipped {
				t.Fatalf("source %s, skipped %v, err %v", source, skipped, err)
			}
			if got := d.GetOsFamily(func(string) bool { return false }).RepoBaseURL; got != c.wantURL {
				t.Fatalf("got %s, want %s", got, c.wantURL)
			}
		})
	}
}

// formerDockerRepo is the catalogue entry as the binaries before #2684 decode it: the
// distribution block is unknown to them and must change nothing of what they read.
type formerDockerRepo struct {
	Name  string    `json:"name"`
	Image string    `json:"image"`
	Tags  DockerTag `json:"tags"`
}

func TestCatalogueStillReadsAsTheFormerShape(t *testing.T) {
	data, err := share.EmbededDbModuleFS.ReadFile("repo/repos.json")
	if err != nil {
		t.Fatal(err)
	}
	var former struct {
		Repos []formerDockerRepo `json:"repos"`
	}
	var now DockerRepos
	if err := json.Unmarshal(data, &former); err != nil {
		t.Fatalf("the former shape no longer decodes the catalogue: %v", err)
	}
	if err := json.Unmarshal(data, &now); err != nil {
		t.Fatal(err)
	}
	if len(former.Repos) != len(now.Repos) {
		t.Fatalf("%d entries for the former shape, %d now", len(former.Repos), len(now.Repos))
	}
	for i := range now.Repos {
		f, n := former.Repos[i], now.Repos[i]
		if f.Name != n.Name || f.Image != n.Image || !reflect.DeepEqual(f.Tags, n.Tags) {
			t.Fatalf("entry %s reads differently in the former shape", n.Name)
		}
	}
}
