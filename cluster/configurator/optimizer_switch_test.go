// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/utils/version"
)

// default_optimizer.cnf as the moduleset renders it (an extract)
const optimizerCnf = `[mysqld]
loose_optimizer_switch='use_index_extensions=off'
loose_optimizer_switch ='index_condition_pushdown=on'
loose_optimizer_switch ='engine_condition_pushdown=on'
loose_optimizer_switch ='in_predicate_conversion=on'
loose_optimizer_switch ='not_null_range_scan=off'
loose_optimizer_switch ='cost_based_order_by_limit=on'
# mysql_command: SET GLOBAL optimizer_switch ='engine_condition_pushdown=on,mrr=on'
`

func mariadb(t *testing.T, s string) *version.Version {
	t.Helper()
	v, _ := version.NewVersionFromString("MariaDB", s)
	return v
}

// MariaDB 12.3 and later: the four flags it refuses are commented out, the others kept.
func TestFilterOptimizerSwitchFrom123(t *testing.T) {
	for _, s := range []string{"12.3.4", "12.3", "13.0.1"} {
		got, removed := FilterOptimizerSwitch(optimizerCnf, mariadb(t, s))
		if strings.Join(removed, ",") != "use_index_extensions,engine_condition_pushdown,in_predicate_conversion,cost_based_order_by_limit" {
			t.Errorf("%s: removed %v", s, removed)
		}
		for _, l := range strings.Split(got, "\n") {
			for _, f := range []string{"use_index_extensions", "engine_condition_pushdown", "in_predicate_conversion", "cost_based_order_by_limit"} {
				if strings.Contains(l, f) && !strings.HasPrefix(l, "#") {
					t.Errorf("%s: %q still set", s, l)
				}
			}
		}
		for _, keep := range []string{"loose_optimizer_switch ='index_condition_pushdown=on'", "loose_optimizer_switch ='not_null_range_scan=off'", "# mysql_command: SET GLOBAL optimizer_switch ='engine_condition_pushdown=on,mrr=on'"} {
			if !strings.Contains(got, "\n"+keep+"\n") {
				t.Errorf("%s: %q lost", s, keep)
			}
		}
	}
}

// An older MariaDB, an unknown version, MySQL: the file as the template says.
func TestFilterOptimizerSwitchBefore123(t *testing.T) {
	mysql, _ := version.NewVersionFromString("MySQL", "8.4.3")
	for name, v := range map[string]*version.Version{"10.11": mariadb(t, "10.11.9"), "11.8": mariadb(t, "11.8.2"), "12.2": mariadb(t, "12.2.1"), "unknown": nil, "mysql": mysql} {
		got, removed := FilterOptimizerSwitch(optimizerCnf, v)
		if got != optimizerCnf || len(removed) != 0 {
			t.Errorf("%s: changed (%v):\n%s", name, removed, got)
		}
	}
}

// The version travels in the template environment as "<flavor> <version>".
func TestDBVersionEnvRoundTrip(t *testing.T) {
	env := map[string]string{DBVersionEnv: DBVersionEnvValue(mariadb(t, "12.3.4"))}
	if env[DBVersionEnv] != "MariaDB 12.3.4" {
		t.Fatalf("value %q", env[DBVersionEnv])
	}
	if v := dbVersionOf(env); v == nil || !v.IsMariaDB() || !v.GreaterEqual("12.3") {
		t.Errorf("read back %+v", v)
	}
	if v := dbVersionOf(map[string]string{}); v != nil {
		t.Errorf("unset: %+v", v)
	}
}
