// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitRun runs git for a fixture, the test skipped where git is not installed.
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	cmd := exec.Command("git", append([]string{"-c", "protocol.file.allow=always", "-c", "user.name=t", "-c", "user.email=t@t", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestPullDataSync: a -pull repository linking a data repository as a submodule under plugins/data/
// gets that data cloned apart into <datadir>/.pull-data/<name>, without its .git, the commit held
// beside it; nothing again while the link stays; a moved link (the data's one version replaced)
// clones again and swaps; a link to a commit the data repository no longer has keeps the data in
// place; a -pull repository without submodule: nothing.
func TestPullDataSync(t *testing.T) {
	root := t.TempDir()
	data, pull := filepath.Join(root, "vigie-data"), filepath.Join(root, "pull")
	os.MkdirAll(data, 0o755)
	os.MkdirAll(pull, 0o755)
	gitRun(t, data, "init", "-q")
	os.WriteFile(filepath.Join(data, "assistant-index.db"), []byte("index v1"), 0o644)
	os.WriteFile(filepath.Join(data, "model.gguf"), []byte("model v1"), 0o644)
	gitRun(t, data, "add", "-A")
	gitRun(t, data, "commit", "-q", "-m", "v1")
	v1 := gitRun(t, data, "rev-parse", "HEAD")

	gitRun(t, pull, "init", "-q")
	os.WriteFile(filepath.Join(pull, "news.json"), []byte("{}"), 0o644)
	gitRun(t, pull, "add", "-A")
	gitRun(t, pull, "commit", "-q", "-m", "a -pull repository")

	cl := newTestClusterForAPI(t)
	repman := newTestRepmanWithCluster(t, cl.Name, cl)
	repman.Conf.WorkingDir = t.TempDir()
	savedClone, savedAny, savedDepth := pullDataClone, pullDataAnyURL, pullDataDepth
	pullDataClone, pullDataAnyURL, pullDataDepth = cloneDataShallow, true, 0
	t.Cleanup(func() { pullDataClone, pullDataAnyURL, pullDataDepth = savedClone, savedAny, savedDepth })

	// no submodule: nothing, as before
	repman.syncPullData(pull)
	if _, err := os.Stat(filepath.Join(repman.Conf.WorkingDir, pullDataDirName)); err == nil {
		t.Fatal("a -pull repository without submodule must not make the data directory")
	}

	gitRun(t, pull, "submodule", "add", "-q", data, "plugins/data/assistant")
	gitRun(t, pull, "commit", "-q", "-m", "link Vigie's data")
	links, err := readPullDataLinks(pull)
	if err != nil || len(links) != 1 || links[0].Name != "assistant" || links[0].Commit != v1 || links[0].URL != data {
		t.Fatalf("links %+v %v", links, err)
	}
	dir := repman.pullDataDir("assistant")
	repman.syncPullData(pull)
	if b, err := os.ReadFile(filepath.Join(dir, "model.gguf")); err != nil || string(b) != "model v1" {
		t.Fatalf("the data: %q %v (%s)", b, err, repman.pullDataError("assistant"))
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		t.Fatal("the clone keeps the files only, never its .git")
	}
	if b, _ := os.ReadFile(dir + ".commit"); strings.TrimSpace(string(b)) != v1 {
		t.Fatalf("the commit held: %q", b)
	}
	// the link unchanged: nothing cloned again (the files left as they are)
	os.WriteFile(filepath.Join(dir, "marker"), []byte("x"), 0o644)
	repman.syncPullData(pull)
	if _, err := os.Stat(filepath.Join(dir, "marker")); err != nil {
		t.Fatal("an unchanged link must not clone again")
	}

	// the data's one version replaced (an orphan commit), the link moved: cloned again, swapped
	gitRun(t, data, "checkout", "-q", "--orphan", "v2")
	os.WriteFile(filepath.Join(data, "model.gguf"), []byte("model v2"), 0o644)
	gitRun(t, data, "add", "-A")
	gitRun(t, data, "commit", "-q", "-m", "v2")
	gitRun(t, data, "branch", "-q", "-M", "v2", "main")
	v2 := gitRun(t, data, "rev-parse", "HEAD")
	gitRun(t, filepath.Join(pull, "plugins", "data", "assistant"), "fetch", "-q", "origin")
	gitRun(t, filepath.Join(pull, "plugins", "data", "assistant"), "checkout", "-q", v2)
	gitRun(t, pull, "add", "plugins/data/assistant")
	gitRun(t, pull, "commit", "-q", "-m", "move the link")
	repman.syncPullData(pull)
	if b, _ := os.ReadFile(filepath.Join(dir, "model.gguf")); string(b) != "model v2" {
		t.Fatalf("the moved link's data: %q (%s)", b, repman.pullDataError("assistant"))
	}
	if _, err := os.Stat(filepath.Join(dir, "marker")); err == nil {
		t.Fatal("the new clone replaces the directory: nothing of the old one stays")
	}
	for _, leftover := range []string{dir + ".new", dir + ".old"} {
		if _, err := os.Stat(leftover); err == nil {
			t.Fatalf("%s left behind", leftover)
		}
	}

	// a link to a commit the data repository's tip is not: refused, the data in place kept
	err = repman.clonePullData(pullDataLink{Name: "assistant", URL: data, Commit: v1})
	if err == nil || !strings.Contains(err.Error(), "links") {
		t.Fatalf("a link to another commit than the tip: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "model.gguf")); string(b) != "model v2" {
		t.Fatalf("the data in place must be kept: %q", b)
	}
}

// TestPullDataEnv: the child keeps the certificate and proxy variables, nothing else of the
// monitor's environment.
func TestPullDataEnv(t *testing.T) {
	t.Setenv("SSL_CERT_FILE", "/etc/ssl/own-ca.pem")
	t.Setenv("REPLICATION_MANAGER_SOME_SECRET", "s3cr3t")
	env := strings.Join(pullDataEnv(), "\n")
	if !strings.Contains(env, "SSL_CERT_FILE=/etc/ssl/own-ca.pem") || strings.Contains(env, "s3cr3t") || !strings.Contains(env, "PATH=") {
		t.Fatalf("%s", env)
	}
}

// TestLimitedBuffer: the child's error output is kept to its bound, the rest dropped, never an error.
func TestLimitedBuffer(t *testing.T) {
	var b bytes.Buffer
	lb := &limitedBuffer{buf: &b, max: 8}
	if n, err := lb.Write([]byte("0123456789")); n != 10 || err != nil {
		t.Fatalf("%d %v", n, err)
	}
	lb.Write([]byte("abc"))
	if b.String() != "01234567" {
		t.Fatalf("%q", b.String())
	}
}
