// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/dbvariables"
	"github.com/signal18/replication-manager/utils/version"
)

// Release-series option lists (#2696, CONFIGURATOR_TYPES.md "Release-series option lists"): a
// database server is given only the options its release series knows. The list of the series
// (utils/dbvariables, embedded from share/opensvc/variables) decides first; the server's own
// config check (dbjobs --help --verbose, the unknown-variable marks) still marks what a list
// missed, and an option the running server reports is never left out (F5). Two rules decide
// every option, in one function (ResolveConfigValue): a preserved value wins over a value the
// template imposes for a version, and an option the series does not know is left out, even when
// it is preserved.

var seriesLists sync.Map // file name -> *dbvariables.List, or a nil *List when there is no file

// SeriesVariables is the option list of v's release series: its major.minor and flavor pick the
// file. nil, false when v is nil or unknown, or no list exists for the series (Percona, a series
// never captured): nothing is then left out.
func SeriesVariables(v *version.Version) (*dbvariables.List, bool) {
	if v == nil || v.Major == 0 {
		return nil, false
	}
	name := dbvariables.FileName(v.Flavor, v.Major, v.Minor)
	if name == "" {
		return nil, false
	}
	if l, ok := seriesLists.Load(name); ok {
		list := l.(*dbvariables.List)
		return list, list != nil
	}
	data, err := fs.ReadFile(share.EmbededDbModuleFS, dbvariables.Dir+"/"+name)
	var list *dbvariables.List
	if err == nil {
		list = dbvariables.Parse(strings.ToLower(v.Flavor), fmt.Sprintf("%d.%d", v.Major, v.Minor), data)
		if list.Len() == 0 {
			list = nil
		}
	}
	seriesLists.Store(name, list)
	return list, list != nil
}

// SeriesName is "MariaDB 11.4" for v, "" for nil.
func SeriesName(v *version.Version) string {
	if v == nil || v.Major == 0 {
		return ""
	}
	return fmt.Sprintf("%s %d.%d", v.Flavor, v.Major, v.Minor)
}

// PreservedValue is a client's preserved value of one option (cluster: VariableState.Preserved):
// its value, its source ("server-specific", "cluster-level", ...) and its PreservedPriority
// (1 server-specific, 2 cluster-level; 0 or 3: not preserved).
type PreservedValue struct {
	Value    string
	Source   string
	Priority int
}

// preserves says whether p is a client's preserved value (priority 1 or 2).
func (p *PreservedValue) preserves() bool {
	return p != nil && (p.Priority == 1 || p.Priority == 2)
}

// DBConfigFacts is what the cluster knows of one database server that its configuration's
// rendering decides on. A nil *DBConfigFacts renders as before #2696 (no live marks, no
// preserved values, the version from the template environment only).
type DBConfigFacts struct {
	// Unknown: the options the server's own config check found unknown and the running server
	// does not report (normalized names): left out of the single file (#1495).
	Unknown map[string]bool
	// Runtime: the options the running server reports (normalized): never left out.
	Runtime map[string]bool
	// Preserved: the client's preserved values (normalized names).
	Preserved map[string]PreservedValue
	// VersionGuessed: the template environment's version is a guess (the server never answered
	// and its image tag names no version: latest), not one the series filter may judge by: the
	// configuration is rendered as with no version, and rendered again once it is known.
	VersionGuessed bool
	// Arch: the server's architecture (uname -m: x86_64, aarch64), "" when unknown: the overlay's
	// bootstrap/<arch>/ of that architecture only, none when unknown (overlay.go).
	Arch string

	// Result: what the rendering did, filled by GenerateDatabaseConfig.
	Result DBConfigResult
}

// DBConfigResult is what one rendering of a server's configuration left out or imposed.
type DBConfigResult struct {
	Series           string                    // "MariaDB 11.4"; "" when the version is unknown
	NoList           bool                      // a version, but no option list for its series
	VersionUnknown   bool                      // rendered with no version known: to render again once known
	LeftOut          []string                  // template options the series does not know
	PreservedLeftOut map[string]PreservedValue // preserved options the series does not know
	Imposed          []string                  // "name=value" imposed for the version
}

// dbOptionFilter decides, for one server, which option of its rendered configuration is listed
// (known to its series): the series' list, the options the running server reports, and every
// option when there is no list.
type dbOptionFilter struct {
	version *version.Version
	list    *dbvariables.List
	facts   *DBConfigFacts
}

// listed: the running server reports it, the list cannot judge it (dbvariables.List.Judges: a
// plugin the capture did not load), or the list knows it.
func (f *dbOptionFilter) listed(name string) bool {
	n := dbvariables.Normalize(name)
	if f.facts != nil && f.facts.Runtime[n] {
		return true
	}
	return !f.list.Judges(n) || f.list.Knows(n)
}

func (f *dbOptionFilter) preserved(name string) *PreservedValue {
	if f.facts == nil {
		return nil
	}
	if p, ok := f.facts.Preserved[dbvariables.Normalize(name)]; ok {
		return &p
	}
	return nil
}

// ConfigValueInput is what decides one option of one server's rendered configuration.
type ConfigValueInput struct {
	Listed     bool            // the server's release series knows it (true without a list)
	InTemplate bool            // the template sets it
	Template   string          // the template's value
	Imposed    *string         // the value the template imposes for the server's version
	Preserved  *PreservedValue // the client's preserved value
}

// Origins of a decided value.
const (
	ValueFromTemplate  = "template"
	ValueFromImposed   = "imposed"
	ValueFromPreserved = "preserved"
)

// ConfigValueDecision is how one option is written.
type ConfigValueDecision struct {
	Write            bool   // the option is written at all
	Value            string // the value the server gets
	From             string // ValueFrom*; "" when not written
	PreservedDropped bool   // a preserved value is left out: the series does not know the option
}

// ResolveConfigValue is the precedence of one option's value (#2696, the maintainer's rule):
//
//  1. an option the server's release series does not know is not written, whatever sets it:
//     the template, an imposed value, even the client's preserved value (the server would
//     refuse it); a preserved value left out so is said (PreservedDropped: a config state);
//  2. the client's preserved value (server-specific or cluster-level) wins over everything else;
//  3. the value the template imposes for the server's version wins over the template default;
//  4. the template's value.
func ResolveConfigValue(in ConfigValueInput) ConfigValueDecision {
	preserved := in.Preserved.preserves()
	if !in.Listed {
		return ConfigValueDecision{PreservedDropped: preserved}
	}
	switch {
	case preserved:
		return ConfigValueDecision{Write: true, Value: in.Preserved.Value, From: ValueFromPreserved}
	case in.Imposed != nil:
		return ConfigValueDecision{Write: true, Value: *in.Imposed, From: ValueFromImposed}
	case in.InTemplate:
		return ConfigValueDecision{Write: true, Value: in.Template, From: ValueFromTemplate}
	}
	return ConfigValueDecision{}
}

// serverSection says whether the server reads an option-file group: [mysqld], [server],
// [mariadb], [mariadbd], [galera], and the group of its own series ([mariadb-11.4],
// [mysqld-8.0]). The other groups ([client], [mysqldump], [sst], [mariabackup], another series'
// group) are read by other programs or other releases: nothing in them is judged.
func serverSection(header string, v *version.Version) bool {
	name := strings.ToLower(strings.TrimSpace(strings.Trim(strings.TrimSpace(header), "[]")))
	switch name {
	case "mysqld", "server", "mariadb", "mariadbd", "galera":
		return true
	}
	if v == nil {
		return false
	}
	series := fmt.Sprintf("%d.%d", v.Major, v.Minor)
	for _, p := range []string{"mysqld-", "mariadb-", "mariadbd-", "server-"} {
		if name == p+series {
			return true
		}
	}
	return false
}

var sectionHeader = regexp.MustCompile(`^\s*\[[^\]]*\]\s*$`)

// filterCnfBySeries comments out, in one template .cnf content, the options of the server's
// groups (serverSection) its series does not know (ResolveConfigValue), each with the reason, and
// returns the names left out. An option of a family the list does not know (a plugin the capture
// did not load: spider, rocksdb, the engines bundle) is kept; the server's own check judges it.
func (f *dbOptionFilter) filterCnfBySeries(content string) (string, []string) {
	if f == nil || f.list == nil {
		return content, nil
	}
	lines := strings.Split(content, "\n")
	in := false
	var left []string
	for i, l := range lines {
		if sectionHeader.MatchString(l) {
			in = serverSection(l, f.version)
			continue
		}
		k := cnfRules.key(l)
		if !in || k == "" || strings.HasPrefix(k, "!") {
			continue
		}
		if ResolveConfigValue(ConfigValueInput{Listed: f.listed(k), InTemplate: true}).Write {
			continue
		}
		lines[i] = "# " + strings.TrimSpace(l) + " # not an option of " + SeriesName(f.version) + ", left out by replication-manager"
		left = append(left, k)
	}
	return strings.Join(lines, "\n"), left
}

// filterPreservedBySeries drops, from a preserved or delta .cnf deployed in custom.d, the
// options the server's series does not know, and returns the preserved ones so left out (the
// cluster raises a config state for each).
func (f *dbOptionFilter) filterPreservedBySeries(content string) (string, map[string]PreservedValue) {
	if f == nil || f.list == nil {
		return content, nil
	}
	lines := strings.Split(content, "\n")
	kept := lines[:0:0]
	in := false
	var dropped map[string]PreservedValue
	for _, l := range lines {
		if sectionHeader.MatchString(l) {
			in = serverSection(l, f.version)
			kept = append(kept, l)
			continue
		}
		k := cnfRules.key(l)
		if in && k != "" && !strings.HasPrefix(k, "!") {
			p := f.preserved(k)
			d := ResolveConfigValue(ConfigValueInput{Listed: f.listed(k), InTemplate: true, Preserved: p})
			if !d.Write {
				if d.PreservedDropped {
					if dropped == nil {
						dropped = map[string]PreservedValue{}
					}
					dropped[k] = *p
				}
				continue
			}
		}
		kept = append(kept, l)
	}
	return strings.Join(kept, "\n"), dropped
}

// sortedKeys of a set of names.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// newDBOptionFilter is the option filter of one server's rendering: its version from the
// template environment (DBVersionEnv: the monitored version, else the one of the image it is
// deployed from), the list of its series, the cluster's facts. A version unknown renders
// unfiltered, with an INFO log line. prov-db-config-series-filter off: no list (every option is
// listed, nothing left out, no series in the result: the config states are not raised), the
// imposed values and the precedence of ResolveConfigValue otherwise unchanged.
func (configurator *Configurator) newDBOptionFilter(datadir string, env map[string]string, facts *DBConfigFacts) *dbOptionFilter {
	v := dbVersionOf(env)
	if !configurator.ClusterConfig.ProvDBConfigSeriesFilter {
		return &dbOptionFilter{version: v, facts: facts}
	}
	if facts != nil && facts.VersionGuessed {
		v = nil
	}
	if v != nil && v.IsPostgreSQL() {
		// option lists are MariaDB's and MySQL's (Percona: none yet, CINF0045): a PostgreSQL
		// server's configuration is not judged by a series, and no state says it
		return &dbOptionFilter{version: v, facts: facts}
	}
	list, _ := SeriesVariables(v)
	if facts != nil {
		facts.Result = DBConfigResult{Series: SeriesName(v), NoList: v != nil && list == nil, VersionUnknown: v == nil}
	}
	switch {
	case configurator.Logger == nil:
	case v == nil:
		configurator.Logger.Infof("Config %s: database version unknown, rendered without a release series' option list (#2696)", datadir)
	case list == nil:
		configurator.Logger.Infof("Config %s: no option list for %s, rendered unfiltered (#2696)", datadir, SeriesName(v))
	}
	return &dbOptionFilter{version: v, list: list, facts: facts}
}

// render applies, to one template .cnf, the values imposed for the server's version, then the
// series' filter, logs both and records them in the facts' result.
func (f *dbOptionFilter) render(c *Configurator, fpath, content string, imposed []ImposedValue, env map[string]string) string {
	if f == nil {
		return content
	}
	content, set := f.imposeValues(content, imposed, env)
	content, left := f.filterCnfBySeries(content)
	if len(set) > 0 && c.Logger != nil {
		c.Logger.Infof("Config %s: %s imposed for %s", fpath, strings.Join(set, ", "), SeriesName(f.version))
	}
	if len(left) > 0 && c.Logger != nil {
		c.Logger.Infof("Config %s: %s left out, not options of %s", fpath, strings.Join(left, ", "), SeriesName(f.version))
	}
	if f.facts != nil {
		f.facts.Result.Imposed = append(f.facts.Result.Imposed, set...)
		f.facts.Result.LeftOut = append(f.facts.Result.LeftOut, left...)
	}
	return content
}

// renderPreserved applies the series' filter to a preserved or delta file deployed in custom.d,
// logs the preserved values left out and records them in the facts' result.
func (f *dbOptionFilter) renderPreserved(c *Configurator, fname, content string) string {
	if f == nil {
		return content
	}
	content, dropped := f.filterPreservedBySeries(content)
	for _, name := range sortedKeys(dropped) {
		if c.Logger == nil {
			break
		}
		c.Logger.Warnf("Config %s: preserved %s (%s) left out, not an option of %s", fname, name, dropped[name].Source, SeriesName(f.version))
	}
	if f.facts != nil && len(dropped) > 0 {
		if f.facts.Result.PreservedLeftOut == nil {
			f.facts.Result.PreservedLeftOut = map[string]PreservedValue{}
		}
		for k, v := range dropped {
			f.facts.Result.PreservedLeftOut[k] = v
		}
	}
	return content
}
