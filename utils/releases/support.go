// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package releases

import (
	"strconv"
	"strings"
)

// ProductRepos: the image list repository (share/repo/repos.json, the back office's Docker Hub
// harvest) of each product an app monitor reads, by the flavor its monitor reports. The databases
// keep their own (mariadb, mysql, percona, postgres: the flavor is the repository).
var ProductRepos = map[string]string{
	"clickhouse":    "clickhouse/clickhouse-server",
	"elasticsearch": "elasticsearch",
	"valkey":        "valkey/valkey",
	"memcached":     "memcached",
	"manticore":     "manticoresearch/manticore",
	"rustfs":        "rustfs/rustfs",
}

// RepoOfFlavor: the image list repository of a flavor (a product's, else the flavor itself).
func RepoOfFlavor(flavor string) string {
	f := strings.ToLower(strings.TrimSpace(flavor))
	if r, ok := ProductRepos[f]; ok {
		return r
	}
	if f == "postgresql" {
		return "postgres"
	}
	return f
}

// Support is what the release table and the image list say of a running version: its line,
// whether the line is long-term support, the vendor's end of support, the newest release of its
// line and of the next LTS line in the image list. Known is false when the table has nothing for
// the flavor (no claim is made then).
type Support struct {
	Flavor       string `json:"flavor"`
	Line         string `json:"line"`
	Known        bool   `json:"known"`
	HasLTS       bool   `json:"hasLts"` // the vendor publishes long-term lines for the flavor
	LTS          bool   `json:"lts"`
	EndOfSupport string `json:"endOfSupport,omitempty"`
	LatestOfLine string `json:"latestOfLine,omitempty"`
	NextLTS      string `json:"nextLts,omitempty"`
	Source       string `json:"source,omitempty"`
}

// SupportOf reads the support of version (as the product writes it: 26.8.57.3, 8.17.4) of flavor.
func (c *Catalog) SupportOf(flavor, version string) Support {
	f := strings.ToLower(strings.TrimSpace(flavor))
	if f == "postgresql" {
		f = "postgres"
	}
	s := Support{Flavor: f}
	words := strings.Fields(version)
	if len(words) == 0 {
		return s
	}
	line, err := ParseLine(words[0])
	if err != nil {
		return s
	}
	s.Line = line.String()
	majorLine := f == "postgres" // PostgreSQL: a major is the line (17.12 is the 12th release of 17)
	if majorLine {
		s.Line = strconv.Itoa(line.Major)
	}
	t := c.Table
	s.HasLTS = len(t.LTS[f]) > 0
	s.Known = s.HasLTS || len(t.Lines[f]) > 0 || len(t.EndOfSupport[f]) > 0 || t.Sources[f] != ""
	s.Source = t.Sources[f]
	s.LTS = t.IsLTS(f, line)
	if eos := t.EndOfSupport[f]; eos != nil {
		if d := eos[s.Line]; d != "" {
			s.EndOfSupport = d
		} else {
			s.EndOfSupport = eos[strconv.Itoa(line.Major)]
		}
	}
	repo := RepoOfFlavor(f)
	if majorLine {
		s.LatestOfLine = c.newestOfMajor(repo, line.Major)
	} else if r, err := c.GetLastMinor(repo, line); err == nil {
		s.LatestOfLine = r
	}
	if s.HasLTS && !s.LTS {
		for _, l := range c.ltsLines(f) {
			if line.Less(l) {
				if r, err := c.GetLastMinor(repo, l); err == nil {
					s.NextLTS = r
				} else {
					s.NextLTS = l.String()
				}
				break
			}
		}
	}
	return s
}

// newestOfMajor: the newest "major.minor" tag of a repository whose releases are two numbers
// (PostgreSQL 17.12), "" when the list has none.
func (c *Catalog) newestOfMajor(repo string, major int) string {
	best, bestMinor := "", -1
	prefix := strconv.Itoa(major) + "."
	for _, t := range c.Tags[repo] {
		if !strings.HasPrefix(t.Name, prefix) {
			continue
		}
		if m, err := strconv.Atoi(strings.TrimPrefix(t.Name, prefix)); err == nil && m > bestMinor {
			best, bestMinor = t.Name, m
		}
	}
	return best
}
