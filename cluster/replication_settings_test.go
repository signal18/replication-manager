// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The native PostgreSQL plugin declares the DDL capture setting, true by default (today's
// behaviour); a change of it is applied to the servers only when the spec sets or unsets it; it
// is no secret (the API asks global-settings only for a secret, set or unset).
func TestReplicationPluginSettingsNative(t *testing.T) {
	// a cluster without configuration: the manifest and the spec checks read nothing of it
	c := &Cluster{Conf: &config.Config{}}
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

// The shared DDL capture of a PostgreSQL cluster is active while at least one consumer wants it:
// its own logical replication (the native setting, else its former key) or a feed reading it with
// its consent; a setting off never removes it (reconcileDDLCapture disables, never drops).
func TestDDLCaptureConsumers(t *testing.T) {
	feedEntry := func(on bool) []config.ReplPluginEntry {
		return []config.ReplPluginEntry{{Plugin: ReplicationPluginPostgreSQLMariaDBCDC, Settings: map[string]interface{}{ReplPluginSettingCaptureDDL: on}}}
	}
	nativeEntry := func(v interface{}) []config.ReplPluginEntry {
		if v == nil {
			return nil
		}
		return []config.ReplPluginEntry{{Plugin: ReplicationPluginPostgreSQLNative, Settings: map[string]interface{}{ReplPluginSettingCaptureDDL: v}}}
	}
	cases := []struct {
		name          string
		logical       bool
		nativeSetting interface{} // nil: not set
		formerKey     bool        // replication-pg-logical-ddl
		feeds         []bool      // the consent of each feed reading the source
		otherSource   bool        // one more feed, with consent, reading another cluster
		active        bool
	}{
		{"native on, no feed", true, true, true, nil, false, true},
		{"native off, no feed", true, false, true, nil, false, false},
		{"native off, a feed with consent", true, false, true, []bool{true}, false, true},
		{"native on, a feed without consent", true, true, true, []bool{false}, false, true},
		{"native off, a feed without consent", true, false, true, []bool{false}, false, false},
		{"native unset, former key true", true, nil, true, nil, false, true},
		{"native unset, former key false", true, nil, false, nil, false, false},
		{"native unset, former key false, a feed with consent", true, nil, false, []bool{true}, false, true},
		{"not a logical cluster, a feed with consent", false, true, true, []bool{true}, false, true},
		{"not a logical cluster, no feed", false, true, true, nil, false, false},
		{"not a logical cluster, feeds without consent", false, true, true, []bool{false, false}, false, false},
		{"not a logical cluster, the only consenting feed reads another cluster", false, true, true, nil, true, false},
		{"native off, two feeds one with consent", true, false, true, []bool{false, true}, false, true},
	}
	for _, tc := range cases {
		src := &Cluster{Name: "pg", Conf: &config.Config{PgLogicalDDLReplication: tc.formerKey, ReplPluginEntries: nativeEntry(tc.nativeSetting)}}
		if tc.logical {
			src.Topology = config.TopoMasterSlavePgLog
		}
		list := map[string]*Cluster{"pg": src}
		for i, consent := range tc.feeds {
			name := "mdb" + string(rune('a'+i))
			list[name] = &Cluster{Name: name, Conf: &config.Config{ReplicationPluginFeedSourceCluster: "pg", ReplPluginEntries: feedEntry(consent)}}
		}
		if tc.otherSource {
			list["other"] = &Cluster{Name: "other", Conf: &config.Config{ReplicationPluginFeedSourceCluster: "pg2", ReplPluginEntries: feedEntry(true)}}
		}
		for _, c := range list {
			c.clusterList = list
		}
		got := ddlCaptureActive(src.ddlCaptureNative(), len(src.ddlCaptureFeeds()))
		if got != tc.active {
			t.Errorf("%s: active %v, want %v", tc.name, got, tc.active)
		}
	}
}
