// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "testing"

// The native PostgreSQL plugin declares the DDL capture setting, true by default (today's
// behaviour); a change of it is applied to the servers only when the spec sets or unsets it; it
// is no secret (the API asks global-settings only for a secret, set or unset).
func TestReplicationPluginSettingsNative(t *testing.T) {
	var c *Cluster
	m := c.ReplicationPlugin(ReplicationPluginPostgreSQLNative).Manifest()
	st, ok := m.Settings.Setting(ReplPluginSettingCaptureDDL)
	if !ok || st.Default != "true" || st.Description == "" {
		t.Fatalf("native setting: %+v %v", st, ok)
	}
	set := ReplicationPluginSettingsSpec{Settings: map[string]interface{}{ReplPluginSettingCaptureDDL: "false"}}
	unset := ReplicationPluginSettingsSpec{Unset: []string{ReplPluginSettingCaptureDDL}}
	other := ReplicationPluginSettingsSpec{Settings: map[string]interface{}{"other": "x"}}
	if !specTouches(set, ReplPluginSettingCaptureDDL) || !specTouches(unset, ReplPluginSettingCaptureDDL) || specTouches(other, ReplPluginSettingCaptureDDL) {
		t.Fatal("specTouches")
	}
	if c.ReplicationPluginSettingHasSecret(ReplicationPluginPostgreSQLNative, set) || c.ReplicationPluginSettingHasSecret(ReplicationPluginPostgreSQLNative, unset) {
		t.Fatal("the capture setting taken for a secret")
	}
}
