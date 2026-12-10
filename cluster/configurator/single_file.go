// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// Single-file rendering (#1495, CONFIGURATOR_TYPES.md section 5): the tags of a type still select
// rulesets, but what is deployed is one configuration file in which each tag's settings are merged,
// instead of one fragment file per tag. A type whose product reads no include (Manticore, Kafka,
// Memcached: moduleType.Fragments false) is always rendered so; the database (MariaDB, MySQL) can
// choose it (prov-db-config-single-file): its fragments stay in replication-manager.d (the tags'
// sources, the dynamic config reads them), conf.d then holds one replication-manager.cnf, cleaned
// of the variables the server's own config check found unknown.

// SingleFileConfName is the one file of a database's conf.d in single-file mode.
const SingleFileConfName = "replication-manager.cnf"

// CheckDirName is the directory, beside conf.d, of the unfiltered merge in single-file mode: the
// config check (dbjobs create_dummy_config_file, mariadbd --help --verbose) reads it instead of
// conf.d. Reading the filtered file, the check never saw the options it had marked unknown again;
// the marks live in the monitor's memory, so after a repman restart the next render put them back,
// the next check marked them, the next render dropped them: the file flipped at every restart. The
// check reads the same options in both modes. my.cnf never includes it; a dbjobs before it reads
// conf.d, as before.
const CheckDirName = "check.d"

// SingleFile tells whether type t deploys one configuration file: always for a product without
// includes, by choice for the database.
func (configurator *Configurator) SingleFile(t string) bool {
	if mt, ok := moduleTypes[t]; ok && !mt.Fragments {
		return true
	}
	return t == TypeDB && configurator.ClusterConfig.ProvDBConfigSingleFile
}

// mergeRules: how a configuration format names a key, and which keys may repeat.
type mergeRules struct {
	key        func(string) string // the key of a setting line ("" for a line that is none)
	repeatable func(string) bool   // a key whose lines add to each other (plugin_load_add)
}

// settingKey is the key of a setting line: the text before its first '=', ':' or blank, "" for a
// comment, a blank line, a section header or a block's brace.
func settingKey(line string) string {
	t := strings.TrimSpace(line)
	if t == "" || t[0] == '#' || t[0] == ';' || t == "}" || t == "{" || (t[0] == '[' && strings.HasSuffix(t, "]")) || strings.HasSuffix(t, "{") {
		return ""
	}
	// a shell environment file: "export KAFKA_X=..." is the key KAFKA_X
	if rest, ok := strings.CutPrefix(t, "export "); ok {
		t = strings.TrimSpace(rest)
	}
	if i := strings.IndexAny(t, "=: \t"); i > 0 {
		t = t[:i]
	}
	return strings.ToLower(strings.TrimSpace(t))
}

// genericRules: an ini, a properties, an env or a Manticore file: keys as written (lowercase), none
// repeatable across files (a repeated key of one file, Manticore's listen, stays as it is).
var genericRules = mergeRules{key: settingKey, repeatable: func(string) bool { return false }}

// cnfRules: a MariaDB/MySQL option file: loose_x, loose-x and x are one option, the options that
// add a value each time (a plugin to load, a replication filter, an include) add up.
var cnfRules = mergeRules{
	key: func(line string) string {
		k := settingKey(line)
		if k == "" || strings.HasPrefix(k, "!") {
			return k
		}
		return config.NormalizeConfigVarName(k)
	},
	repeatable: func(k string) bool {
		return strings.HasPrefix(k, "!") || strings.HasSuffix(k, "_add") || strings.HasPrefix(k, "replicate_") ||
			k == "binlog_do_db" || k == "binlog_ignore_db" || k == "plugin_load"
	},
}

// confSection is a section of a configuration file: an ini [name], a Manticore "name {" block, or
// the lines before the first one (header "").
type confSection struct {
	header string   // its first line as written
	close  string   // the block's closing brace line, "" for an ini section
	lines  []string // its lines, header and brace excepted
}

// sectionID names a section for the merge: [mysqld] and [MYSQLD] are one, a block by its name.
func sectionID(header string) string {
	h := strings.ToLower(strings.TrimSpace(header))
	h = strings.TrimSuffix(strings.TrimSpace(strings.TrimSuffix(h, "{")), " ")
	return strings.Join(strings.Fields(h), " ")
}

func parseSections(text string) []*confSection {
	secs := []*confSection{{}}
	cur := secs[0]
	inBlock := false
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case inBlock && t == "}":
			cur.close = line
			inBlock = false
			cur = &confSection{header: "\x00after"}
			secs = append(secs, cur)
		case !inBlock && strings.HasSuffix(t, "{") && t != "{":
			cur = &confSection{header: line}
			secs = append(secs, cur)
			inBlock = true
		case !inBlock && len(t) > 1 && t[0] == '[' && strings.HasSuffix(t, "]"):
			cur = &confSection{header: line}
			secs = append(secs, cur)
		default:
			cur.lines = append(cur.lines, line)
		}
	}
	return secs
}

func renderSections(secs []*confSection) string {
	var b strings.Builder
	for _, s := range secs {
		if s.header != "" && s.header != "\x00after" {
			b.WriteString(s.header + "\n")
		}
		for _, l := range s.lines {
			b.WriteString(l + "\n")
		}
		if s.close != "" {
			b.WriteString(s.close + "\n")
		}
	}
	return b.String()
}

// mergeConfigText merges add into base, as the product would read add after base: in the same
// section, a key of add replaces every line of that key in base (at the place of the first one), a
// repeatable key adds its lines (an identical line once), a new key or section is appended. Comments
// of add are kept, with the keys they precede.
func mergeConfigText(base, add string, r mergeRules) string {
	secs := parseSections(base)
	for _, as := range parseSections(add) {
		var bs *confSection
		id := sectionID(as.header)
		for _, s := range secs {
			if s.header != "\x00after" && sectionID(s.header) == id && (s.close != "") == (as.close != "") {
				bs = s
			}
		}
		if bs == nil {
			if as.header == "\x00after" || (as.header == "" && len(strings.TrimSpace(strings.Join(as.lines, ""))) == 0) {
				continue
			}
			secs = append(secs, as)
			continue
		}
		// the lines of add by key, in order; comments ride with the next key
		type group struct {
			key   string
			lines []string
		}
		var groups []*group
		var pending []string
		byKey := map[string]*group{}
		for _, l := range as.lines {
			k := r.key(l)
			if k == "" {
				if strings.TrimSpace(l) != "" {
					pending = append(pending, l)
				}
				continue
			}
			g := byKey[k]
			if g == nil {
				g = &group{key: k}
				byKey[k] = g
				groups = append(groups, g)
			}
			g.lines = append(g.lines, pending...)
			g.lines = append(g.lines, l)
			pending = nil
		}
		for _, g := range groups {
			if r.repeatable(g.key) {
				have := map[string]bool{}
				for _, l := range bs.lines {
					have[strings.TrimSpace(l)] = true
				}
				for _, l := range g.lines {
					if !have[strings.TrimSpace(l)] {
						bs.lines = append(bs.lines, l)
					}
				}
				continue
			}
			out := make([]string, 0, len(bs.lines)+len(g.lines))
			placed := false
			for _, l := range bs.lines {
				if r.key(l) == g.key {
					if !placed {
						out = append(out, g.lines...)
						placed = true
					}
					continue
				}
				out = append(out, l)
			}
			if !placed {
				out = append(out, g.lines...)
			}
			bs.lines = out
		}
		bs.lines = append(bs.lines, pending...)
	}
	return renderSections(secs)
}

// dropKeys removes the setting lines whose key is in drop, and returns the text and the lines
// removed.
func dropKeys(text string, r mergeRules, drop map[string]bool) (string, []string) {
	if len(drop) == 0 {
		return text, nil
	}
	var kept, removed []string
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		if k := r.key(l); k != "" && drop[k] {
			removed = append(removed, strings.TrimSpace(l))
			continue
		}
		kept = append(kept, l)
	}
	return strings.Join(kept, "\n") + "\n", removed
}

// consolidateConfD merges every entry of a database's generated conf.d (the tag fragments it links
// from replication-manager.d and the files repman writes there), in the order the server reads
// them, into one replication-manager.cnf, the entries removed. The options in drop (the server's
// unknown variables, normalized names) are left out. It returns the lines left out.
func consolidateConfD(confd string, drop map[string]bool) ([]string, error) {
	entries, err := os.ReadDir(confd)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Name() != SingleFileConfName && !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names) // !includedir reads a directory in this order
	merged := ""
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(confd, name)) // a symlink is read through
		if err != nil {
			return nil, fmt.Errorf("conf.d entry %s: %w", name, err)
		}
		merged = mergeConfigText(merged, string(data), cnfRules)
	}
	// the unfiltered merge, for the config check only (CheckDirName)
	checkDir := filepath.Join(filepath.Dir(confd), CheckDirName)
	if err := os.MkdirAll(checkDir, 0755); err != nil {
		return nil, err
	}
	check := "# replication-manager: the configurator's tags merged, unfiltered, for the config check only (#1495); never included by my.cnf\n" + merged
	if err := os.WriteFile(filepath.Join(checkDir, SingleFileConfName), []byte(check), 0644); err != nil {
		return nil, err
	}
	merged, dropped := dropKeys(merged, cnfRules, drop)
	var b strings.Builder
	b.WriteString("# replication-manager: the configurator's tags merged into one file (prov-db-config-single-file, #1495)\n")
	b.WriteString("# from: " + strings.Join(names, " ") + "\n")
	for _, d := range dropped {
		b.WriteString("# left out, unknown to this server (its config check): " + d + "\n")
	}
	b.WriteString(merged)
	if err := os.WriteFile(filepath.Join(confd, SingleFileConfName), []byte(b.String()), 0644); err != nil {
		return nil, err
	}
	for _, name := range names {
		if err := os.Remove(filepath.Join(confd, name)); err != nil {
			return nil, err
		}
	}
	return dropped, nil
}
