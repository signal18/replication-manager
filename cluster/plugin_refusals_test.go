// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"testing"
)

func TestPluginRefusals(t *testing.T) {
	SetPluginRefusals(PluginRefusalPull, map[string]string{"plugin-a": "bad signature"})
	notePluginVerification("/x/replplugin-b", errors.New("wrong wire version"))
	got := pluginRefusalsCopy()
	if got["plugin-a"] != "bad signature" || got["replplugin-b"] != "wrong wire version" {
		t.Fatalf("%v", got)
	}
	notePluginVerification("/x/replplugin-b", nil)
	SetPluginRefusals(PluginRefusalPull, nil)
	if got := pluginRefusalsCopy(); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}
