// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"strings"

	"github.com/signal18/replication-manager/utils/dbvariables"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/version"
)

// ImposedValue is a value a template file imposes on one of its options for a flavor and a
// version range, instead of the value the file's content gives (#2696). It travels in the file
// variable's value, beside path and fmt (the moduleset tree's ruleset.json `$value`, the
// export's var_value, the collector's variable as the feed writes it): a file without
// "imposed" is the file of before, byte for byte.
//
//	"imposed": [{"flavor": "MariaDB", "from": "11.4", "name": "innodb_log_file_size", "value": "1G"}]
type ImposedValue struct {
	Flavor  string `json:"flavor"`            // "MariaDB", "MySQL"; "" any flavor
	From    string `json:"from,omitempty"`    // the first version it applies to; "" no lower bound
	To      string `json:"to,omitempty"`      // the first version it no longer applies to; "" none
	Section string `json:"section,omitempty"` // the option group; "" the file's first server group, else mysqld
	Name    string `json:"name"`              // the option, any spelling
	Value   string `json:"value"`             // the value; %%ENV%% resolved like the content
}

// applies says whether the value is imposed on a server of version v: its flavor, and v in
// [From, To). An unknown version gets nothing imposed.
func (iv ImposedValue) applies(v *version.Version) bool {
	if v == nil || v.Major == 0 || strings.TrimSpace(iv.Name) == "" {
		return false
	}
	if iv.Flavor != "" && !strings.EqualFold(iv.Flavor, v.Flavor) {
		return false
	}
	if iv.From != "" && !v.GreaterEqual(iv.From) {
		return false
	}
	if iv.To != "" && !v.Lower(iv.To) {
		return false
	}
	return true
}

// imposeValues sets, in one template .cnf content, the values imposed for the server's version,
// each through ResolveConfigValue (a preserved value wins; an option the series does not know is
// left to the series filter), and returns the "name=value" it imposed. The option's line keeps
// its spelling (loose_, '-'); an option the file does not set is added to its group.
func (f *dbOptionFilter) imposeValues(content string, imposed []ImposedValue, env map[string]string) (string, []string) {
	if f == nil || len(imposed) == 0 {
		return content, nil
	}
	var done []string
	for _, iv := range imposed {
		if !iv.applies(f.version) {
			continue
		}
		value := misc.ExtractKey(iv.Value, env)
		name := dbvariables.Normalize(iv.Name)
		tmpl, found := cnfOptionValue(content, name, f.version)
		d := ResolveConfigValue(ConfigValueInput{Listed: f.listed(name), InTemplate: found, Template: tmpl, Imposed: &value, Preserved: f.preserved(name)})
		if d.From != ValueFromImposed {
			continue
		}
		content = setCnfOption(content, iv.Section, iv.Name, d.Value, f.version)
		done = append(done, name+"="+d.Value)
	}
	return content, done
}

// cnfOptionValue is the value the last line of option name (normalized) in a server group gives.
func cnfOptionValue(content, name string, v *version.Version) (string, bool) {
	in, value, found := false, "", false
	for _, l := range strings.Split(content, "\n") {
		if sectionHeader.MatchString(l) {
			in = serverSection(l, v)
			continue
		}
		if in && cnfRules.key(l) == name {
			_, val, _ := strings.Cut(l, "=")
			value, found = strings.TrimSpace(val), true
		}
	}
	return value, found
}

// setCnfOption gives option name the value: every line of it in its group is rewritten in place,
// its spelling kept; when none, a line "name = value" is added at the end of the group. The group
// is section, or, when "", the server's groups (serverSection) for the rewrite and the file's
// first one for an addition (a new [mysqld] at the end when the file has none).
func setCnfOption(content, section, name, value string, v *version.Version) string {
	norm := dbvariables.Normalize(name)
	inGroup := func(header string) bool {
		if section == "" {
			return serverSection(header, v)
		}
		return strings.EqualFold(strings.TrimSpace(strings.Trim(strings.TrimSpace(header), "[]")), section)
	}
	lines := strings.Split(content, "\n")
	in, replaced, end, groups := false, false, -1, 0
	for i, l := range lines {
		if sectionHeader.MatchString(l) {
			in = inGroup(l)
			if in {
				groups++
				if groups == 1 || section != "" {
					end = i
				}
			}
			continue
		}
		if !in {
			continue
		}
		if cnfRules.key(l) == norm {
			key, _, _ := strings.Cut(l, "=")
			lines[i] = strings.TrimRight(key, " \t") + " = " + value
			replaced = true
		}
		if strings.TrimSpace(l) != "" && (groups == 1 || section != "") {
			end = i
		}
	}
	if replaced {
		return strings.Join(lines, "\n")
	}
	line := name + " = " + value
	if end < 0 {
		group := section
		if group == "" {
			group = "mysqld"
		}
		return strings.TrimRight(content, "\n") + "\n[" + group + "]\n" + line + "\n"
	}
	lines = append(lines[:end+1], append([]string{line}, lines[end+1:]...)...)
	return strings.Join(lines, "\n")
}
