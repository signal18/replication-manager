// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package logplugin

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
)

// The log-plugin loader skips the action tools and, without a licence, the commercial plugins
// (law T34); a binary without a manifest is a log plugin, as before.
func TestLoadPluginsFromDir_KindAndTier(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script plugins not tested on Windows")
	}
	dir := t.TempDir()
	manifest := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "plugin-"+name+".manifest.json"), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeFakePlugin(t, dir, "plain", stdioResponse{}) // no manifest
	writeFakePlugin(t, dir, "logkind", stdioResponse{})
	manifest("logkind", `{"kind":"log-plugin","description":"a log plugin"}`)
	writeFakePlugin(t, dir, "notier", stdioResponse{})
	manifest("notier", `{"description":"a log plugin, manifest without kind"}`)
	writeFakePlugin(t, dir, "snapshot", stdioResponse{})
	manifest("snapshot", `{"name":"plugin-snapshot","kind":"action-cli","tier":"enterprise"}`)
	writeFakePlugin(t, dir, "paid", stdioResponse{})
	manifest("paid", `{"description":"a commercial log plugin","tier":"enterprise"}`)
	writeFakePlugin(t, dir, "licence", stdioResponse{})
	manifest("licence", `{"description":"the licence","tier":"enterprise"}`)

	load := func(allowed bool) []string {
		t.Helper()
		reg := &Registry{}
		if _, _, err := LoadPluginsFromDir(dir, reg, LoadOptions{CommercialAllowed: allowed}); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, p := range reg.All() {
			names = append(names, p.Name())
		}
		sort.Strings(names)
		return names
	}
	same := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}
	// no licence: the action tool and the commercial log plugin are skipped, the licence plugin loads
	if got, want := load(false), []string{"plugin-licence", "plugin-logkind", "plugin-notier", "plugin-plain"}; !same(got, want) {
		t.Fatalf("without a licence: %v, want %v", got, want)
	}
	// a licence: the commercial log plugin loads; the action tool never does
	if got, want := load(true), []string{"plugin-licence", "plugin-logkind", "plugin-notier", "plugin-paid", "plugin-plain"}; !same(got, want) {
		t.Fatalf("with a licence: %v, want %v", got, want)
	}
}

func TestIsCommercialExternal(t *testing.T) {
	paid := &PluginManifest{Tier: "Enterprise"}
	if !IsCommercialExternal("plugin-paid", paid) {
		t.Fatal("an enterprise manifest is commercial")
	}
	if IsCommercialExternal(LicencePluginName, paid) {
		t.Fatal("the licence plugin is never held back")
	}
	if IsCommercialExternal("plugin-free", nil) || IsCommercialExternal("plugin-free", &PluginManifest{Tier: "free"}) {
		t.Fatal("no manifest or a free tier is not commercial")
	}
	var none *PluginManifest
	if !none.IsLogPlugin() || !(&PluginManifest{}).IsLogPlugin() || (&PluginManifest{Kind: "action-cli"}).IsLogPlugin() {
		t.Fatal("IsLogPlugin")
	}
}
