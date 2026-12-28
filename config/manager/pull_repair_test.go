package manager

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	gogitcfg "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	git_obj "github.com/go-git/go-git/v5/plumbing/object"
	"github.com/signal18/replication-manager/config"
	"github.com/sirupsen/logrus"
)

// pullRemote is a local git repository standing for the -pull repository on the git server.
type pullRemote struct {
	t    *testing.T
	dir  string
	repo *git.Repository
}

func newPullRemote(t *testing.T) *pullRemote {
	t.Helper()
	dir := t.TempDir()
	r, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("init remote: %v", err)
	}
	p := &pullRemote{t: t, dir: dir, repo: r}
	p.commit("cloud18.toml", "v1")
	return p
}

var testSig = &git_obj.Signature{Name: "test", Email: "test@example.invalid", When: time.Unix(1700000000, 0)}

// commit writes name=content in the remote and commits it on master.
func (p *pullRemote) commit(name, content string) plumbing.Hash {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.dir, name), []byte(content), 0o644); err != nil {
		p.t.Fatal(err)
	}
	w, _ := p.repo.Worktree()
	if _, err := w.Add(name); err != nil {
		p.t.Fatal(err)
	}
	h, err := w.Commit("update "+name, &git.CommitOptions{Author: testSig})
	if err != nil {
		p.t.Fatal(err)
	}
	return h
}

// rewrite replaces the remote history by one orphan commit holding name=content, as a force push
// of a history-less -pull repository does.
func (p *pullRemote) rewrite(name, content string) {
	p.t.Helper()
	h := p.commit(name, content)
	c, err := p.repo.CommitObject(h)
	if err != nil {
		p.t.Fatal(err)
	}
	orphan := &git_obj.Commit{Author: *testSig, Committer: *testSig, Message: "orphan", TreeHash: c.TreeHash}
	obj := p.repo.Storer.NewEncodedObject()
	if err := orphan.Encode(obj); err != nil {
		p.t.Fatal(err)
	}
	oh, err := p.repo.Storer.SetEncodedObject(obj)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("master"), oh)); err != nil {
		p.t.Fatal(err)
	}
}

func newPullTestManager(t *testing.T) (*ConfigManager, *config.Config) {
	t.Helper()
	conf := &config.Config{LogGit: true, LogGitLevel: config.NumLvlWarn}
	cm := NewConfigManager(config.NewLogrusWrapper(conf, logrus.New()))
	t.Cleanup(cm.Stop)
	return cm, conf
}

// pullDirFor is <working dir>/.pull, as the server lays it out.
func pullDirFor(t *testing.T) string {
	return filepath.Join(t.TempDir(), ".pull")
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// markGit puts a marker inside .git: it survives a pull or a reset, never a reclone.
func markGit(t *testing.T, pullDir string) string {
	t.Helper()
	m := filepath.Join(pullDir, ".git", "repman-test-marker")
	if err := os.WriteFile(m, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return m
}

func setOrigin(t *testing.T, pullDir, url string) {
	t.Helper()
	r, err := git.PlainOpen(pullDir)
	if err != nil {
		t.Fatal(err)
	}
	r.DeleteRemote("origin")
	if _, err := r.CreateRemote(&gogitcfg.RemoteConfig{Name: "origin", URLs: []string{url}}); err != nil {
		t.Fatal(err)
	}
}

func TestSyncPullRepoFirstCloneThenPull(t *testing.T) {
	remote := newPullRemote(t)
	cm, conf := newPullTestManager(t)
	pullDir := pullDirFor(t)

	repair, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir)
	if err != nil || repair != PullRepairReclone {
		t.Fatalf("first sync: repair=%q err=%v, want a clone", repair, err)
	}
	if got := readFile(t, filepath.Join(pullDir, "cloud18.toml")); got != "v1" {
		t.Fatalf("checked out %q, want v1", got)
	}
	marker := markGit(t, pullDir)

	// nothing new: a plain pull, no repair (the old path recloned on "already up-to-date")
	if repair, err = cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil || repair != PullRepairNone {
		t.Fatalf("up-to-date sync: repair=%q err=%v", repair, err)
	}
	remote.commit("cloud18.toml", "v2")
	if repair, err = cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil || repair != PullRepairNone {
		t.Fatalf("pull: repair=%q err=%v", repair, err)
	}
	if got := readFile(t, filepath.Join(pullDir, "cloud18.toml")); got != "v2" {
		t.Fatalf("pulled %q, want v2", got)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("a plain pull replaced .git: %v", err)
	}
}

func TestSyncPullRepoRewrittenHistoryResetsWithoutReclone(t *testing.T) {
	remote := newPullRemote(t)
	remote.commit("gone.toml", "removed by the rewrite")
	cm, conf := newPullTestManager(t)
	pullDir := pullDirFor(t)
	if _, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil {
		t.Fatal(err)
	}
	w, _ := remote.repo.Worktree()
	if _, err := w.Remove("gone.toml"); err != nil {
		t.Fatal(err)
	}
	marker := markGit(t, pullDir)
	if err := os.WriteFile(filepath.Join(pullDir, "untracked.json"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	remote.rewrite("cloud18.toml", "rewritten")
	repair, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir)
	if err != nil || repair != PullRepairReset {
		t.Fatalf("rewritten history: repair=%q err=%v, want a reset", repair, err)
	}
	if got := readFile(t, filepath.Join(pullDir, "cloud18.toml")); got != "rewritten" {
		t.Fatalf("after reset %q, want rewritten", got)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the reset recloned (.git replaced): %v", err)
	}
	if got := readFile(t, filepath.Join(pullDir, "untracked.json")); got != "keep" {
		t.Fatalf("the reset removed an untracked file")
	}
	if _, err := os.Stat(filepath.Join(pullDir, "gone.toml")); !os.IsNotExist(err) {
		t.Fatalf("a file the remote removed is still there")
	}
	// and the next cycle is a plain pull again
	if repair, err = cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil || repair != PullRepairNone {
		t.Fatalf("after the reset: repair=%q err=%v", repair, err)
	}
}

func TestSyncPullRepoCorruptGitReclonesAsideAndSwaps(t *testing.T) {
	remote := newPullRemote(t)
	cm, conf := newPullTestManager(t)
	pullDir := pullDirFor(t)
	if _, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil {
		t.Fatal(err)
	}
	marker := markGit(t, pullDir)
	// an untracked file of the working tree (applied data) must survive the reclone
	if err := os.WriteFile(filepath.Join(pullDir, "untracked.json"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	// corrupt: the objects are gone and HEAD is garbage
	os.RemoveAll(filepath.Join(pullDir, ".git", "objects"))
	os.WriteFile(filepath.Join(pullDir, ".git", "HEAD"), []byte("garbage\n"), 0o644)
	remote.commit("cloud18.toml", "v2")

	repair, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir)
	if err != nil || repair != PullRepairReclone {
		t.Fatalf("corrupt .git: repair=%q err=%v, want a reclone", repair, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the corrupt .git was not replaced")
	}
	if got := readFile(t, filepath.Join(pullDir, "cloud18.toml")); got != "v2" {
		t.Fatalf("after reclone %q, want v2", got)
	}
	if got := readFile(t, filepath.Join(pullDir, "untracked.json")); got != "keep" {
		t.Fatalf("untracked file lost")
	}
	assertGitOwnedAndWritable(t, pullDir)
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(pullDir), ".tmp", pullCloneDirPrefix+"*")); len(left) != 0 {
		t.Fatalf("side clone left on disk: %v", left)
	}
	remote.commit("cloud18.toml", "v3")
	for i := 0; i < 2; i++ {
		if repair, err = cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil || repair != PullRepairNone {
			t.Fatalf("cycle %d after the reclone: repair=%q err=%v, want a plain pull", i+1, repair, err)
		}
	}
	if got := readFile(t, filepath.Join(pullDir, "cloud18.toml")); got != "v3" {
		t.Fatalf("pull after the reclone %q, want v3", got)
	}
}

func TestSyncPullRepoFailedRecloneKeepsTheDirectory(t *testing.T) {
	remote := newPullRemote(t)
	cm, conf := newPullTestManager(t)
	pullDir := pullDirFor(t)
	if _, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil {
		t.Fatal(err)
	}
	// the reset cannot read HEAD, and the side clone cannot be made (its base is a file)
	os.WriteFile(filepath.Join(pullDir, ".git", "HEAD"), []byte("garbage\n"), 0o644)
	os.RemoveAll(filepath.Join(filepath.Dir(pullDir), ".tmp"))
	if err := os.WriteFile(filepath.Join(filepath.Dir(pullDir), ".tmp"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir)
	var pe *PullSyncError
	if !errors.As(err, &pe) || pe.Class != PullFailureLocal {
		t.Fatalf("want a local (error) failure, got %v", err)
	}
	if st := cm.UpdateGitOperationStatus(gitOperationPull, err); st.Recoverable {
		t.Fatalf("a failed repair must be an error, got %+v", st)
	}
	if _, err := os.Stat(filepath.Join(pullDir, ".git")); err != nil {
		t.Fatalf(".git removed by a failed repair: %v", err)
	}
	if got := readFile(t, filepath.Join(pullDir, "cloud18.toml")); got != "v1" {
		t.Fatalf("working tree changed: %q", got)
	}
}

func TestSyncPullRepoUnreachableKeepsGit(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"502": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"503": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
	} {
		t.Run(name, func(t *testing.T) {
			remote := newPullRemote(t)
			cm, conf := newPullTestManager(t)
			pullDir := pullDirFor(t)
			if _, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil {
				t.Fatal(err)
			}
			marker := markGit(t, pullDir)
			srv := httptest.NewServer(handler)
			defer srv.Close()
			setOrigin(t, pullDir, srv.URL+"/x.git")

			_, err := cm.SyncPullRepo(conf, srv.URL+"/x.git", "u", "tok", pullDir)
			var pe *PullSyncError
			if !errors.As(err, &pe) || pe.Class != PullFailureTransient {
				t.Fatalf("want a transient failure, got %v", err)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf(".git not kept: %v", err)
			}
			if st := cm.UpdateGitOperationStatus(gitOperationPull, err); !st.Recoverable {
				t.Fatalf("a %s must be a warning (recoverable), got %+v", name, st)
			}
		})
	}
	t.Run("connection refused", func(t *testing.T) {
		remote := newPullRemote(t)
		cm, conf := newPullTestManager(t)
		pullDir := pullDirFor(t)
		if _, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil {
			t.Fatal(err)
		}
		marker := markGit(t, pullDir)
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL + "/x.git"
		srv.Close() // nothing listens any more
		setOrigin(t, pullDir, url)
		_, err := cm.SyncPullRepo(conf, url, "u", "tok", pullDir)
		var pe *PullSyncError
		if !errors.As(err, &pe) || pe.Class != PullFailureTransient {
			t.Fatalf("want a transient failure, got %v", err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf(".git not kept: %v", err)
		}
	})
}

func TestSyncPullRepoAuthRefusedKeepsGitAndIsAnError(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		remote := newPullRemote(t)
		cm, conf := newPullTestManager(t)
		pullDir := pullDirFor(t)
		if _, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil {
			t.Fatal(err)
		}
		marker := markGit(t, pullDir)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
		setOrigin(t, pullDir, srv.URL+"/x.git")
		_, err := cm.SyncPullRepo(conf, srv.URL+"/x.git", "u", "tok", pullDir)
		srv.Close()
		var pe *PullSyncError
		if !errors.As(err, &pe) || pe.Class != PullFailureAuth {
			t.Fatalf("%d: want an auth failure, got %v", code, err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("%d: .git not kept: %v", code, err)
		}
		if st := cm.UpdateGitOperationStatus(gitOperationPull, err); st.Recoverable {
			t.Fatalf("%d: a refused token must be an error, got %+v", code, st)
		}
	}
}

func TestClassifyPullFailure(t *testing.T) {
	cases := map[error]PullFailure{
		nil:                                        PullFailureNone,
		git.NoErrAlreadyUpToDate:                   PullFailureNone,
		git.ErrNonFastForwardUpdate:                PullFailureLocal,
		plumbing.ErrObjectNotFound:                 PullFailureLocal,
		errors.New("context deadline exceeded"):    PullFailureTransient,
		errors.New("dial tcp: connection refused"): PullFailureTransient,
	}
	for err, want := range cases {
		if got := ClassifyPullFailure(err); got != want {
			t.Errorf("%v: got %d, want %d", err, got, want)
		}
	}
}

// assertGitOwnedAndWritable: every file and directory of the swapped .git, the index included,
// belongs to the process and is readable and writable by it, so the next pull never fails on it.
func assertGitOwnedAndWritable(t *testing.T, pullDir string) {
	t.Helper()
	gitDir := filepath.Join(pullDir, ".git")
	if _, err := os.Stat(filepath.Join(gitDir, "index")); err != nil {
		t.Fatalf("no index after the repair: %v", err)
	}
	uid := uint32(os.Getuid())
	err := filepath.WalkDir(gitDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != uid {
			t.Errorf("%s belongs to uid %d, not the process (%d)", path, st.Uid, uid)
		}
		want := os.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		} else if strings.Contains(path, string(filepath.Separator)+"objects"+string(filepath.Separator)) {
			want = 0o400 // packs and loose objects are read-only by design, as git writes them
		}
		if info.Mode().Perm()&want != want {
			t.Errorf("%s mode %v: the process cannot use it", path, info.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// An index the process cannot open (another user rewrote it, e.g. a git command run as root in the
// clone) is removed and rebuilt by the reset: no reclone, and the next pull is a plain one.
func TestSyncPullRepoInaccessibleIndexResetsWithoutReclone(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root opens any file: the refused index cannot be simulated")
	}
	remote := newPullRemote(t)
	cm, conf := newPullTestManager(t)
	pullDir := pullDirFor(t)
	if _, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil {
		t.Fatal(err)
	}
	marker := markGit(t, pullDir)
	index := filepath.Join(pullDir, ".git", "index")
	if err := os.Chmod(index, 0); err != nil {
		t.Fatal(err)
	}
	remote.commit("cloud18.toml", "v2")

	repair, err := cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir)
	if err != nil || repair != PullRepairReset {
		t.Fatalf("refused index: repair=%q err=%v, want a reset", repair, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the refused index made a reclone: %v", err)
	}
	if got := readFile(t, filepath.Join(pullDir, "cloud18.toml")); got != "v2" {
		t.Fatalf("after the reset %q, want v2", got)
	}
	assertGitOwnedAndWritable(t, pullDir)
	for i := 0; i < 2; i++ {
		if repair, err = cm.SyncPullRepo(conf, remote.dir, "u", "tok", pullDir); err != nil || repair != PullRepairNone {
			t.Fatalf("cycle %d after the repair: repair=%q err=%v, want a plain pull", i+1, repair, err)
		}
	}
}
