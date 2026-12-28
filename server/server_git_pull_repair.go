// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integration of all the source code.

package server

import (
	"errors"
	"sync"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/manager"
)

// pullRetryMaxCycles caps the spacing of the -pull tries after a failure, in pull cycles (the pull
// runs every 60 monitoring loops): 1, 2, 4, then every 8 cycles while it keeps failing. No new
// setting: the spacing follows the existing pull cadence.
const pullRetryMaxCycles = 8

// pullRetry spaces the -pull tries after a failure: a git server down, or a token refused, is not
// asked every cycle by every instance. A success resets it.
type pullRetry struct {
	mu       sync.Mutex
	failures int // failures in a row
	skip     int // cycles still skipped before the next try
}

// due says whether this cycle tries the pull; a skipped cycle counts down.
func (p *pullRetry) due() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.skip > 0 {
		p.skip--
		return false
	}
	return true
}

// failed records a failure and returns the cycles until the next try.
func (p *pullRetry) failed() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failures++
	next := pullRetryMaxCycles
	if p.failures <= 3 {
		next = 1 << (p.failures - 1)
	}
	p.skip = next - 1
	return next
}

// succeeded resets the spacing.
func (p *pullRetry) succeeded() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failures, p.skip = 0, 0
}

// pullTokenRenewal asks the renewal of the instance's git tokens when the git server refuses the
// pull token: the same forced renewal as a refused push (rotateCloud18GitTokens), and the
// registration again through the Cloud18 realm when GitLab refuses the renewal too. It runs on the
// standby as on the active: the standby never pushes, its pull is the only place it learns that its
// token is gone. Each instance of a pair has its own tokens (named after its arbitration unique id),
// so a standby's renewal never revokes the active's. A variable for the tests.
var pullTokenRenewal = func(repman *ReplicationManager, conf *config.Config) {
	go repman.rotateCloud18GitTokens(conf, true)
}

// syncPullRepo pulls the -pull repository into pullDir and repairs it when the pull fails
// (manager.SyncPullRepo), then spaces the next tries after a failure and asks the token renewal
// when the token is refused. The error goes to the pull status (GWARN003 when transient, GERR003
// otherwise).
func (repman *ReplicationManager) syncPullRepo(pullDir string) error {
	conf := repman.Conf
	repair, err := repman.ConfigManager.SyncPullRepo(conf, conf.GitUrlPull, conf.GitUsername, conf.GitPullToken(), pullDir)
	if err == nil {
		repman.cloud18PullRetry.succeeded()
		if repair != manager.PullRepairNone {
			repman.LogModulePrintf(conf.Verbose, config.ConstLogModGit, config.LvlWarn, "Cloud18 pull repository repaired by itself (%s): back on the remote", repair)
		}
		return nil
	}
	next := repman.cloud18PullRetry.failed()
	level := config.LvlErr
	var pe *manager.PullSyncError
	if errors.As(err, &pe) {
		if pe.Class == manager.PullFailureTransient {
			level = config.LvlWarn
		}
		if pe.Class == manager.PullFailureAuth && conf.Cloud18 {
			pullTokenRenewal(repman, conf)
		}
	}
	repman.LogModulePrintf(conf.Verbose, config.ConstLogModGit, level, "Error pulling cloud18 git config (next try in %d pull cycle(s)): %v", next, err)
	return err
}
