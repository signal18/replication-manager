// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package licensebuilder

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster/logplugin"
	"github.com/signal18/replication-manager/cluster/pluginsig"
)

func signedPlugin(t *testing.T, name string) Plugin {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	b, err := pluginsig.Sign(priv, []byte("binary of "+name), name, "v4.0.4")
	if err != nil {
		t.Fatal(err)
	}
	return Plugin{Name: name, Data: b}
}

// TestPackageDataRoundTrip: a seat's package with Vigie's data (kind data): streamed in with its
// sha256 and size, extracted under the data base dir (<ShareDir>/plugins/data/assistant/...), a
// rebuild with the same content is the same package, a tampered file is never left in place.
func TestPackageDataRoundTrip(t *testing.T) {
	d := t.TempDir()
	model := filepath.Join(d, "model.gguf")
	os.WriteFile(model, bytes.Repeat([]byte("q8"), 50000), 0o644)
	index := filepath.Join(d, "assistant-index.db")
	os.WriteFile(index, []byte("index"), 0o644)
	plugins := []Plugin{signedPlugin(t, "assistantplugin-rag")}
	data := []DataFile{{Name: "assistant/model.gguf", Path: model}, {Name: "assistant/assistant-index.db", Path: index}}

	pkg := filepath.Join(d, "seat.tar.gz")
	f, _ := os.Create(pkg)
	if err := WritePackageTo(f, "acme", "acme.202612.1", 4, "linux/amd64", time.Unix(1000, 0), plugins, data); err != nil {
		t.Fatal(err)
	}
	f.Close()
	man, err := logplugin.ReadPackageManifest(pkg)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, e := range man.Entries {
		if e.Kind == logplugin.KindData {
			found++
			if e.SHA256 == "" || e.Size == 0 || !strings.HasPrefix(e.Dest, "assistant/") {
				t.Fatalf("data entry %+v", e)
			}
		}
	}
	if found != 2 {
		t.Fatalf("%d data entries", found)
	}
	pull, share := filepath.Join(d, "pull"), filepath.Join(d, "share", "plugins", "data")
	if _, err := logplugin.ExtractPackage(pkg, map[string]string{"plugin": pull, logplugin.KindData: share}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(share, "assistant", "model.gguf"))
	want, _ := os.ReadFile(model)
	if !bytes.Equal(got, want) {
		t.Fatal("the model extracted differs")
	}
	if left, _ := filepath.Glob(filepath.Join(share, "assistant", ".*part*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}

	// a rebuild, another build time, same content: the same package (no new blob in the -pull, F3)
	pkg2 := filepath.Join(d, "seat2.tar.gz")
	f2, _ := os.Create(pkg2)
	WritePackageTo(f2, "acme", "acme.202612.1", 4, "linux/amd64", time.Unix(2000, 0), plugins, data)
	f2.Close()
	if !samePackageFiles(pkg, pkg2) {
		t.Fatal("a rebuild of the same content must be the same package")
	}
	// another model: another package
	os.WriteFile(model, bytes.Repeat([]byte("q4"), 50000), 0o644)
	pkg3 := filepath.Join(d, "seat3.tar.gz")
	f3, _ := os.Create(pkg3)
	WritePackageTo(f3, "acme", "acme.202612.1", 4, "linux/amd64", time.Unix(3000, 0), plugins, data)
	f3.Close()
	if samePackageFiles(pkg, pkg3) {
		t.Fatal("another model is another package")
	}
}
