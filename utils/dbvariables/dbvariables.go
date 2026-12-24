// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package dbvariables holds the option lists of the database release series (#2696): one file
// per flavor and series (share/opensvc/variables/<flavor>-<major>.<minor>.txt), the options
// `mariadbd --verbose --help` / `mysqld --verbose --help` prints on the official Docker image of
// the series' latest patch, normalized (config.NormalizeConfigVarName), sorted, one per line.
// MariaDB and MySQL add no option in a patch release, so the series is the unit. The capture is
// share/scripts/capture_db_variables.sh; the configurator leaves out of a server's configuration
// what its series' list does not name (CONFIGURATOR_TYPES.md, "Release-series option lists").
package dbvariables

import (
	"bufio"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// Dir is the lists' directory, relative to share/ (the embedded file system's root).
const Dir = "opensvc/variables"

// FileName is the list of a flavor's series: "mariadb-10.6.txt", "mysql-8.0.txt"; "" for a
// flavor or a version without a series.
func FileName(flavor string, major, minor int) string {
	f := strings.ToLower(strings.TrimSpace(flavor))
	if f == "" || major <= 0 || minor < 0 {
		return ""
	}
	return fmt.Sprintf("%s-%d.%d.txt", f, major, minor)
}

// Normalize is the name a list holds for an option: lower case, '-' as '_', no loose_ prefix.
func Normalize(name string) string {
	return config.NormalizeConfigVarName(strings.ToLower(strings.TrimSpace(name)))
}

// helpOption: an option line of the help's first part ("  --name[=#]", "  -h, --datadir=name").
var helpOption = regexp.MustCompile(`^\s{1,4}(?:-[A-Za-z?#], )?--([A-Za-z0-9][A-Za-z0-9_.-]*)`)

// helpVariable: a row of the help's variables table ("name    value").
var helpVariable = regexp.MustCompile(`^([a-z0-9][a-z0-9_.-]*)(?:\s|$)`)

// ParseHelp reads a `--verbose --help` output and returns its options, normalized, sorted, once
// each: the options of the first part, and the rows of the "Variables (--variable-name=value)"
// table. The table ends at its first blank line.
func ParseHelp(out string) []string {
	seen := map[string]bool{}
	inTable, pastDashes := false, false
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		l := strings.TrimRight(sc.Text(), "\r")
		switch {
		case strings.HasPrefix(l, "Variables (--variable-name=value)"):
			inTable, pastDashes = true, false
			continue
		case inTable && !pastDashes:
			if strings.HasPrefix(l, "---") {
				pastDashes = true
			}
			continue
		case inTable:
			if strings.TrimSpace(l) == "" {
				inTable = false
				continue
			}
			if m := helpVariable.FindStringSubmatch(l); m != nil {
				seen[Normalize(m[1])] = true
			}
			continue
		}
		if m := helpOption.FindStringSubmatch(l); m != nil {
			seen[Normalize(m[1])] = true
		}
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		if n != "" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// List is the options one release series knows.
type List struct {
	Flavor   string // "mariadb", "mysql"
	Series   string // "10.6"
	names    map[string]bool
	sorted   []string        // the names, sorted: the abbreviations
	families map[string]bool // the first word of every name (innodb, aria, spider)
}

// Parse reads a list file: one normalized name per line; blank lines and # comments ignored.
func Parse(flavor, series string, data []byte) *List {
	l := &List{Flavor: flavor, Series: series, names: map[string]bool{}, families: map[string]bool{}}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		n := Normalize(line)
		if !l.names[n] {
			l.names[n] = true
			l.sorted = append(l.sorted, n)
			l.families[family(n)] = true
		}
	}
	sort.Strings(l.sorted)
	return l
}

// Len is the number of options the list names.
func (l *List) Len() int {
	if l == nil {
		return 0
	}
	return len(l.names)
}

// optionPrefixes: the prefixes an option file accepts in front of an option's name
// (my_getopt: --skip-x, --disable-x, --enable-x set a boolean, --maximum-x its upper bound).
var optionPrefixes = []string{"skip_", "disable_", "enable_", "maximum_"}

// family is the first word of an option's name: "innodb" of innodb_buffer_pool_size.
func family(n string) string {
	f, _, _ := strings.Cut(n, "_")
	return f
}

// Knows says whether the series knows the option name (any spelling: loose_, '-' or '_'), also
// under one of the prefixes an option file accepts (skip_, disable_, enable_, maximum_), or as
// the abbreviation of one (my_getopt takes a unique prefix: ignore_db_dir is ignore_db_dirs). A
// nil list knows everything: no list, nothing is judged.
func (l *List) Knows(name string) bool {
	if l == nil {
		return true
	}
	n := Normalize(name)
	if l.names[n] {
		return true
	}
	for _, p := range optionPrefixes {
		if rest, ok := strings.CutPrefix(n, p); ok && l.names[rest] {
			return true
		}
	}
	// an abbreviation: a name of the list starts with it (an ambiguous one is kept too: the
	// server, not the list, refuses it)
	i := sort.SearchStrings(l.sorted, n)
	return i < len(l.sorted) && strings.HasPrefix(l.sorted[i], n)
}

// OwnerOption is the longest option of the list whose name, followed by '_', starts the option's
// name: the option that enables a plugin for the options of that plugin (server_audit of
// server_audit_file_path, validate_password of validate_password_length: my_getopt names a
// plugin's options after the plugin and adds one to enable it), innodb of the InnoDB options.
// "" when no option of the list prefixes it, and for a nil list.
func (l *List) OwnerOption(name string) string {
	if l == nil {
		return ""
	}
	n := Normalize(name)
	for i := strings.LastIndex(n, "_"); i > 0; i = strings.LastIndex(n[:i], "_") {
		if l.names[n[:i]] {
			return n[:i]
		}
	}
	return ""
}

// Judges says whether the list can judge the option: an option of a family (its first word) that
// no option of the list shares is a plugin's the capture did not load (spider, rocksdb, an
// engines bundle plugin, a Galera build), or another flavor's (aria on MySQL): the list cannot
// say the server refuses it. A nil list judges nothing.
func (l *List) Judges(name string) bool {
	if l == nil {
		return false
	}
	n := Normalize(name)
	for _, p := range optionPrefixes {
		if rest, ok := strings.CutPrefix(n, p); ok && l.families[family(rest)] {
			return true
		}
	}
	return l.families[family(n)]
}
