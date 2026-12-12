// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPluginRefusals(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "replplugin-b")
	os.WriteFile(bin, []byte("x"), 0o755)

	SetPluginRefusals(PluginRefusalPull, map[string]string{"plugin-a": "bad signature"})
	notePluginVerification(bin, errors.New("wrong wire version"))
	got := pluginRefusalsCopy()
	if got["plugin-a"] != "bad signature" || got["replplugin-b"] != "wrong wire version" {
		t.Fatalf("%v", got)
	}
	// the plugin passes: its refusal goes
	notePluginVerification(bin, nil)
	if got := pluginRefusalsCopy(); got["replplugin-b"] != "" {
		t.Fatalf("passed plugin still refused: %v", got)
	}
	// a refused plugin whose file is removed: its refusal goes
	notePluginVerification(bin, errors.New("unsigned"))
	os.Remove(bin)
	if got := pluginRefusalsCopy(); got["replplugin-b"] != "" {
		t.Fatalf("refusal of a removed file kept: %v", got)
	}
	// the pull no longer holds its refused plugin
	SetPluginRefusals(PluginRefusalPull, nil)
	if got := pluginRefusalsCopy(); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}
