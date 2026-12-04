// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"regexp"
	"strings"

	"github.com/signal18/replication-manager/utils/version"
)

// The optimizer_switch flags of the database templates that a MariaDB release no longer knows.
// The template (the collector's ruleset, exported in the moduleset) stays as it is: older servers
// still take these flags. The configuration a server gets is rendered without the ones its
// release refuses: MariaDB 12.3 refuses each of them at every start, one "[ERROR] mariadbd: Error
// while setting value '<flag>=on' to 'optimizer_switch'" line per flag (RapidSpace 2026-12-03).

const (
	// DBVersionEnv is the server's database version ("12.3.4") in its template environment: the
	// monitored version, or the version of the image it is deployed from while it never answered;
	// "" when neither says. Read by the rendering, never written into a file.
	DBVersionEnv = "%%ENV:SVC_CONF_ENV_DB_VERSION%%"
)

// optimizerSwitchRemoved: per flag, the first MariaDB release that refuses it.
var optimizerSwitchRemoved = map[string]string{
	"use_index_extensions":      "12.3",
	"engine_condition_pushdown": "12.3",
	"in_predicate_conversion":   "12.3",
	"cost_based_order_by_limit": "12.3",
}

// optimizerSwitchLine matches one optimizer_switch line of a .cnf: its flag and value, with or
// without loose_, in either spelling (optimizer_switch / optimizer-switch), quoted or not.
var optimizerSwitchLine = regexp.MustCompile(`^\s*(?:loose[_-])?optimizer[_-]switch\s*=\s*['"]?\s*([A-Za-z0-9_]+)\s*=`)

// FilterOptimizerSwitch comments out, in a .cnf's content, the optimizer_switch lines of one flag
// each that the MariaDB release v refuses (optimizerSwitchRemoved), and returns the flags it took
// out. A line holding several flags, any other line, and every line for an older release, an
// unknown version (nil) or a non-MariaDB server are left as they are.
func FilterOptimizerSwitch(content string, v *version.Version) (string, []string) {
	if v == nil || v.Major == 0 || !v.IsMariaDB() {
		return content, nil
	}
	lines := strings.Split(content, "\n")
	var removed []string
	for i, l := range lines {
		m := optimizerSwitchLine.FindStringSubmatch(l)
		if m == nil || strings.Contains(l, ",") {
			continue
		}
		since, ok := optimizerSwitchRemoved[m[1]]
		if !ok || !v.GreaterEqual(since) {
			continue
		}
		lines[i] = "# " + strings.TrimSpace(l) + " # not in MariaDB " + since + "+, left out by replication-manager"
		removed = append(removed, m[1])
	}
	return strings.Join(lines, "\n"), removed
}

// DBVersionEnvValue is DBVersionEnv's value for v: "<flavor> <version>" ("MariaDB 12.3.4"), ""
// for nil.
func DBVersionEnvValue(v *version.Version) string {
	if v == nil || v.Major == 0 {
		return ""
	}
	return v.Flavor + " " + v.ToString()
}

// dbVersionOf reads DBVersionEnv from a template environment: nil when it is unset.
func dbVersionOf(env map[string]string) *version.Version {
	flavor, num, ok := strings.Cut(strings.TrimSpace(env[DBVersionEnv]), " ")
	if !ok || flavor == "" || num == "" {
		return nil
	}
	v, _ := version.NewVersionFromString(flavor, num)
	if v == nil || v.Major == 0 {
		return nil
	}
	return v
}
