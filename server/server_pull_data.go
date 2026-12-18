// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

// Plugin data linked by the -pull repository (doc/implementation/cluster/ASSISTANT_PLUGIN.md): a
// submodule under plugins/data/ of the -pull repository points to a public git repository that
// holds one version of a plugin's data (Vigie's: its model and its index). The -pull clone never
// fetches it (no submodule recursion: hundreds of MB would hold the pull and its timeout); after
// each pull, this code reads the submodules' links (URL, commit) and, when one moved, clones that
// repository apart: depth 1, in a child process at the lowest priority (go-git holds a large
// object in memory: never the monitor's), bounded in time, into a new directory swapped in only
// once complete, its .git removed (one copy of the files on disk). The other -pull deliveries never
// wait for it. A -pull repository without submodule: nothing happens, as before.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/signal18/replication-manager/cluster/assistantplugin"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
)

// The bounds of a data clone (F2, F3).
const (
	// pullDataDirName: under the datadir, one directory per linked data repository (its submodule
	// path's last element: assistant), with <name>.commit the commit it holds.
	pullDataDirName = ".pull-data"
	// pullDataSubmodulePrefix: only the submodules there are plugin data.
	pullDataSubmodulePrefix = "plugins/data/"
	// pullDataTimeout bounds one clone; pullDataRetry is the wait after a failure.
	pullDataTimeout = 15 * time.Minute
	pullDataRetry   = 10 * time.Minute
	// pullDataMinFree: the free space a clone needs at least (the new copy beside the old one,
	// and the pack the clone writes before its .git is removed).
	pullDataMinFree = 1536 << 20
	// pullDataStderrMax bounds what is kept of the child's error output.
	pullDataStderrMax = 4 << 10
)

// pullDataCloneCommand is the hidden command of the child that clones (server_pull_data_cmd.go).
const pullDataCloneCommand = "pull-data-clone"

// pullDataState is the instance's plugin data sync: one at a time, its last failures.
type pullDataState struct {
	busy    atomic.Bool
	mu      sync.Mutex
	failed  map[string]time.Time // data name -> last failure, for the retry wait
	lastErr map[string]string    // data name -> why its last clone failed
}

// pullDataLink is a data submodule of the -pull repository.
type pullDataLink struct {
	Name   string // the data's name: its path's last element (assistant)
	URL    string
	Commit string // the commit the -pull repository links (the gitlink)
}

// pullDataDir is where the data of that name is, cloned.
func (repman *ReplicationManager) pullDataDir(name string) string {
	return filepath.Join(repman.Conf.WorkingDir, pullDataDirName, name)
}

// readPullDataLinks reads the data submodules of the -pull clone: their URL from .gitmodules and
// the commit the -pull repository's tree links. None: nil.
func readPullDataLinks(pullDir string) ([]pullDataLink, error) {
	if _, err := os.Stat(filepath.Join(pullDir, ".gitmodules")); err != nil {
		return nil, nil
	}
	repo, err := git.PlainOpen(pullDir)
	if err != nil {
		return nil, err
	}
	w, err := repo.Worktree()
	if err != nil {
		return nil, err
	}
	subs, err := w.Submodules()
	if err != nil {
		return nil, err
	}
	var links []pullDataLink
	for _, sub := range subs {
		c := sub.Config()
		if !strings.HasPrefix(c.Path, pullDataSubmodulePrefix) {
			continue
		}
		st, err := sub.Status()
		if err != nil {
			return nil, fmt.Errorf("submodule %s: %w", c.Path, err)
		}
		name := filepath.Base(c.Path)
		if name == "" || name == "." || strings.HasPrefix(name, ".") || st.Expected.IsZero() {
			continue
		}
		links = append(links, pullDataLink{Name: name, URL: c.URL, Commit: st.Expected.String()})
	}
	return links, nil
}

// startPullDataSync runs, after a pull, the clone of the data whose link moved: in its own
// goroutine, one at a time; the pull and the other deliveries never wait for it.
func (repman *ReplicationManager) startPullDataSync(pullDir string) {
	if !repman.pullData.busy.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer repman.pullData.busy.Store(false)
		repman.syncPullData(pullDir)
	}()
}

// syncPullData clones each data repository whose linked commit is not the one held.
func (repman *ReplicationManager) syncPullData(pullDir string) {
	links, err := readPullDataLinks(pullDir)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlWarn, "Plugin data links of the -pull repository not read: %v", err)
		return
	}
	for _, l := range links {
		if held, _ := os.ReadFile(repman.pullDataDir(l.Name) + ".commit"); strings.TrimSpace(string(held)) == l.Commit {
			if _, err := os.Stat(repman.pullDataDir(l.Name)); err == nil {
				continue
			}
		}
		repman.pullData.mu.Lock()
		last := repman.pullData.failed[l.Name]
		repman.pullData.mu.Unlock()
		if time.Since(last) < pullDataRetry {
			continue
		}
		start := time.Now()
		err := repman.clonePullData(l)
		repman.pullData.mu.Lock()
		if repman.pullData.failed == nil {
			repman.pullData.failed, repman.pullData.lastErr = map[string]time.Time{}, map[string]string{}
		}
		if err != nil {
			repman.pullData.failed[l.Name], repman.pullData.lastErr[l.Name] = time.Now(), err.Error()
		} else {
			delete(repman.pullData.failed, l.Name)
			delete(repman.pullData.lastErr, l.Name)
		}
		repman.pullData.mu.Unlock()
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlWarn, "Plugin data %s (%s at %.12s) not delivered: %v", l.Name, l.URL, l.Commit, err)
			continue
		}
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlInfo, "Plugin data %s delivered: %s at %.12s in %s", l.Name, l.URL, l.Commit, time.Since(start).Round(time.Second))
		if l.Name == assistantwire.DataDirName {
			repman.assistantSettingsChanged() // the plugin loads the new files at its next start
		}
	}
}

// pullDataError is why the data of that name was not delivered, "" when nothing failed.
func (repman *ReplicationManager) pullDataError(name string) string {
	repman.pullData.mu.Lock()
	defer repman.pullData.mu.Unlock()
	return repman.pullData.lastErr[name]
}

// clonePullData clones one data repository at its linked commit into a new directory, then swaps
// it in: the old copy stays in place until the new one is complete.
func (repman *ReplicationManager) clonePullData(l pullDataLink) error {
	if !strings.HasPrefix(l.URL, "https://") && !pullDataAnyURL {
		return fmt.Errorf("the link %s is not an https URL", l.URL)
	}
	dir := repman.pullDataDir(l.Name)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	need := uint64(pullDataMinFree) + 2*uint64(dirBytes(dir))
	if err := misc.CheckDiskSpace(filepath.Dir(dir), need); err != nil {
		return fmt.Errorf("not enough free space for the clone: %w", err)
	}
	tmp := dir + ".new"
	_ = os.RemoveAll(tmp)
	ctx, cancel := context.WithTimeout(context.Background(), pullDataTimeout)
	defer cancel()
	if err := pullDataClone(ctx, l.URL, l.Commit, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	old := dir + ".old"
	_ = os.RemoveAll(old)
	if _, err := os.Stat(dir); err == nil {
		if err := os.Rename(dir, old); err != nil {
			_ = os.RemoveAll(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, dir); err != nil {
		_ = os.Rename(old, dir)
		_ = os.RemoveAll(tmp)
		return err
	}
	_ = os.RemoveAll(old)
	commitFile := dir + ".commit"
	if err := os.WriteFile(commitFile+".part", []byte(l.Commit+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(commitFile+".part", commitFile)
}

// pullDataAnyURL lets the tests clone a local repository (only https in a running instance), and
// pullDataDepth is 1 but there (go-git serves no shallow clone of a local repository).
var (
	pullDataAnyURL = false
	pullDataDepth  = 1
)

// pullDataClone clones in a child process (pullDataCloneCommand) bounded by ctx; the tests clone in
// process.
var pullDataClone = func(ctx context.Context, url, commit, dir string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, pullDataCloneCommand, "--url", url, "--commit", commit, "--dir", dir) // #nosec G204 -- this binary, a link of its own -pull repository
	cmd.Env = pullDataEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: pullDataStderrMax}
	if err := assistantplugin.StartLowest(cmd); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("the clone %s: %s", assistantplugin.ExitDescription(err), strings.TrimSpace(stderr.String()))
		}
		return nil
	case <-ctx.Done():
		assistantplugin.KillGroup(cmd)
		<-done
		return fmt.Errorf("the clone took more than %s: stopped", pullDataTimeout)
	}
}

// pullDataEnvKeep are the variables of the monitor's environment the child keeps: the certificate
// authorities Go's TLS reads (an instance behind its own CA clones as its -pull pull does) and the
// proxy variables, nothing else (no setting given by the environment, no secret).
var pullDataEnvKeep = []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy"}

// pullDataEnv is the child's environment.
func pullDataEnv() []string {
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + os.TempDir()}
	for _, k := range pullDataEnvKeep {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// cloneDataShallow is what the child does: a clone of depth 1 of the repository's default branch,
// refused when its commit is not the linked one (the back office moves the links after it replaced
// the repository's one version), then its .git removed: the files only.
func cloneDataShallow(ctx context.Context, url, commit, dir string) error {
	repo, err := git.PlainCloneContext(ctx, dir, false, &git.CloneOptions{
		URL:               url,
		Depth:             pullDataDepth,
		SingleBranch:      true,
		Tags:              git.NoTags,
		RecurseSubmodules: git.NoRecurseSubmodules,
	})
	if err != nil {
		return err
	}
	head, err := repo.Head()
	if err != nil {
		return err
	}
	if commit != "" && head.Hash() != plumbing.NewHash(commit) {
		return fmt.Errorf("the data repository is at %.12s, the -pull repository links %.12s: the link moves with the next delivery", head.Hash().String(), commit)
	}
	return os.RemoveAll(filepath.Join(dir, ".git"))
}

// dirBytes is the size of the files under dir, 0 when it does not exist.
func dirBytes(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, e := d.Info(); e == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// limitedBuffer keeps the first max bytes written to it.
type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

// errPullDataCommand: the child command was started without its arguments.
var errPullDataCommand = errors.New(pullDataCloneCommand + " needs --url and --dir")
