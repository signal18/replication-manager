// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package logplugin

import "testing"

// The built-in enterprise-* log plugins are the commercial ones of the 3.1 line (T34): RunLogPlugins
// skips them without a licence of the instance; the free built-ins are never skipped.
func TestCommercialBuiltins(t *testing.T) {
	got := map[string]bool{}
	for _, n := range CommercialBuiltins() {
		got[n] = true
	}
	for _, n := range []string{"enterprise-security", "enterprise-compliance"} {
		if !got[n] {
			t.Errorf("%s must be a commercial built-in (got %v)", n, CommercialBuiltins())
		}
	}
	for _, n := range []string{"errorlog", "slowlog", "auditlog", "plugin-score-ssl"} {
		if IsCommercialBuiltin(n) {
			t.Errorf("%s is free", n)
		}
	}
}
