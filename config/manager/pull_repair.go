// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integration of all the source code.

package manager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport"
	git_https "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/signal18/replication-manager/config"
)

// The read-only delivery repository (the -pull repository) is repaired by the instance itself, on
// the active and on the standby alike: replication-manager never writes to it, so the remote is
// always right and the local clone can always be brought back on it. One classifier decides what a
// failed pull means (doc/implementation/config/CONFIG_SYNC.md, "The -pull repository repairs
// itself"):
//   - the network or the git server fails (5xx, timeout, refused): the clone is kept, tried again
//     later (the caller spaces the tries);
//   - the token is refused: the clone is kept, the caller asks for the token renewal;
//   - the repository is not found: the clone is kept, reported;
//   - anything else is the local clone (the remote history rewritten, a non-fast-forward, a
//     corrupt or missing .git): fetch and hard reset to the remote, and when that fails too a
//     fresh clone made aside then swapped in, so a failed clone never leaves the directory without
//     its repository.

// PullFailure is the class of a failed pull of the -pull repository.
type PullFailure int

const (
	PullFailureNone      PullFailure = iota // pulled
	PullFailureTransient                    // the network or the git server: keep the clone, retry later
	PullFailureAuth                         // the token is refused: keep the clone, renew the token
	PullFailureNotFound                     // the repository is not found: keep the clone, report
	PullFailureLocal                        // the local clone: reset to the remote, else reclone aside
)

// pullNetworkTimeout bounds each network step of the repair (fetch, clone), as gitNetworkTimeout
// bounds the pull.
const pullNetworkTimeout = 120 * time.Second

// PullSyncError is a pull that the repair could not finish: its class decides the state (a
// transient class is a warning, GWARN003; any other an error, GERR003) and the caller's next step.
type PullSyncError struct {
	Class  PullFailure
	Reason string
	Err    error
}

func (e *PullSyncError) Error() string { return e.Reason + ": " + e.Err.Error() }
func (e *PullSyncError) Unwrap() error { return e.Err }

// PullRepair says what SyncPullRepo had to do to bring the clone on the remote.
type PullRepair string

const (
	PullRepairNone    PullRepair = ""        // a plain pull
	PullRepairReset   PullRepair = "reset"   // fetch + hard reset to the remote (rewritten history)
	PullRepairReclone PullRepair = "reclone" // a fresh clone made aside then swapped in
)

// gitServerStatus returns the HTTP status of a git server answer that is not a success, 0 when err
// is no such answer (go-git returns 401, 403 and 404 as transport errors, the others as *http.Err).
func gitServerStatus(err error) int {
	var he *git_https.Err
	if errors.As(err, &he) && he.Response != nil {
		return he.Response.StatusCode
	}
	// go-git wraps *http.Err in a plumbing.UnexpectedError that does not unwrap: read its text
	if m := gitStatusCodeRe.FindStringSubmatch(err.Error()); m != nil {
		if s, cerr := strconv.Atoi(m[1]); cerr == nil {
			return s
		}
	}
	return 0
}

var gitStatusCodeRe = regexp.MustCompile(`status code: (\d{3})`)

// gitNetworkSubstrings: the network failures go-git returns as plain text.
var gitNetworkSubstrings = []string{
	"connection reset",
	"connection refused",
	"connection timed out",
	"timeout",
	"deadline exceeded",
	"temporary",
	"tls handshake timeout",
	"network is unreachable",
	"no route to host",
	"no such host",
	"server misbehaving",
}

// gitNetworkFailure says err is the network or the git server failing (a 5xx, a 429, a timeout, a
// refused connection), with its reason: nothing local to repair, the same operation works later.
func gitNetworkFailure(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	if s := gitServerStatus(err); s >= http.StatusInternalServerError || s == http.StatusTooManyRequests {
		return fmt.Sprintf("git server error %d", s), true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", true
	}
	// a network operation only: a syscall.Errno also implements net.Error (a full disk is no network)
	var oe *net.OpError
	var de *net.DNSError
	if errors.As(err, &oe) || errors.As(err, &de) {
		return "network error", true
	}
	msg := strings.ToLower(err.Error())
	for _, sub := range gitNetworkSubstrings {
		if strings.Contains(msg, sub) {
			return sub, true
		}
	}
	return "", false
}

// isGitAuthRefused says the git server refused the credentials (401, 403).
func isGitAuthRefused(err error) bool {
	if errors.Is(err, transport.ErrAuthenticationRequired) || errors.Is(err, transport.ErrAuthorizationFailed) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "authentication required") || strings.Contains(msg, "authorization failed") || strings.Contains(msg, "unauthorized")
}

// ClassifyPullFailure is the one classifier of a failed pull of the -pull repository.
func ClassifyPullFailure(err error) PullFailure {
	switch {
	case err == nil, errors.Is(err, git.NoErrAlreadyUpToDate):
		return PullFailureNone
	case isGitAuthRefused(err):
		return PullFailureAuth
	case errors.Is(err, transport.ErrRepositoryNotFound):
		return PullFailureNotFound
	case errors.Is(err, transport.ErrEmptyRemoteRepository):
		return PullFailureTransient // nothing delivered yet: tried again later
	}
	if _, ok := gitNetworkFailure(err); ok {
		return PullFailureTransient
	}
	return PullFailureLocal
}

// pullSyncError wraps a failure the repair cannot fix here with its class and reason.
func pullSyncError(class PullFailure, step string, err error) *PullSyncError {
	var reason string
	switch class {
	case PullFailureTransient:
		reason = "the git server or the network failed (" + step + "), the local repository is kept and the pull tried again later"
	case PullFailureAuth:
		reason = "the git server refused the pull token (" + step + "): its renewal is asked, then a registration again through Cloud18 if it is refused"
	case PullFailureNotFound:
		reason = "the pull repository is not found on the git server (" + step + ")"
	default:
		reason = "the local pull repository could not be repaired (" + step + ")"
	}
	return &PullSyncError{Class: class, Reason: reason, Err: err}
}

// SyncPullRepo brings the read-only clone at dir on the remote url: a pull, and when the pull fails
// on the local clone, a reset to the remote, then a fresh clone made aside and swapped in. It
// returns what it had to repair, or a *PullSyncError the caller turns into a state and its next
// step (retry later, token renewal). The clone is never removed before its replacement exists.
func (cm *ConfigManager) SyncPullRepo(conf *config.Config, url, user, tok, dir string) (PullRepair, error) {
	auth := &git_https.BasicAuth{Username: user, Password: tok}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		// no clone yet (first pull), or lost: cloned aside, never into a directory half filled
		if err := cm.reclonePullAside(url, auth, dir); err != nil {
			return PullRepairNone, pullSyncError(ClassifyPullFailure(err), "clone", err)
		}
		return PullRepairReclone, nil
	}

	err := conf.PullConfigFromGit(user, tok, dir)
	class := ClassifyPullFailure(err)
	if class != PullFailureLocal {
		if class == PullFailureNone {
			return PullRepairNone, nil
		}
		return PullRepairNone, pullSyncError(class, "pull", err)
	}

	cm.logger.Warnf("none", config.ConstLogModGit, "[Git] Pull of %s refused on the local repository (%v): resetting to the remote", url, err)
	resetErr := cm.resetPullToRemote(url, auth, dir)
	if resetErr == nil {
		return PullRepairReset, nil
	}
	if c := ClassifyPullFailure(resetErr); c == PullFailureTransient || c == PullFailureAuth || c == PullFailureNotFound {
		return PullRepairNone, pullSyncError(c, "fetch", resetErr)
	}

	cm.logger.Warnf("none", config.ConstLogModGit, "[Git] Reset of the pull repository failed (%v): cloning it aside, then swapping it in", resetErr)
	if err := cm.reclonePullAside(url, auth, dir); err != nil {
		return PullRepairNone, pullSyncError(ClassifyPullFailure(err), "reset: "+resetErr.Error()+"; clone", err)
	}
	return PullRepairReclone, nil
}

// resetPullToRemote opens the clone and resets it to the remote (config.ForcePullFromRepo).
//
// An index replication-manager may not open (written by another user: a git command run as root
// in the clone rewrites .git/index as root, and every pull and reset of the replication-manager
// user then fails on it) is removed and the reset made again: the index is derived data, rebuilt
// from the remote's tree by the reset, and the directory that holds it is the instance's own. A
// whole reclone is kept for what the index does not explain.
func (cm *ConfigManager) resetPullToRemote(url string, auth *git_https.BasicAuth, dir string) error {
	err := cm.resetPullOnce(url, auth, dir)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	index := filepath.Join(dir, ".git", "index")
	if rmErr := os.Remove(index); rmErr != nil {
		return fmt.Errorf("%w (the index cannot be removed either: %v)", err, rmErr)
	}
	cm.logger.Warnf("none", config.ConstLogModGit, "[Git] The index of the pull repository was not accessible (%v, another user wrote it): removed, the reset rebuilds it", err)
	return cm.resetPullOnce(url, auth, dir)
}

func (cm *ConfigManager) resetPullOnce(url string, auth *git_https.BasicAuth, dir string) error {
	r, err := git.PlainOpen(dir)
	if err != nil {
		return fmt.Errorf("cannot open the local repository: %w", err)
	}
	return config.ForcePullFromRepo(r, url, auth)
}

// pullCloneDirPrefix names the side clones of the -pull repository under <working dir>/.tmp (the
// directory RefreshGitMetadata clones aside into, ignored by the config repository).
const pullCloneDirPrefix = "repman-pull-clone-"

// reclonePullAside clones url (shallow, no checkout, no submodule) into a side directory next to
// dir, swaps its .git into dir (swapGitMetadata: the old one is kept until the new one is in
// place) and checks out the remote head over the working tree. Files the repository does not
// track stay. A failed clone leaves dir as it was.
func (cm *ConfigManager) reclonePullAside(url string, auth *git_https.BasicAuth, dir string) error {
	tmpBase := filepath.Join(filepath.Dir(filepath.Clean(dir)), ".tmp")
	if err := os.MkdirAll(tmpBase, 0o755); err != nil {
		return fmt.Errorf("cannot create the side clone base %s: %w", tmpBase, err)
	}
	// a side clone left by a crash is removed: never more than one on disk
	if stale, _ := filepath.Glob(filepath.Join(tmpBase, pullCloneDirPrefix+"*")); len(stale) > 0 {
		for _, d := range stale {
			os.RemoveAll(d)
		}
	}
	tmp, err := os.MkdirTemp(tmpBase, pullCloneDirPrefix+"*")
	if err != nil {
		return fmt.Errorf("cannot create the side clone directory: %w", err)
	}
	defer os.RemoveAll(tmp)

	ctx, cancel := context.WithTimeout(context.Background(), pullNetworkTimeout)
	defer cancel()
	// no submodule inline: the plugin data the -pull repository links are fetched apart
	// (server/server_pull_data.go)
	if _, err := git.PlainCloneContext(ctx, tmp, false, &git.CloneOptions{
		URL:               url,
		Auth:              auth,
		Depth:             1,
		NoCheckout:        true,
		RecurseSubmodules: git.NoRecurseSubmodules,
	}); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("cannot create %s: %w", dir, err)
	}
	if err := cm.swapGitMetadata(dir, filepath.Join(tmp, ".git")); err != nil {
		return err
	}
	r, err := git.PlainOpen(dir)
	if err != nil {
		return fmt.Errorf("cannot open the swapped repository: %w", err)
	}
	head, err := r.Head()
	if err != nil {
		return fmt.Errorf("cannot read the cloned head: %w", err)
	}
	w, err := r.Worktree()
	if err != nil {
		return fmt.Errorf("cannot open the working tree: %w", err)
	}
	if err := config.ResetTrackedFiles(r, w, head.Hash()); err != nil {
		return fmt.Errorf("cannot check out %s: %w", head.Hash(), err)
	}
	return nil
}
