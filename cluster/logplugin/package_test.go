package logplugin

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestPackage(t *testing.T, path string, entries []ManifestEntry, files map[string][]byte) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name string, data []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range files {
		add(name, data)
	}
	man := PackageManifest{Format: "cloud18-license-package/v1", Company: "company", Entries: entries}
	mj, _ := json.Marshal(man)
	add("manifest.json", mj)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestExtractPackage(t *testing.T) {
	dir := t.TempDir()
	pkg := filepath.Join(dir, "pkg.tar.gz")
	files := map[string][]byte{
		"plugins/plugin-demo":     []byte("BINARY"),
		"plugins/plugin-demo.sig": []byte("SIG"),
		"license.json":            []byte(`{"domain":"company"}`),
		"license.sig":             []byte("LICSIG"),
		"master.pub":              []byte("PUB"),
	}
	entries := []ManifestEntry{
		{Path: "plugins/plugin-demo", Dest: "plugins/plugin-demo", Kind: "plugin"},
		{Path: "plugins/plugin-demo.sig", Dest: "plugins/plugin-demo.sig", Kind: "plugin-sig"},
		{Path: "license.json", Dest: "license.json", Kind: "license"},
		{Path: "license.sig", Dest: "license.sig", Kind: "license-sig"},
		{Path: "master.pub", Dest: "master.pub", Kind: "pubkey"},
	}
	writeTestPackage(t, pkg, entries, files)

	base := filepath.Join(dir, "datadir")
	baseByKind := map[string]string{"plugin": base, "plugin-sig": base, "license": base, "license-sig": base, "pubkey": base}
	man, err := ExtractPackage(pkg, baseByKind)
	if err != nil {
		t.Fatal(err)
	}
	if man.Company != "company" || len(man.Entries) != 5 {
		t.Fatalf("manifest: %+v", man)
	}
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(base, rel))
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		if string(got) != string(want) {
			t.Fatalf("%s = %q, want %q", rel, got, want)
		}
	}
	if fi, _ := os.Stat(filepath.Join(base, "plugins/plugin-demo")); fi.Mode()&0o111 == 0 {
		t.Fatal("plugin binary should be executable")
	}
}

func TestExtractPackageTraversalRejected(t *testing.T) {
	dir := t.TempDir()
	pkg := filepath.Join(dir, "evil.tar.gz")
	writeTestPackage(t, pkg,
		[]ManifestEntry{{Path: "evil", Dest: "../../etc/evil", Kind: "plugin"}},
		map[string][]byte{"evil": []byte("x")})
	if _, err := ExtractPackage(pkg, map[string]string{"plugin": filepath.Join(dir, "base")}); err == nil {
		t.Fatal("expected path-traversal destination to be rejected")
	}
}

// TestExtractPackageDataChecked: a data file (Vigie's model) is extracted under the data base dir
// when its bytes match the manifest's sha256 and size; one that does not is refused and the file in
// place is kept (atomic: never a part of a file, never a temporary file left).
func TestExtractPackageDataChecked(t *testing.T) {
	d := t.TempDir()
	model := []byte("the model bytes")
	sum := sha256.Sum256(model)
	share := filepath.Join(d, "share")
	os.MkdirAll(filepath.Join(share, "assistant"), 0o755)
	os.WriteFile(filepath.Join(share, "assistant", "m.gguf"), []byte("an older model"), 0o644)
	// the manifest names another sha256 than its bytes: refused, the file in place kept
	bad := filepath.Join(d, "bad.tar.gz")
	other := []byte("altered model!!")
	writeTestPackage(t, bad, []ManifestEntry{{Path: "data/assistant/m.gguf", Dest: "assistant/m.gguf", Kind: KindData,
		SHA256: hex.EncodeToString(sum[:]), Size: int64(len(other))}}, map[string][]byte{"data/assistant/m.gguf": other})
	if _, err := ExtractPackage(bad, map[string]string{KindData: share}); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("an altered data file must be refused: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(share, "assistant", "m.gguf")); string(b) != "an older model" {
		t.Fatalf("the file in place must be kept: %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(share, "assistant", ".*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	// the good one replaces it
	good := filepath.Join(d, "good.tar.gz")
	writeTestPackage(t, good, []ManifestEntry{{Path: "data/assistant/m.gguf", Dest: "assistant/m.gguf", Kind: KindData,
		SHA256: hex.EncodeToString(sum[:]), Size: int64(len(model))}}, map[string][]byte{"data/assistant/m.gguf": model})
	if _, err := ExtractPackage(good, map[string]string{KindData: share}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(share, "assistant", "m.gguf")); !bytes.Equal(b, model) {
		t.Fatalf("extracted %q", b)
	}
	// a destination out of the data dir is refused
	esc := filepath.Join(d, "esc.tar.gz")
	writeTestPackage(t, esc, []ManifestEntry{{Path: "data/x", Dest: "../x", Kind: KindData}}, map[string][]byte{"data/x": []byte("x")})
	if _, err := ExtractPackage(esc, map[string]string{KindData: share}); err == nil {
		t.Fatal("a traversal must be refused")
	}
}

// TestSyncDataDir: the pull's plugins/data/assistant mirrored into the share: a new file copied, an
// unchanged one (same size and time) not read again, one the pull no longer has removed.
func TestSyncDataDir(t *testing.T) {
	d := t.TempDir()
	src, dst := filepath.Join(d, "pull"), filepath.Join(d, "share")
	os.MkdirAll(src, 0o755)
	os.WriteFile(filepath.Join(src, "a.gguf"), []byte("model a"), 0o644)
	os.WriteFile(filepath.Join(src, ".hidden"), []byte("x"), 0o644)
	os.MkdirAll(dst, 0o755)
	os.WriteFile(filepath.Join(dst, "old.gguf"), []byte("an old model"), 0o644)
	n, err := SyncDataDir(src, dst)
	if err != nil || n != 2 {
		t.Fatalf("first sync: %d %v", n, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "a.gguf")); string(b) != "model a" {
		t.Fatalf("copied %q", b)
	}
	if _, err := os.Stat(filepath.Join(dst, "old.gguf")); !os.IsNotExist(err) {
		t.Fatal("a file the pull no longer has must be removed (one version kept)")
	}
	if _, err := os.Stat(filepath.Join(dst, ".hidden")); !os.IsNotExist(err) {
		t.Fatal("dot files are not data")
	}
	if n, err := SyncDataDir(src, dst); err != nil || n != 0 {
		t.Fatalf("an unchanged file is not copied again: %d %v", n, err)
	}
}
