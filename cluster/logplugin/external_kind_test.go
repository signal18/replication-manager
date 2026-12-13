// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package logplugin

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// The log-plugin loader skips the action tools and rejects an unreadable manifest; a binary
// without a manifest is a log plugin, as before. A commercial plugin (enterprise tier) is loaded
// but runs only with a licence (law T34), the licence plugin always.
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
	manifest("logkind", `{"kind":"Log-Plugin","description":"a log plugin"}`)
	writeFakePlugin(t, dir, "notier", stdioResponse{})
	manifest("notier", `{"description":"a log plugin, manifest without kind"}`)
	writeFakePlugin(t, dir, "snapshot", stdioResponse{})
	manifest("snapshot", `{"name":"plugin-snapshot","kind":"action-cli","tier":"enterprise"}`)
	writeFakePlugin(t, dir, "broken", stdioResponse{})
	manifest("broken", `{"kind":"action-cli",`)
	writeFakePlugin(t, dir, "paid", stdioResponse{})
	manifest("paid", `{"description":"a commercial log plugin","tier":"enterprise"}`)
	writeFakePlugin(t, dir, "licence", stdioResponse{})
	manifest("licence", `{"description":"the licence","tier":"enterprise"}`)

	reg := &Registry{}
	n, rejections, err := LoadPluginsFromDir(dir, reg, LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 || len(rejections) != 1 || !strings.HasPrefix(rejections[0], "plugin-broken: unreadable manifest") {
		t.Fatalf("loaded %d, rejections %v", n, rejections)
	}
	runnable := func(allowed bool) []string {
		var names []string
		for _, p := range reg.All() {
			if Runnable(p, allowed) {
				names = append(names, p.Name())
			}
		}
		sort.Strings(names)
		return names
	}
	same := func(got, want []string) bool {
		return strings.Join(got, ",") == strings.Join(want, ",")
	}
	// no licence: the commercial log plugin does not run, the licence plugin does
	if got, want := runnable(false), []string{"plugin-licence", "plugin-logkind", "plugin-notier", "plugin-plain"}; !same(got, want) {
		t.Fatalf("without a licence: %v, want %v", got, want)
	}
	// a licence: the commercial log plugin runs; the action tool is never loaded
	if got, want := runnable(true), []string{"plugin-licence", "plugin-logkind", "plugin-notier", "plugin-paid", "plugin-plain"}; !same(got, want) {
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
