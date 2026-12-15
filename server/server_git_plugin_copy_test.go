package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestGitPluginCopyFileReplacesRunningBinary: a delivered plugin replaces the installed one while a
// process executes it (Linux answered "text file busy" to the in-place copy, RapidSpace 14/12).
func TestGitPluginCopyFileReplacesRunningBinary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ETXTBSY is Linux's")
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "plugin")
	old, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, old, 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(dst, "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	src := filepath.Join(dir, "delivered")
	if err := os.WriteFile(src, []byte("new build"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := gitPluginCopyFile(src, dst); err != nil {
		t.Fatalf("copy over a running binary: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "new build" {
		t.Fatalf("dst not replaced: %q %v", got, err)
	}
	st, err := os.Stat(dst)
	if err != nil || st.Mode().Perm() != 0755 {
		t.Fatalf("installed mode not kept: %v %v", st, err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestGitPluginCopyFileNewAndMode(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := os.WriteFile(src, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := gitPluginCopyFile(src, dst); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(dst)
	if err != nil || st.Mode().Perm() != 0644 {
		t.Fatalf("mode %v %v", st, err)
	}
	if err := gitPluginCopyFile(filepath.Join(dir, "missing"), dst); err == nil {
		t.Fatal("missing src copied")
	}
}
