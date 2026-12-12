package share

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestCheckNoEnterpriseBinaries runs share/scripts/check_no_enterprise_binaries.sh (#2519), the
// guard of every public image, package and release archive: an enterprise plugin binary or its
// manifest fails it, its .sig does not; --require fails without the list; stdin listings with
// symlinks and spaces are read by path.
func TestCheckNoEnterpriseBinaries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script")
	}
	script, err := filepath.Abs(filepath.Join("scripts", "check_no_enterprise_binaries.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	list := filepath.Join(dir, "enterprise-plugins.list")
	if err := os.WriteFile(list, []byte("replplugin-duckdb\r\n\nsnapshotplugin-array\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "root")
	write := func(rel string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(stdin string, args ...string) (int, string) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{script}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), string(out)
		} else if err != nil {
			t.Fatal(err)
		}
		return 0, string(out)
	}

	// signatures and public plugins only: clean
	write("usr/share/replication-manager/plugins/replplugin-duckdb.sig")
	write("usr/share/replication-manager/plugins/plugin-signing.pub")
	write("build/plugins/plugin-connection-storm")
	if rc, out := run("", list, root); rc != 0 {
		t.Fatalf("signatures only: rc=%d, want 0: %s", rc, out)
	}
	// a manifest of an enterprise plugin: refused
	write("build/plugins/snapshotplugin-array.manifest.json")
	if rc, out := run("", list, root); rc != 1 || !strings.Contains(out, "snapshotplugin-array.manifest.json") {
		t.Fatalf("enterprise manifest: rc=%d, want 1: %s", rc, out)
	}
	os.Remove(filepath.Join(root, "build/plugins/snapshotplugin-array.manifest.json"))
	// an enterprise binary anywhere: refused
	write("opt/x/replplugin-duckdb")
	if rc, out := run("", list, root); rc != 1 || !strings.Contains(out, "replplugin-duckdb") {
		t.Fatalf("enterprise binary: rc=%d, want 1: %s", rc, out)
	}

	// stdin listings: a symlink named otherwise is not its target; a path with spaces is read whole
	listing := "lrwxrwxrwx root/root 0 2026-12-12 ./usr/bin/x -> replplugin-duckdb\n" +
		"-rw-r--r-- root/root 64 2026-12-12 ./usr/share/replication-manager/plugins/replplugin-duckdb.sig\n"
	if rc, out := run(listing, list, "-"); rc != 0 {
		t.Fatalf("listing with signatures only: rc=%d, want 0: %s", rc, out)
	}
	if rc, out := run(listing+"-rwxr-xr-x root/root 9 2026-12-12 ./opt/my dir/snapshotplugin-array\n", list, "-"); rc != 1 {
		t.Fatalf("listing with a binary: rc=%d, want 1: %s", rc, out)
	}

	// no list: nothing to check, unless required
	missing := filepath.Join(dir, "none.list")
	if rc, out := run("", missing, root); rc != 0 {
		t.Fatalf("no list: rc=%d, want 0: %s", rc, out)
	}
	if rc, out := run("", "--require", missing, root); rc != 1 {
		t.Fatalf("no list with --require: rc=%d, want 1: %s", rc, out)
	}
}
