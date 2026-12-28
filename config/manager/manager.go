package manager

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-git/go-git/v5"
	gogitcfg "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	git_obj "github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	git_https "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/githelper"
	"github.com/sirupsen/logrus"
)

type ClusterConfig interface {
	GetName() string
	Save()               // event: marks needs-save, no I/O
	SaveCallBack() error // the actual persist, run by the config-sync gate
}

type ConfigGitTask struct {
	TaskType    string
	conf        *config.Config
	clusterList []string
	WaitGroup   *sync.WaitGroup // Pointer to sync.WaitGroup for additional waiting
}

type GitAddTask struct {
	Cluster   string
	Filename  string
	W         *git.Worktree
	WaitGroup *sync.WaitGroup
}

// Push Manager
type GitManager struct {
	logger        *config.LogrusWrapper
	IsPushing     bool             // Flag to indicate if a push is in progress
	isStopping    bool             // Flag to indicate if the push manager is stopping
	tasks         []*ConfigGitTask // Slice of tasks for the push queue
	mutex         *sync.Mutex      // Mutex for safe access to tasks
	cond          *sync.Cond       // Condition variable for waiting and notifying tasks
	stopCh        chan struct{}    // Stop channel to signal the goroutine to stop
	PullCh        chan struct{}    // Signal to start pull
	DonePullCh    chan struct{}    // Signal pull completion
	pullResultMu  *sync.Mutex
	pullResultErr error
	CommitManager *CommitManager // Commit manager
}

type GitOperationHealth struct {
	HasFailure  bool
	Recoverable bool
	Reason      string
	Details     string
}

const (
	gitOperationPush = "push"
	gitOperationPull = "pull"
)

type GitHealthSnapshot struct {
	Push GitOperationHealth
	Pull GitOperationHealth
}

func NewGitManager(logger *config.LogrusWrapper) *GitManager {
	return &GitManager{
		logger:        logger,
		tasks:         []*ConfigGitTask{},
		mutex:         &sync.Mutex{},
		stopCh:        make(chan struct{}), // Initialize stop channel for the push manager
		PullCh:        make(chan struct{}),
		DonePullCh:    make(chan struct{}),
		pullResultMu:  &sync.Mutex{},
		CommitManager: NewCommitManager(1, 10, logger),
	}
}

// SetSyncStampHook registers a callback fired after each SUCCESSFUL git push/pull
// (op = "push"|"pull") with the completion time, so the server can surface last-sync
// freshness (the "Config pulled ← / Config saved →" pill) from where the sync really
// happens. Set once before pushes begin.
func (cm *ConfigManager) SetSyncStampHook(fn func(op string, at time.Time)) {
	cm.syncStampHook = fn
}

// fireSyncStamp invokes the sync-stamp hook (if registered) for a successful op.
func (cm *ConfigManager) fireSyncStamp(op string) {
	if cm.syncStampHook != nil {
		cm.syncStampHook(op, time.Now())
	}
}

func (gm *GitManager) SetPullResult(err error) {
	gm.pullResultMu.Lock()
	defer gm.pullResultMu.Unlock()
	gm.pullResultErr = err
}

func (gm *GitManager) ConsumePullResult() error {
	gm.pullResultMu.Lock()
	defer gm.pullResultMu.Unlock()
	err := gm.pullResultErr
	gm.pullResultErr = nil
	return err
}

func (gm *GitManager) SplitTaskQueue() (*ConfigGitTask, []*ConfigGitTask, []*ConfigGitTask) {
	// Split the tasks into two queues
	// One for pull and one for push
	pullTasks := []*ConfigGitTask{}
	pushTasks := []*ConfigGitTask{}
	currentTask := gm.tasks[0]

	for _, task := range gm.tasks[1:] {
		if task.TaskType == "pull" {
			pullTasks = append(pullTasks, task)
		} else {
			pushTasks = append(pushTasks, task)
		}
	}

	return currentTask, pullTasks, pushTasks
}

type CommitManager struct {
	logger      *config.LogrusWrapper
	W           *git.Worktree
	commitQueue []GitAddTask // Slice for commit tasks
	mu          sync.Mutex   // Mutex to protect commitQueue
	cond        *sync.Cond
	stopCh      chan struct{}
	wg          sync.WaitGroup
	IsStopping  atomic.Bool
}

func NewCommitManager(workerMin, workerLimit int, logger *config.LogrusWrapper) *CommitManager {
	cmm := &CommitManager{
		logger:      logger,
		commitQueue: []GitAddTask{},
		stopCh:      make(chan struct{}),
	}
	cmm.cond = sync.NewCond(&cmm.mu)

	cmm.Start()
	return cmm
}

func (cmm *CommitManager) Start() {
	cmm.wg.Add(1)
	go cmm.processCommitQueue()
}

func (cmm *CommitManager) AddFileToCommit(task GitAddTask) {
	cmm.mu.Lock()
	defer cmm.mu.Unlock()

	select {
	case <-cmm.stopCh:
		cmm.logger.Infof("none", config.ConstLogModGit, "CommitManager is stopping, rejecting task: %s", task.Filename)
		if task.WaitGroup != nil {
			task.WaitGroup.Done()
		}
	default:
		cmm.commitQueue = append(cmm.commitQueue, task)
		cmm.cond.Signal()
	}
}

func (cmm *CommitManager) processCommitQueue() {
	defer LogPanic(cmm.logger, "CommitManager.processCommitQueue", "none", config.ConstLogModGit)
	defer cmm.wg.Done()

	for {
		cmm.mu.Lock()
		for len(cmm.commitQueue) == 0 {
			select {
			case <-cmm.stopCh:
				cmm.mu.Unlock()
				cmm.logger.Infof("none", config.ConstLogModGit, "CommitManager is stopping.")
				return
			default:
			}
			cmm.cond.Wait()
		}

		select {
		case <-cmm.stopCh:
			cmm.mu.Unlock()
			cmm.logger.Infof("none", config.ConstLogModGit, "CommitManager is stopping.")
			return
		default:
		}

		// Invariant: addFileToCommit completes at most one in-flight dequeued task;
		// Stop() drains and resolves all tasks still queued in commitQueue.
		task := cmm.commitQueue[0]
		cmm.commitQueue = cmm.commitQueue[1:]
		cmm.mu.Unlock()

		cmm.logger.Debugf("none", config.ConstLogModGit, "CommitManager processing file: %s", task.Filename)
		cmm.addFileToCommit(task)
	}
}

func (cmm *CommitManager) addFileToCommit(task GitAddTask) {
	if task.WaitGroup != nil {
		defer task.WaitGroup.Done()
	}

	start := time.Now()
	// SkipStatus: go-git's Add computes the FULL worktree status (walk + hash of every file)
	// before staging one path -- 2-3.5 s per file on a ~650-file checkout, x67 files per
	// cycle = 2.5 min, longer than the 120 s gate period (#1852). The index update alone
	// is what we want.
	if err := task.W.AddWithOptions(&git.AddOptions{Path: task.Filename, SkipStatus: true}); err == nil {
		cmm.logger.Debugf("none", config.ConstLogModGit, "File %s added in: %s", task.Filename, time.Since(start))
	} else {
		cmm.logger.Errorf("none", config.ConstLogModGit, "Git error: cannot add %s: %s", task.Filename, err)
	}
}

func (cmm *CommitManager) Stop() {
	cmm.IsStopping.Store(true)

	cmm.mu.Lock()
	select {
	case <-cmm.stopCh:
		// already closed
	default:
		close(cmm.stopCh)
	}
	cmm.cond.Broadcast()

	pending := cmm.commitQueue
	cmm.commitQueue = make([]GitAddTask, 0)
	cmm.mu.Unlock()

	for _, task := range pending {
		if task.WaitGroup != nil {
			task.WaitGroup.Done()
		}
	}
	cmm.wg.Wait()
	cmm.logger.Infof("none", config.ConstLogModGit, "CommitManager stopped.")
}

// ConfigManager controls config saves & Git push
type ConfigManager struct {
	logger      *config.LogrusWrapper
	configWg    *sync.WaitGroup   // Tracks ongoing config saves
	gitMutex    *sync.Mutex       // Blocks new saves during Git push
	gitStatusMu sync.RWMutex      // Protects gitStatus
	gitStatus   GitHealthSnapshot // Latest git health snapshot
	stopOnce    sync.Once         // Ensures Stop() runs only once
	isStopping  atomic.Bool       // Prevents new saves after stopping
	gitManager  *GitManager       // Pull Push manager

	// OnCloud18GitTokenRefused is the server's renewal of the Cloud18 project tokens, asked when
	// GitLab refuses a push (set by the server: the tokens' one owner)
	OnCloud18GitTokenRefused func(conf *config.Config)

	// agents.json churns every monitoring cycle (agent load/status) but BO only
	// needs periodic cores/mem — throttle its git staging to bound .git growth.
	agentsStagedMu sync.Mutex
	agentsStagedAt map[string]time.Time // per-cluster last time agents.json was staged

	// Stage only what changed (#1852): pushedHash is the content hash of every file as
	// of the last SUCCESSFUL push, pendingHash what this cycle staged; a file whose
	// content matches pushedHash is not re-staged, so an unchanged fleet makes no
	// commit. Both only touched from the single processGitPush goroutine (no lock).
	// forceStageAll (set by the gate's safety cycle) stages everything once.
	pushedHash    map[string]string
	pendingHash   map[string]string
	forceStageAll atomic.Bool

	// syncStampHook, if set, is invoked after a git push/pull task completes
	// SUCCESSFULLY (op = "push"|"pull") with the completion time. The real push/pull
	// run here in the worker — not in the server package — so the last-sync stamp has
	// to originate here; a server-side helper would sit on a dead path (see the
	// repman.PushConfigToGit note). Set once at init; only ever called from the single
	// processGitPush goroutine, so it needs no extra lock.
	syncStampHook func(op string, at time.Time)
}

// NewConfigManager initializes the manager
func NewConfigManager(logger *config.LogrusWrapper) *ConfigManager {
	newcm := &ConfigManager{
		logger:         logger,
		gitMutex:       &sync.Mutex{},
		configWg:       &sync.WaitGroup{},
		gitManager:     NewGitManager(logger),
		agentsStagedAt: make(map[string]time.Time),
		pushedHash:     make(map[string]string),
		pendingHash:    make(map[string]string),
	}

	newcm.gitManager.cond = sync.NewCond(newcm.gitManager.mutex)

	go newcm.processGitPush() // Start the persistent goroutine for the push manager

	return newcm
}

// ClusterStagedJSONFiles are the JSON files of a cluster's folder the config push stages at
// each cycle when they exist. secret_store.json holds encrypted values only (F9) and changes
// only at a credential change or rotation (T17); the standby reads it from the pull (#2227).
var ClusterStagedJSONFiles = []string{"queryrules.json", "clusterstate.json", "secret_store.json"}

// InstanceNewsViewsFile is the News view counts at the root of the config repository (T25: written by
// the global save callback only, staged here).
const InstanceNewsViewsFile = "news-views.json"

// gitAgentsSyncInterval throttles how often agents.json is staged for commit.
// agents.json is re-serialized every monitoring cycle (agent load/status), so
// staging it on every git push previously dominated .git history (~288
// commits/day). BO only needs periodic cores/mem, so once per hour is ample.
const gitAgentsSyncInterval = time.Hour

// shouldStageAgents reports whether this cluster's agents.json is due to be
// staged again (and records the decision). Throttled per cluster, except in a
// forced cycle: the index was rebuilt (metadata refresh, reset onto the remote
// head) and holds no agents.json, so a throttled file would be committed as
// deleted, and stay deleted while its content does not change.
func (cm *ConfigManager) shouldStageAgents(cluster string, force bool) bool {
	cm.agentsStagedMu.Lock()
	defer cm.agentsStagedMu.Unlock()
	if last, ok := cm.agentsStagedAt[cluster]; !force && ok && time.Since(last) < gitAgentsSyncInterval {
		return false
	}
	cm.agentsStagedAt[cluster] = time.Now()
	return true
}

func (cm *ConfigManager) GetGitManager() *GitManager {
	return cm.gitManager
}

func (cm *ConfigManager) GetGitHealthSnapshot() GitHealthSnapshot {
	cm.gitStatusMu.RLock()
	defer cm.gitStatusMu.RUnlock()

	return cm.gitStatus
}

func (cm *ConfigManager) setGitOperationSuccess(operation string) {
	cm.gitStatusMu.Lock()
	defer cm.gitStatusMu.Unlock()

	switch operation {
	case "push":
		cm.gitStatus.Push = GitOperationHealth{}
	case "pull":
		cm.gitStatus.Pull = GitOperationHealth{}
	}
}

func (cm *ConfigManager) setGitOperationFailure(operation string, status GitOperationHealth) {
	cm.gitStatusMu.Lock()
	defer cm.gitStatusMu.Unlock()

	switch operation {
	case "push":
		cm.gitStatus.Push = status
	case "pull":
		cm.gitStatus.Pull = status
	}
}

func (cm *ConfigManager) classifyGitOperationError(operation string, err error) GitOperationHealth {
	status := GitOperationHealth{HasFailure: true}
	if err != nil {
		status.Details = err.Error()
	}

	switch operation {
	case gitOperationPush:
		status.Recoverable, status.Reason = cm.classifyRecoverablePushError(err)
		if !status.Recoverable {
			status.Recoverable, status.Reason = classifyRecoverableGitSyncError(err)
		}
	case gitOperationPull:
		var pe *PullSyncError
		if errors.As(err, &pe) {
			// the -pull sync classified it already (pull_repair.go): one classifier
			status.Recoverable, status.Reason = pe.Class == PullFailureTransient, pe.Reason
		} else {
			status.Recoverable, status.Reason = classifyRecoverableGitSyncError(err)
		}
	}

	if status.Reason == "" {
		status.Reason = status.Details
	}

	return status
}

func (cm *ConfigManager) UpdateGitOperationStatus(operation string, err error) GitOperationHealth {
	if err == nil {
		cm.setGitOperationSuccess(operation)
		return GitOperationHealth{}
	}
	if operation != gitOperationPush && operation != gitOperationPull {
		return GitOperationHealth{}
	}

	status := cm.classifyGitOperationError(operation, err)
	cm.setGitOperationFailure(operation, status)
	return status
}

func (cm *ConfigManager) UpdateLoggerConfig(clustername string, conf *config.Config) {
	cm.logger.UpdateConfig(clustername, conf)
}

// SaveConfig is a queue-less dispatcher. The per-cluster save workers are gone;
// the repman config-sync gate (server.go serve loop) is the single writer.
//   - wait=false → the event: mark needs-save (cluster.Save), the gate persists
//     on its next cycle. Non-blocking, no I/O.
//   - wait=true  → run the persist synchronously (SaveCallBack) for callers that
//     must block (shutdown, register).
//
// See doc/implementation/config/CONFIG_SYNC.md.
func (cm *ConfigManager) SaveConfig(cluster ClusterConfig, wait bool) {
	clustername := cluster.GetName()
	if cm.isStopping.Load() {
		cm.logger.Debugf(clustername, config.ConstLogModGeneral, "[%s] Save blocked: system is stopping.\n", clustername)
		return
	}
	if wait {
		if err := cluster.SaveCallBack(); err != nil {
			cm.logger.Errorf(clustername, config.ConstLogModConfigLoad, "Error during save: %v", err)
		}
		return
	}
	cluster.Save()
}

// GitPush waits for active saves, blocks new ones, and pushes changes
func (cm *ConfigManager) GitPush(conf *config.Config, clusterList []string, wait bool) {

	configGitTask := &ConfigGitTask{conf: conf, clusterList: clusterList, TaskType: "push"}

	if wait {
		wg := sync.WaitGroup{}
		configGitTask.WaitGroup = &wg
		configGitTask.WaitGroup.Add(1)
		cm.logger.Debugf("none", config.ConstLogModGit, "[Git] Push with wait requested.\n")
	}

	cm.logger.Debugln("none", config.ConstLogModGit, "Locking push mutex")
	// Lock the cluster's mutex to safely add to the task slice
	cm.gitManager.mutex.Lock()
	if cm.isStopping.Load() {
		cm.logger.Debugln("none", config.ConstLogModGit, "Rejecting push queue append: manager is stopping")
		cm.gitManager.mutex.Unlock()
		return
	}
	select {
	case <-cm.gitManager.stopCh:
		cm.logger.Debugln("none", config.ConstLogModGit, "Rejecting push queue append: git manager is stopped")
		cm.gitManager.mutex.Unlock()
		return
	default:
	}
	cm.logger.Debugln("none", config.ConstLogModGit, "Appending to push queue")
	cm.gitManager.tasks = append(cm.gitManager.tasks, configGitTask)
	// Signal the goroutine that a new task is available
	cm.logger.Debugln("none", config.ConstLogModGit, "Signal push mutex")
	cm.gitManager.cond.Signal()
	cm.logger.Debugln("none", config.ConstLogModGit, "Unlocking push mutex")
	cm.gitManager.mutex.Unlock()

	// If a WaitGroup pointer is provided, add to the wait group
	if configGitTask.WaitGroup != nil {
		cm.logger.Debugf("none", config.ConstLogModGit, "[Git] Push request waiting.\n")
		configGitTask.WaitGroup.Wait()
		cm.logger.Debugf("none", config.ConstLogModGit, "[Git] Push request wait over.\n")
	}
}

func (cm *ConfigManager) WithGitLock(fn func()) {
	cm.gitMutex.Lock()
	cm.configWg.Wait()
	cm.gitMutex.Unlock()
	fn()
}

// Pulls the latest changes from the git repository for .pull
func (cm *ConfigManager) GitPullDir() {

	configGitTask := &ConfigGitTask{TaskType: "pull"}

	cm.logger.Debugln("none", config.ConstLogModGit, "Locking pull mutex")
	// Lock the cluster's mutex to safely add to the task slice
	cm.gitManager.mutex.Lock()
	if cm.isStopping.Load() {
		cm.logger.Debugln("none", config.ConstLogModGit, "Rejecting pull queue append: manager is stopping")
		cm.gitManager.mutex.Unlock()
		return
	}
	select {
	case <-cm.gitManager.stopCh:
		cm.logger.Debugln("none", config.ConstLogModGit, "Rejecting pull queue append: git manager is stopped")
		cm.gitManager.mutex.Unlock()
		return
	default:
	}
	cm.logger.Debugln("none", config.ConstLogModGit, "Appending to pull queue")
	cm.gitManager.tasks = append(cm.gitManager.tasks, configGitTask)
	// Signal the goroutine that a new task is available
	cm.logger.Debugln("none", config.ConstLogModGit, "Signal pull mutex")
	cm.gitManager.cond.Signal()
	cm.logger.Debugln("none", config.ConstLogModGit, "Unlocking pull mutex")
	cm.gitManager.mutex.Unlock()
}

// processClusterQueue processes the tasks in the slice for a given cluster
func (cm *ConfigManager) processGitPush() {
	defer LogPanic(cm.logger, "ConfigManager.processGitPush", "none", config.ConstLogModGit)

	for {
		cm.gitManager.mutex.Lock()

		// Wait until there is at least one task in the queue
		for len(cm.gitManager.tasks) == 0 {
			select {
			case <-cm.gitManager.stopCh: // Stop signal for the goroutine
				cm.logger.Debugf("none", config.ConstLogModGit, "[Git] Stopping goroutine.")
				cm.gitManager.mutex.Unlock()
				return
			default:
			}
			cm.gitManager.cond.Wait()
			cm.logger.Debugf("none", config.ConstLogModGit, "[Git] Waking up goroutine.")
		}

		// Check for the stop signal before processing
		select {
		case <-cm.gitManager.stopCh: // Stop signal for the goroutine
			cm.gitManager.isStopping = true
			drained := 0
			for _, task := range cm.gitManager.tasks {
				if task.WaitGroup != nil {
					task.WaitGroup.Done()
				}
				drained++
			}
			cm.gitManager.tasks = make([]*ConfigGitTask, 0)
			cm.logger.Infof("none", config.ConstLogModGit, "[Git] Stop observed, drained %d queued git task(s).", drained)
			cm.logger.Debugf("none", config.ConstLogModGit, "[Git] Stopping goroutine.")
			cm.gitManager.mutex.Unlock()
			return
		default:
			// Process the first task in the queue and skip same type tasks
			configGitTask, pull, push := cm.gitManager.SplitTaskQueue()
			var skippedTasks []*ConfigGitTask
			if configGitTask.TaskType == "pull" {
				skippedTasks = pull
				cm.gitManager.tasks = push
			} else {
				skippedTasks = push
				cm.gitManager.tasks = pull
			}
			cm.gitManager.mutex.Unlock()

			// Hold gitMutex only long enough to wait for in-flight saves.
			// Releasing it before network I/O lets ConfigManager.Stop() and
			// processClusterQueue proceed immediately instead of blocking for
			// the full duration of the git push/pull.
			cm.gitMutex.Lock()
			cm.configWg.Wait()
			cm.gitMutex.Unlock()

			// NOTE: there is a narrow window between Unlock() and the stopCh
			// check below where a new SaveConfig call could start and add to
			// configWg. That save will not be waited on by this push. This is
			// intentional for the shutdown path (new saves during stop are
			// undesirable) and benign in normal operation (the next push picks
			// up any changes that arrive mid-operation).
			select {
			case <-cm.gitManager.stopCh:
				if configGitTask.WaitGroup != nil {
					configGitTask.WaitGroup.Done()
				}
				for _, task := range skippedTasks {
					if task.WaitGroup != nil {
						task.WaitGroup.Done()
					}
				}
				cm.logger.Infof("none", config.ConstLogModGit, "[Git] Task aborted: git manager is stopping.")
				return
			default:
			}

			if configGitTask.TaskType == "pull" {
				cm.logger.Debugf("none", config.ConstLogModGit, "[Git] Starting Git pull...")

				// Inform the pull process to start pulling
				cm.gitManager.PullCh <- struct{}{}

				// Wait for the pull process to finish
				<-cm.gitManager.DonePullCh
				pullErr := cm.gitManager.ConsumePullResult()
				if pullErr != nil {
					status := cm.UpdateGitOperationStatus(gitOperationPull, pullErr)
					if status.Recoverable {
						cm.logger.Warnf("none", config.ConstLogModGit, "[Git] Warning-class pull failure (%s): %v", status.Reason, pullErr)
					} else {
						cm.logger.Errorf("none", config.ConstLogModGit, "[Git] Persistent pull failure (%s): %v", status.Reason, pullErr)
					}
				} else {
					cm.UpdateGitOperationStatus(gitOperationPull, nil)
					cm.fireSyncStamp(gitOperationPull)
					cm.logger.Infof("none", config.ConstLogModGit, "[Git] Git pull completed successfully.")
				}

			} else {
				cm.logger.Debugf("none", config.ConstLogModGit, "[Git] Starting Git push...")
				if err := cm.PushAllConfigsToGit(configGitTask.conf, configGitTask.clusterList); err != nil {
					status := cm.UpdateGitOperationStatus(gitOperationPush, err)
					if status.Recoverable {
						cm.logger.Warnf("none", config.ConstLogModGit, "[Git] Warning-class push failure (%s): %v", status.Reason, err)
					} else {
						cm.logger.Errorf("none", config.ConstLogModGit, "[Git] Error during push: %v\n", err)
					}
				} else {
					cm.UpdateGitOperationStatus(gitOperationPush, nil)
					cm.fireSyncStamp(gitOperationPush)
					cm.logger.Infof("none", config.ConstLogModGit, "[Git] Git push completed successfully.")
				}
			}

			// Signal completion outside the lock — callers don't need gitMutex.
			if configGitTask.WaitGroup != nil {
				configGitTask.WaitGroup.Done()
			}

			for _, task := range skippedTasks {
				if task.WaitGroup != nil {
					task.WaitGroup.Done()
				}
			}

			if cm.gitManager.isStopping && len(cm.gitManager.tasks) == 0 {
				cm.logger.Infof("none", config.ConstLogModGit, "[Git] No more tasks in queue, stopping goroutine.")
				return
			}
		}
	}
}

// Stop gracefully shuts down the system
func (cm *ConfigManager) Stop() {
	cm.stopOnce.Do(func() {
		cm.logger.Infof("none", config.ConstLogModGeneral, "[Shutdown] Stopping...")

		cm.isStopping.Store(true) // Prevent new saves

		cm.gitMutex.Lock()
		defer cm.gitMutex.Unlock()

		// The per-cluster save workers are gone (saves run synchronously on the
		// repman config-sync gate now), so there is nothing to drain here.
		cm.configWg.Wait()

		cm.gitManager.CommitManager.Stop()

		close(cm.gitManager.stopCh) // Send stop signal to the push manager
		cm.gitManager.cond.Signal() // Wake up the push manager
		cm.logger.Infof("none", config.ConstLogModGeneral, "[Shutdown] Config manager stopped.")
	})
}

func (cm *ConfigManager) PushAllConfigsToGit(conf *config.Config, clusterList []string) error {
	cm.gitManager.IsPushing = true
	defer func() {
		cm.gitManager.IsPushing = false
	}()

	if conf.GitUrl == "" {
		cm.logger.Infof("none", config.ConstLogModGit, "No Git URL provided, skipping push")
		return nil
	}

	cm.AddPullToGitignore(conf)
	cm.AddTempDirToGitignore(conf)
	cm.AddConfigSyncToGitignore(conf)
	cm.AddDataDirsToGitignore(conf)

	cm.logger.Infof("none", config.ConstLogModGit, "Pushing All Configs To Git")

	err := cm.PushConfigToGit(conf, clusterList)
	if err != nil {
		if recoverable, reason := cm.classifyRecoverablePushError(err); recoverable {
			cm.logger.Warnf("none", config.ConstLogModGit, "Recoverable git push failure (%s): %v. Refreshing repository metadata and retrying once.", reason, err)
			if refreshErr := cm.RefreshGitMetadata(conf); refreshErr != nil {
				cm.logger.Errorf("none", config.ConstLogModGit, "Git metadata refresh failed after recoverable push error: %v", refreshErr)
				return refreshErr
			}
			err = cm.PushConfigToGit(conf, clusterList)
		}
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error pushing to git: %v", err)
			return err
		}
	}

	// Count the commits
	commits, err := cm.CountAllCommits(conf)
	if err != nil {
		cm.logger.Warnf("none", config.ConstLogModGit, "Error counting commits: %v", err)
		return err
	}

	if commits >= 10 {
		cm.logger.Infof("none", config.ConstLogModGit, "Refreshing git metadata after %d commits to keep repository shallow", commits)
		err := cm.RefreshGitMetadata(conf)
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error refreshing git metadata: %v", err)
			return err
		}
	}

	return nil
}

// RepairAndPush is the explicit, operator-/API-triggered self-heal for a config
// repo whose pushes are stuck (e.g. corrupt/dangling local objects after a gitlab
// failover that emptied the remote). It forces a metadata refresh (reclone — which
// re-inits the local .git from the remote, shedding dangling objects) and then
// pushes a clean pack. Unlike the automatic path in PushAllConfigsToGit, it does
// not wait for a classified error first; it always refreshes then pushes.
func (cm *ConfigManager) RepairAndPush(conf *config.Config, clusterList []string) error {
	cm.logger.Infof("none", config.ConstLogModGit, "[Git] Repair requested: refreshing repository metadata (reclone sheds corrupt/dangling objects), then pushing")
	if err := cm.RefreshGitMetadata(conf); err != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "[Git] Repair: metadata refresh failed: %v", err)
		return fmt.Errorf("git repair: metadata refresh failed: %w", err)
	}
	if err := cm.PushAllConfigsToGit(conf, clusterList); err != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "[Git] Repair: push after refresh failed: %v", err)
		return err
	}
	cm.logger.Infof("none", config.ConstLogModGit, "[Git] Repair complete: config repo pushed")
	return nil
}

func (cm *ConfigManager) classifyRecoverablePushError(err error) (bool, string) {
	if err == nil {
		return false, ""
	}

	if errors.Is(err, transport.ErrRepositoryNotFound) {
		return true, "repository not found"
	}
	if errors.Is(err, io.EOF) {
		return true, "unexpected EOF"
	}
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return true, "object not found"
	}
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return true, "reference not found"
	}

	msg := strings.ToLower(err.Error())
	recoverableSubstrings := []struct {
		reason string
		match  string
	}{
		{reason: "object not found", match: "object not found"},
		{reason: "missing object", match: "missing object"},
		{reason: "reference not found", match: "reference not found"},
		{reason: "missing remote ref", match: "couldn't find remote ref"},
		{reason: "reference does not exist", match: "reference does not exist"},
		{reason: "cannot resolve reference", match: "unable to resolve reference"},
		// Corrupt/garbage local objects — typically dangling objects left behind by
		// repeated reclone/swap churn — make go-git build a pack the remote's
		// receive-side fsck (transfer.fsckObjects=true) rejects: the client sees
		// "unpack error: unpack-objects abnormal exit", gitaly logs "fatal: object of
		// unexpected type". RefreshGitMetadata re-inits the local .git from the remote
		// (an empty remote bootstraps a fresh, empty repo), shedding the dangling
		// objects, so the single retry pushes a clean minimal pack. Bounded to one
		// reclone+retry per push cycle, so a genuinely unfixable case degrades (it does
		// not loop). This is what unstuck config repos emptied by a gitlab failover.
		{reason: "corrupt pack rejected by remote fsck (reclone+retry)", match: "unpack error"},
		{reason: "corrupt pack rejected by remote fsck (reclone+retry)", match: "unpack-objects"},
		{reason: "corrupt pack rejected by remote fsck (reclone+retry)", match: "abnormal exit"},
		{reason: "corrupt object rejected by remote fsck (reclone+retry)", match: "object of unexpected type"},
	}

	for _, candidate := range recoverableSubstrings {
		if strings.Contains(msg, candidate.match) {
			return true, candidate.reason
		}
	}

	return false, ""
}

func classifyRecoverableGitSyncError(err error) (bool, string) {
	if err == nil {
		return false, ""
	}

	if errors.Is(err, transport.ErrAuthenticationRequired) || errors.Is(err, transport.ErrAuthorizationFailed) {
		return false, "authentication/authorization"
	}

	if errors.Is(err, transport.ErrRepositoryNotFound) {
		return false, "repository not found"
	}

	if errors.Is(err, transport.ErrEmptyRemoteRepository) {
		return true, "empty remote repository"
	}

	// the git server or the network failing (5xx, timeout, refused): tried again later
	if reason, ok := gitNetworkFailure(err); ok {
		return true, reason
	}

	if errors.Is(err, io.EOF) {
		return true, "unexpected EOF"
	}
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return true, "object not found"
	}
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return true, "reference not found"
	}

	msg := strings.ToLower(err.Error())

	persistentSubstrings := []string{
		"authentication required",
		"authorization failed",
		"unauthorized",
		"permission denied",
		"rejected",
		"non-fast-forward",
		"fetch first",
	}
	for _, sub := range persistentSubstrings {
		if strings.Contains(msg, sub) {
			return false, sub
		}
	}

	recoverableSubstrings := []string{
		"object not found",
		"missing object",
		"reference not found",
		"couldn't find remote ref",
		"reference does not exist",
		"unable to resolve reference",
		"eof",
	}
	for _, sub := range recoverableSubstrings {
		if strings.Contains(msg, sub) {
			return true, sub
		}
	}

	return false, ""
}

func isRepositoryNotFoundError(err error) bool {
	return errors.Is(err, transport.ErrRepositoryNotFound)
}

func (cm *ConfigManager) cloneRepositoryWithBootstrap(path string, conf *config.Config, cloneopt *git.CloneOptions) (*git.Repository, error) {
	repo, cloneErr := git.PlainClone(path, false, cloneopt)
	if isRepositoryNotFoundError(cloneErr) {
		cm.logger.Warnf("none", config.ConstLogModGit, "Remote repository not found. Attempting project bootstrap before retrying clone")
		conf.CreateGitlabProjects()
		repo, cloneErr = git.PlainClone(path, false, cloneopt)
	}

	// A freshly-created remote project has no commits: PlainClone returns
	// ErrEmptyRemoteRepository and cannot establish a working tree. Clone can't
	// bootstrap a bare remote, so initialize a local repository pointed at the
	// same URL — the caller's add/commit/push then lands the first commit and
	// creates the remote's default branch. Without this the repo stays empty
	// forever and GWARN002 ("empty remote repository") re-fires every sync.
	// (Regression: the pre-ConfigManager push path handled empty remotes;
	// cloneRepositoryWithBootstrap only covered repository-not-found.)
	if errors.Is(cloneErr, transport.ErrEmptyRemoteRepository) {
		return cm.initRepositoryForEmptyRemote(path, cloneopt.URL)
	}
	if cloneErr == nil {
		cm.ForceFullStage() // fresh checkout: pushedHash is meaningless until the next full push
	}
	return repo, cloneErr
}

// initRepositoryForEmptyRemote initializes a local git repository at path with
// an "origin" remote at url, so a subsequent commit+push bootstraps the first
// commit into an empty remote. The default branch is "master", matching the
// branch the config-sync worker commits and pushes on (ResolveCurrentLocalBranch).
func (cm *ConfigManager) initRepositoryForEmptyRemote(path, url string) (*git.Repository, error) {
	cm.logger.Warnf("none", config.ConstLogModGit,
		"Remote repository %s is empty; initializing local repository to bootstrap the first commit", url)

	repo, err := git.PlainInit(path, false)
	if err != nil {
		if !errors.Is(err, git.ErrRepositoryAlreadyExists) {
			return nil, fmt.Errorf("empty-remote bootstrap: cannot init repo at %s: %w", path, err)
		}
		if repo, err = git.PlainOpen(path); err != nil {
			return nil, fmt.Errorf("empty-remote bootstrap: cannot open existing repo at %s: %w", path, err)
		}
	}

	if _, err = repo.CreateRemote(&gogitcfg.RemoteConfig{
		Name: "origin",
		URLs: []string{url},
	}); err != nil && !errors.Is(err, git.ErrRemoteExists) {
		return nil, fmt.Errorf("empty-remote bootstrap: cannot set origin remote %s: %w", url, err)
	}

	return repo, nil
}

func (cm *ConfigManager) swapGitMetadata(workDir, stagedGitDir string) error {
	return cm.swapGitMetadataWithRenamer(workDir, stagedGitDir, os.Rename)
}

func (cm *ConfigManager) swapGitMetadataWithRenamer(workDir, stagedGitDir string, renameFn func(oldpath, newpath string) error) error {
	activeGitDir := filepath.Join(workDir, ".git")

	if _, err := os.Stat(stagedGitDir); err != nil {
		return fmt.Errorf("staged git metadata missing at %s: %w", stagedGitDir, err)
	}

	backupGitDir := filepath.Join(workDir, fmt.Sprintf(".git.backup.%d", time.Now().UnixNano()))
	hasOriginalMetadata := false

	if _, err := os.Stat(activeGitDir); err == nil {
		hasOriginalMetadata = true
		cm.logger.Infof("none", config.ConstLogModGit, "Backing up existing .git metadata to %s", backupGitDir)
		if err := renameFn(activeGitDir, backupGitDir); err != nil {
			return fmt.Errorf("cannot backup existing git metadata: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("cannot inspect current git metadata: %w", err)
	}

	cm.logger.Infof("none", config.ConstLogModGit, "Installing refreshed .git metadata into %s", activeGitDir)
	if err := renameFn(stagedGitDir, activeGitDir); err != nil {
		if errors.Is(err, syscall.EXDEV) {
			cm.logger.Warnf("none", config.ConstLogModGit, "Cross-filesystem install detected while moving refreshed .git (%v). Falling back to recursive copy", err)
			if copyErr := copyDirRecursive(stagedGitDir, activeGitDir); copyErr != nil {
				if hasOriginalMetadata {
					if rollbackErr := rollbackGitMetadata(backupGitDir, activeGitDir, renameFn); rollbackErr != nil {
						cm.logger.Errorf("none", config.ConstLogModGit, "Rollback failed after EXDEV fallback failure. Backup retained at %s: %v", backupGitDir, rollbackErr)
					}
				}
				return fmt.Errorf("cannot install refreshed git metadata via EXDEV fallback copy: %w", copyErr)
			}

			if hasOriginalMetadata {
				if rmErr := os.RemoveAll(backupGitDir); rmErr != nil {
					cm.logger.Warnf("none", config.ConstLogModGit, "Refreshed .git copied successfully after EXDEV, but cleanup of backup metadata failed (%s): %v", backupGitDir, rmErr)
				}
			}
			return nil
		}

		if hasOriginalMetadata {
			cm.logger.Warnf("none", config.ConstLogModGit, "Failed to install refreshed metadata, rolling back .git backup: %v", err)
			if rollbackErr := rollbackGitMetadata(backupGitDir, activeGitDir, renameFn); rollbackErr != nil {
				cm.logger.Errorf("none", config.ConstLogModGit, "Rollback failed: original .git backup still at %s: %v", backupGitDir, rollbackErr)
			} else {
				cm.logger.Infof("none", config.ConstLogModGit, "Rollback succeeded. Original .git metadata restored")
			}
		}
		return fmt.Errorf("cannot install refreshed git metadata: %w", err)
	}

	if hasOriginalMetadata {
		if err := os.RemoveAll(backupGitDir); err != nil {
			cm.logger.Warnf("none", config.ConstLogModGit, "Refreshed .git installed but cleanup of backup metadata failed (%s): %v", backupGitDir, err)
		}
	}

	return nil
}

func rollbackGitMetadata(backupGitDir, activeGitDir string, renameFn func(oldpath, newpath string) error) error {
	if _, statErr := os.Stat(activeGitDir); statErr == nil {
		if rmErr := os.RemoveAll(activeGitDir); rmErr != nil {
			return fmt.Errorf("cannot remove partial active git metadata before rollback: %w", rmErr)
		}
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("cannot inspect active git metadata before rollback: %w", statErr)
	}

	if err := renameFn(backupGitDir, activeGitDir); err != nil {
		return err
	}

	return nil
}

func copyDirRecursive(src, dst string) error {
	if err := os.RemoveAll(dst); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("cannot prepare destination %s: %w", dst, err)
	}

	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}

		target := filepath.Join(dst, rel)
		if d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			return os.MkdirAll(target, info.Mode().Perm())
		}

		info, err := d.Info()
		if err != nil {
			return err
		}

		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		}

		return copyFile(path, target, info.Mode().Perm())
	})
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}

	return out.Sync()
}

// ResolveCurrentLocalBranch returns the current local branch reference for
// the git repo at workDir (falling back to "master" if HEAD is detached), so
// callers cloning elsewhere from the same remote can stage the branch this
// instance actually tracks instead of silently defaulting to the remote's
// default branch.
func ResolveCurrentLocalBranch(workDir string) (plumbing.ReferenceName, bool) {
	r, err := git.PlainOpen(workDir)
	if err != nil {
		return "", false
	}

	headRef, err := r.Head()
	if err == nil && headRef.Name().IsBranch() {
		return headRef.Name(), true
	}

	if _, err := r.Reference(plumbing.NewBranchReferenceName("master"), true); err == nil {
		return plumbing.NewBranchReferenceName("master"), true
	}

	return "", false
}

// IsReferenceNotFoundError reports whether err indicates that a requested git
// reference (branch/tag) does not exist on the remote.
func IsReferenceNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "couldn't find remote ref") || strings.Contains(msg, "reference not found")
}

func (cm *ConfigManager) RefreshGitMetadata(conf *config.Config) error {
	url := conf.GitUrl
	tok := conf.GetDecryptedValue("git-acces-token")
	user := conf.GitUsername
	path := conf.WorkingDir

	if url == "" {
		return nil
	}

	auth := &git_https.BasicAuth{
		Username: user,
		Password: tok,
	}

	cm.ForceFullStage() // the metadata is about to be replaced: re-stage everything on the next push
	tmpBase := filepath.Join(path, ".tmp")
	if err := os.MkdirAll(tmpBase, 0o755); err != nil {
		return fmt.Errorf("cannot create metadata temp base %s: %w", tmpBase, err)
	}

	tmpClonePath, err := os.MkdirTemp(tmpBase, "repman-git-refresh-*")
	if err != nil {
		return fmt.Errorf("cannot create metadata temp clone dir: %w", err)
	}
	defer os.RemoveAll(tmpClonePath)

	cloneopt := &git.CloneOptions{
		URL:               url,
		RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
		Auth:              auth,
		Depth:             1,
		NoCheckout:        true,
		SingleBranch:      true,
	}

	if refName, ok := ResolveCurrentLocalBranch(path); ok {
		cloneopt.ReferenceName = refName
		cloneopt.SingleBranch = true
		cm.logger.Infof("none", config.ConstLogModGit, "Refreshing git metadata using current local branch reference %s", refName)
	} else {
		fallbackRef := plumbing.NewBranchReferenceName("master")
		cloneopt.ReferenceName = fallbackRef
		cloneopt.SingleBranch = true
		cm.logger.Warnf("none", config.ConstLogModGit, "Could not determine current local branch for metadata refresh, falling back to %s", fallbackRef)
	}

	cm.logger.Infof("none", config.ConstLogModGit, "Cloning fresh git metadata into temporary directory for in-place refresh")
	if _, err := cm.cloneRepositoryWithBootstrap(tmpClonePath, conf, cloneopt); err != nil {
		if cloneopt.ReferenceName != "" && IsReferenceNotFoundError(err) {
			cm.logger.Warnf("none", config.ConstLogModGit, "Refresh metadata clone with reference %s failed (%v). Retrying with remote default branch", cloneopt.ReferenceName, err)
			if rmErr := os.RemoveAll(tmpClonePath); rmErr != nil {
				return fmt.Errorf("cannot reset temporary clone dir before refresh retry: %w", rmErr)
			}
			if mkErr := os.MkdirAll(tmpClonePath, 0o755); mkErr != nil {
				return fmt.Errorf("cannot recreate temporary clone dir before refresh retry: %w", mkErr)
			}
			cloneopt.ReferenceName = ""
			cloneopt.SingleBranch = false
			if _, retryErr := cm.cloneRepositoryWithBootstrap(tmpClonePath, conf, cloneopt); retryErr != nil {
				return fmt.Errorf("cannot clone refreshed metadata: %w", retryErr)
			}
		} else {
			return fmt.Errorf("cannot clone refreshed metadata: %w", err)
		}
	}

	if err := cm.swapGitMetadata(path, filepath.Join(tmpClonePath, ".git")); err != nil {
		return err
	}

	cm.logger.Infof("none", config.ConstLogModGit, "Git metadata refresh complete. Working tree files preserved in place")
	return nil
}

// Ensures ".pull/" is in .gitignore.
// ensureGitignoreLines appends each pattern to WorkingDir/.gitignore if not
// already present (idempotent, order-preserving). Shared by the AddXToGitignore
// helpers so a new exclusion is one line, not another 45-line copy (T2).
func (cm *ConfigManager) ensureGitignoreLines(conf *config.Config, patterns []string) {
	gitignoreFile := conf.WorkingDir + "/.gitignore"

	existing := make(map[string]bool)
	if data, err := os.ReadFile(gitignoreFile); err == nil {
		for _, l := range strings.Split(string(data), "\n") {
			existing[strings.TrimSpace(l)] = true
		}
	} else if !os.IsNotExist(err) {
		cm.logger.Errorf("none", config.ConstLogModGit, "Error reading .gitignore: %v", err)
		return
	}

	file, err := os.OpenFile(gitignoreFile, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0644)
	if err != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "Error opening .gitignore: %v", err)
		return
	}
	defer file.Close()

	for _, p := range patterns {
		if existing[p] {
			continue
		}
		if _, err := file.WriteString(p + "\n"); err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error appending to .gitignore: %v", err)
			return
		}
		existing[p] = true
	}
}

// AddDataDirsToGitignore excludes the runtime data/backup/log/cert bulk that
// lives inside the git WorkingDir. WorkingDir doubles as the data dir, and
// go-git's add/status walks + hashes every untracked file not covered by
// .gitignore — with tens of GB of backups/graphite/logs present, each config
// push spends minutes hashing bulk data before committing a few KB of config
// (GWARN013@gitsync flaps; risks starving the monitor). Excluding them keeps
// go-git's worktree scan cheap. Non-destructive: nothing is deleted, only left
// out of the config sync. Cert/key material must not be in the config git in
// cleartext anyway (F9/F10). See issue #1712.
func (cm *ConfigManager) AddDataDirsToGitignore(conf *config.Config) {
	cm.ensureGitignoreLines(conf, []string{
		"backups/",      // top-level backup catalog
		"*/backup/",     // per-cluster backup dir (<cluster>/backup)
		"graphite/",     // embedded carbon whisper DB
		"*.log",         // repman + maintenance logs
		"goroutine.txt", // debug goroutine dumps
		".cache/",       // top-level cache
		"*/.cache/",     // per-cluster caches
		"*.pem",         // TLS certs/keys — never in config git cleartext
		"*.p12",
		"*.p12-cert.pem",
		".opensvc-pem/", // the om3 client key and certificate (opensvc.GeneratePemFromP12)
	})
}

func (cm *ConfigManager) AddPullToGitignore(conf *config.Config) {
	gitignoreFile := conf.WorkingDir + "/.gitignore"
	lineToAdd := ".pull/"

	// Check if .gitignore exists
	if _, err := os.Stat(gitignoreFile); os.IsNotExist(err) {
		// If .gitignore doesn't exist, create it and write the line
		err := os.WriteFile(gitignoreFile, []byte(lineToAdd+"\n"), 0644)
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error creating .gitignore: %v", err)
		}
		return
	}

	// Open .gitignore for reading and appending
	file, err := os.OpenFile(gitignoreFile, os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "Error opening .gitignore: %v", err)
		return
	}
	defer file.Close()

	// Check if the line already exists
	scanner := bufio.NewScanner(file)
	lineExists := false
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == lineToAdd {
			lineExists = true
			break
		}
	}

	if scanner.Err() != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "Error reading .gitignore: %v", scanner.Err())
		return
	}

	// Append the line if it doesn't already exist
	if !lineExists {
		_, err := file.WriteString(lineToAdd + "\n")
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error appending to .gitignore: %v", err)
		}
	}
}

// Ensures ".tmp/" is in .gitignore.
func (cm *ConfigManager) AddTempDirToGitignore(conf *config.Config) {
	gitignoreFile := conf.WorkingDir + "/.gitignore"
	lineToAdd := ".tmp/"

	// Check if .gitignore exists
	if _, err := os.Stat(gitignoreFile); os.IsNotExist(err) {
		// If .gitignore doesn't exist, create it and write the line
		err := os.WriteFile(gitignoreFile, []byte(lineToAdd+"\n"), 0644)
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error creating .gitignore: %v", err)
		}
		return
	}

	// Open .gitignore for reading and appending
	file, err := os.OpenFile(gitignoreFile, os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "Error opening .gitignore: %v", err)
		return
	}
	defer file.Close()

	// Check if the line already exists
	scanner := bufio.NewScanner(file)
	lineExists := false
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == lineToAdd {
			lineExists = true
			break
		}
	}

	if scanner.Err() != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "Error reading .gitignore: %v", scanner.Err())
		return
	}

	// Append the line if it doesn't already exist
	if !lineExists {
		_, err := file.WriteString(lineToAdd + "\n")
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error appending to .gitignore: %v", err)
		}
	}
}

// Ensures ".config/" is in .gitignore (isolated clone of the shared config
// repo used by the standby config sync so the live working dir is never
// force-reset by a pull).
func (cm *ConfigManager) AddConfigSyncToGitignore(conf *config.Config) {
	gitignoreFile := conf.WorkingDir + "/.gitignore"
	lineToAdd := ".config/"

	// Check if .gitignore exists
	if _, err := os.Stat(gitignoreFile); os.IsNotExist(err) {
		// If .gitignore doesn't exist, create it and write the line
		err := os.WriteFile(gitignoreFile, []byte(lineToAdd+"\n"), 0644)
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error creating .gitignore: %v", err)
		}
		return
	}

	// Open .gitignore for reading and appending
	file, err := os.OpenFile(gitignoreFile, os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "Error opening .gitignore: %v", err)
		return
	}
	defer file.Close()

	// Check if the line already exists
	scanner := bufio.NewScanner(file)
	lineExists := false
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == lineToAdd {
			lineExists = true
			break
		}
	}

	if scanner.Err() != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "Error reading .gitignore: %v", scanner.Err())
		return
	}

	// Append the line if it doesn't already exist
	if !lineExists {
		_, err := file.WriteString(lineToAdd + "\n")
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error appending to .gitignore: %v", err)
		}
	}
}

// ForceFullStage makes the next push stage every file regardless of the content hash.
// Called whenever the local repository no longer matches what pushedHash remembers: a
// (re)clone (CloneConfigFromGit, cloneRepositoryWithBootstrap, RefreshGitMetadata) or a
// reset of the local branch onto the remote head. NOT tied to the gate's safety push:
// on preprod git-monitoring-ticker=30 s made the safety push due at every gate, which
// would re-stage everything every cycle and void the gate.
func (cm *ConfigManager) ForceFullStage() {
	cm.forceStageAll.Store(true)
}

// stageIfChanged enqueues rel (relative to root) for staging unless its content is the
// one already pushed. Returns true when staged. A file that cannot be read is skipped
// (it may have been removed between the ReadDir and now).
func (cm *ConfigManager) stageIfChanged(w *git.Worktree, cluster, rel, root string, force bool, cwg *sync.WaitGroup) bool {
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		cm.logger.Debugf("none", config.ConstLogModGit, "Not staging %s: %s", rel, err)
		return false
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(data))
	if !force {
		if prev, ok := cm.pushedHash[rel]; ok && prev == sum {
			return false
		}
	}
	cm.pendingHash[rel] = sum
	cwg.Add(1)
	cm.gitManager.CommitManager.AddFileToCommit(GitAddTask{Cluster: cluster, Filename: rel, W: w, WaitGroup: cwg})
	return true
}

// promoteStagedHashes records this cycle's staged content as pushed (call after a
// successful push, or an empty commit: the remote already holds that content).
func (cm *ConfigManager) promoteStagedHashes() {
	for k, v := range cm.pendingHash {
		cm.pushedHash[k] = v
	}
	cm.pendingHash = make(map[string]string)
}

func (cm *ConfigManager) PushConfigToGit(conf *config.Config, clusterList []string) error {
	url := conf.GitUrl
	tok := conf.GetDecryptedValue("git-acces-token")
	user := conf.GitUsername
	path := conf.WorkingDir

	// Log basic information
	cm.logger.Debugf("none", config.ConstLogModGit, "Push to git: user=%s, dir=%s, clusters=%v", user, path, clusterList)

	auth := &git_https.BasicAuth{
		Username: user, // Can be any non-empty string
		Password: tok,
	}

	var r *git.Repository
	start := time.Now()

	// Check if .git directory exists
	if _, err := os.Stat(filepath.Join(path, ".git")); os.IsNotExist(err) {
		dirEntries, readErr := os.ReadDir(path)
		if readErr != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Git error: cannot read workdir %s: %s", path, readErr)
			return readErr
		}

		cloneopt := &git.CloneOptions{
			URL:               url,
			RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
			Auth:              auth,
			Depth:             1, // Shallow clone
			NoCheckout:        !conf.ConfRestoreOnStart,
			SingleBranch:      true,
		}

		if len(dirEntries) == 0 {
			// Empty dir: clone directly into working dir.
			r, err = cm.cloneRepositoryWithBootstrap(path, conf, cloneopt)
		} else {
			// Non-empty dir: preserve local files by cloning in a temp path and moving only .git.
			tmpBase := filepath.Join(path, ".tmp")
			if mkErr := os.MkdirAll(tmpBase, 0o755); mkErr != nil {
				cm.logger.Errorf("none", config.ConstLogModGit, "Git error: cannot create temp dir %s: %s", tmpBase, mkErr)
				return mkErr
			}

			tmpClonePath, mkErr := os.MkdirTemp(tmpBase, "repman-git-clone-*")
			if mkErr != nil {
				cm.logger.Errorf("none", config.ConstLogModGit, "Git error: cannot create temp clone dir: %s", mkErr)
				return mkErr
			}
			defer os.RemoveAll(tmpClonePath)

			if _, err = cm.cloneRepositoryWithBootstrap(tmpClonePath, conf, cloneopt); err == nil {
				if swapErr := cm.swapGitMetadata(path, filepath.Join(tmpClonePath, ".git")); swapErr != nil {
					cm.logger.Errorf("none", config.ConstLogModGit, "Git error: cannot install cloned .git metadata: %s", swapErr)
					return swapErr
				}
				r, err = git.PlainOpen(path)
			}
		}

		cm.logger.Debugf("none", config.ConstLogModGit, "Clone took: %s", time.Since(start))

		// Handle repository not found
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Git error: cannot clone %s: %s", url, err)
			return err
		}
	} else {
		// Open existing repository
		r, err = git.PlainOpen(path)
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Git error: cannot open repo: %s\n", err)
			return err
		}
	}

	// Open the worktree
	w, err := r.Worktree()
	if err != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "Git error: cannot get worktree: %s", err)
		return err
	}

	// Build this commit on top of the freshest remote head: fetch (bounded),
	// then mixed-reset the local branch to the remote-tracking head while
	// keeping the working files — local content always wins, only the
	// branch pointer and index move. Every push is then a fast-forward made
	// of objects we hold. Without this, the shallow clone races the peer's
	// pushes and dies with 'object not found' across the graft boundary,
	// trapping local commits (and the config event log) forever.
	fetchCtx, fetchCancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer fetchCancel()
	if ferr := r.FetchContext(fetchCtx, &git.FetchOptions{RemoteName: "origin", Auth: auth, Force: true}); ferr != nil && !errors.Is(ferr, git.NoErrAlreadyUpToDate) {
		cm.logger.Warnf("none", config.ConstLogModGit, "Fetch before push failed (continuing with local head): %v", ferr)
	}
	if head, herr := r.Head(); herr == nil {
		if remoteRef, rerr := r.Reference(plumbing.NewRemoteReferenceName("origin", head.Name().Short()), true); rerr == nil && remoteRef.Hash() != head.Hash() {
			if resetErr := w.Reset(&git.ResetOptions{Commit: remoteRef.Hash(), Mode: git.MixedReset}); resetErr != nil {
				cm.logger.Warnf("none", config.ConstLogModGit, "Reset to remote head failed (continuing): %v", resetErr)
			} else {
				cm.logger.Debugf("none", config.ConstLogModGit, "Local branch rebased onto remote head %s before commit", remoteRef.Hash().String()[:8])
				cm.forceStageAll.Store(true) // the index moved under us: re-stage everything this cycle
			}
		}
	}

	allstart := time.Now()
	cwg := sync.WaitGroup{}
	force := cm.forceStageAll.Swap(false)
	staged, skipped := 0, 0
	stage := func(cluster, rel string) {
		if cm.stageIfChanged(w, cluster, rel, path, force, &cwg) {
			staged++
		} else {
			skipped++
		}
	}
	// Add specific files without using AddGlob
	for _, name := range clusterList {
		dirPath := filepath.Join(path, name)
		files, err := os.ReadDir(dirPath)
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error reading directory %s: %s", dirPath, err)
			continue
		}

		// Add .toml files
		for _, file := range files {
			// cache.toml is a LOCAL cache of encrypted-secret ciphertext
			// (Cluster.SaveCacheConfig) — not config: nothing downstream reads
			// it from git, and re-encryption can churn its bytes every save.
			// Syncing it bloated .git and starved the monitoring loop (queries
			// stuck in "Sending data"). Never commit it. The extension sweep
			// below would otherwise grab it just for ending in ".toml".
			if file.Name() == "cache.toml" {
				continue
			}
			if filepath.Ext(file.Name()) == ".toml" {
				stage(name, filepath.Join(name, file.Name()))
			}
		}

		// Add apps/*.toml — app deployment configs live in the apps/
		// subdirectory (SaveApp writes <cluster>/apps/<name>.toml), which the
		// top-level scan above does not reach (os.ReadDir is not recursive), so
		// app deployments never reached the git repo and never replicated to
		// the peer. Stage them so a cluster's apps sync like its other config.
		// (Proper fix — fold apps into the cluster config, issue #1573.)
		if appFiles, err := os.ReadDir(filepath.Join(dirPath, "apps")); err == nil {
			for _, file := range appFiles {
				if filepath.Ext(file.Name()) == ".toml" {
					stage(name, filepath.Join(name, "apps", file.Name()))
				}
			}
		}

		// queryrules.json, clusterstate.json and secret_store.json (the versions of the
		// secrets, encrypted, #2227) move on config/human timescales (hours+), so stage
		// them every cycle. agents.json is handled separately below — it churns every
		// monitoring cycle and must be throttled.
		for _, jsonFile := range ClusterStagedJSONFiles {
			jsonPath := filepath.Join(name, jsonFile)
			if _, err := os.Stat(filepath.Join(path, jsonPath)); !os.IsNotExist(err) {
				stage(name, jsonPath)
			}
		}

		// agents.json is re-serialized every monitoring cycle (agent load/status),
		// so staging it on every git push dominated .git history (~288 commits/day).
		// BO only needs periodic cores/mem — throttle to once per gitAgentsSyncInterval,
		// except in a forced cycle (the rebuilt index must get it back).
		if cm.shouldStageAgents(name, force) {
			agentsPath := filepath.Join(name, "agents.json")
			if _, err := os.Stat(filepath.Join(path, agentsPath)); !os.IsNotExist(err) {
				stage(name, agentsPath)
			}
		}

		// Add restic.config.bak if it exists (this will store the restic config which is crucial in case of missing restic config)
		if _, err := os.Stat(filepath.Join(path, name, "restic.config.bak")); !os.IsNotExist(err) {
			stage(name, filepath.Join(name, "restic.config.bak"))
		}
	}

	// Add default.toml if it exists
	defaultToml := "default.toml"
	if _, err := os.Stat(filepath.Join(path, defaultToml)); !os.IsNotExist(err) {
		stage("default", defaultToml)
	}

	// the News view counts of the instance (news-views.json, counts only), written by the global
	// save callback at most once a day (server/server_news.go), harvested by the back office
	if _, err := os.Stat(filepath.Join(path, InstanceNewsViewsFile)); !os.IsNotExist(err) {
		stage("default", InstanceNewsViewsFile)
	}

	// Add this instance's config event log (event-changed.<id>.log): peers
	// replicate config changes by replaying it
	// (doc/implementation/config/CONFIG_EVENT_LOG.md) — an unstaged log
	// means events never leave this node. This worker is the push path the
	// ConfigManager queue actually runs.
	if entries, rerr := os.ReadDir(path); rerr == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasPrefix(e.Name(), "event-changed.") || !strings.HasSuffix(e.Name(), ".log") {
				continue
			}
			stage("default", e.Name())
		}
	}

	cwg.Wait()

	cm.logger.Debugf("none", config.ConstLogModGit, "Staged %d changed files (%d unchanged skipped, force=%v) in %s", staged, skipped, force, time.Since(allstart))
	if staged == 0 {
		// Nothing changed since the last push: no commit, no push, no history growth.
		return nil
	}

	if cm.gitManager.CommitManager.IsStopping.Load() {
		cm.logger.Info("none", config.ConstLogModGit, "CommitManager is stopping, cancelling commit")
		return nil
	}

	// Commit the changes
	commitStart := time.Now()
	_, err = w.Commit("Update configuration", &git.CommitOptions{
		Author: &git_obj.Signature{
			Name: "Replication Manager",
			When: time.Now(),
		},
	})
	cm.logger.Debugf("none", config.ConstLogModGit, "Commit took: %s", time.Since(commitStart))

	if err != nil && !errors.Is(err, git.ErrEmptyCommit) {
		cm.logger.Errorf("none", config.ConstLogModGit, "Git error: cannot commit: %s", err)
		return err
	}

	// Push changes. Context-bounded (mirrors the FetchContext above) so a hung
	// network push cannot block forever — an unbounded Push was a shutdown/hang
	// risk (the final push on SIGINT could stall the whole stop).
	pushStart := time.Now()
	pushCtx, pushCancel := context.WithTimeout(context.Background(), 120*time.Second)
	err = r.PushContext(pushCtx, &git.PushOptions{Auth: auth})
	pushCancel()
	cm.logger.Debugf("none", config.ConstLogModGit,
		"Push took: %s", time.Since(pushStart))

	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		if errors.Is(err, transport.ErrAuthenticationRequired) {
			cm.RotateGitAccessToken(conf)
		} else {
			cm.logger.Errorf("none", config.ConstLogModGit, "Git error: cannot push: %s", err)
		}
	}

	if errors.Is(err, git.NoErrAlreadyUpToDate) {
		err = nil
	}
	if err == nil {
		cm.promoteStagedHashes() // the remote holds this content now
	} else {
		cm.pendingHash = make(map[string]string) // retry the same files next cycle
	}
	return err
}

func (cm *ConfigManager) CountAllCommits(conf *config.Config) (int, error) {
	mainPath := conf.WorkingDir

	// Open the repository
	r, err := git.PlainOpen(mainPath)
	if err != nil {
		return 0, fmt.Errorf("failed to open repository at %s: %w", mainPath, err)
	}

	fetchErr := r.Fetch(&git.FetchOptions{Force: true, Auth: &git_https.BasicAuth{Username: conf.GitUsername, Password: conf.GetDecryptedValue("git-acces-token")}})
	if fetchErr != nil && !errors.Is(fetchErr, git.NoErrAlreadyUpToDate) {
		cm.logger.Warnf("none", config.ConstLogModGit, "CountAllCommits: fetch failed, counting local commits only: %v", fetchErr)
	}

	commitIter, err := r.Log(&git.LogOptions{All: true})
	if err != nil {
		return 0, fmt.Errorf("failed to get commit iterator: %w", err)
	}

	commitCount := 0
	// Count commits for this branch/tag
	err = commitIter.ForEach(func(c *git_obj.Commit) error {
		commitCount++
		return nil
	})

	return commitCount, nil
}

func (cm *ConfigManager) ShallowClone(conf *config.Config) error {
	url := conf.GitUrl
	tok := conf.GetDecryptedValue("git-acces-token")
	user := conf.GitUsername
	path := conf.WorkingDir

	auth := &git_https.BasicAuth{
		Username: user, // Can be any non-empty string
		Password: tok,
	}

	clonestart := time.Now()

	// Perform shallow clone for better performance
	_, err := git.PlainClone(path, false, &git.CloneOptions{
		URL:               url,
		RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
		Auth:              auth,
		Depth:             1, // Shallow clone
		NoCheckout:        true,
	})

	cm.logger.Debugf("none", config.ConstLogModGit, "Shallow clone took: %s", time.Since(clonestart))
	if err == nil {
		cm.ForceFullStage() // fresh checkout: re-stage everything on the next push
	}
	return err
}

func (cm *ConfigManager) RotateGitAccessToken(conf *config.Config) error {
	if conf.Cloud18GitProjects() || conf.Cloud18 {
		// registered through Cloud18 (#2159), with project tokens or the old way: the server owns
		// the tokens (its renewal, and on a refused token the automatic re-registration through the
		// Cloud18 realm); here it is only asked to run, outside the push. Never GitLab's password
		// grant for a Cloud18 instance
		if cm.OnCloud18GitTokenRefused == nil {
			return config.ErrCloud18GitTokenLost
		}
		go cm.OnCloud18GitTokenRefused(conf)
		return nil
	}
	acces_tok, err := githelper.GetGitLabTokenBasicAuth(conf.Cloud18GitUser, conf.GetDecryptedValue("cloud18-gitlab-password"), conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlDbg))
	if err != nil {
		cm.logger.Errorf("none", config.ConstLogModGit, "Error getting GitLab token: %v", err)
		conf.Cloud18 = false
		return err
	}

	// the instance's own token name (its arbitration unique id): the peers of a pair share the URI
	// and must never find, rotate or revoke each other's token (#2528)
	tokenName := conf.GetInstancePATName()
	personal_access_token, _ := githelper.GetGitLabTokenOAuth(acces_tok, tokenName, conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlDbg))
	if personal_access_token == "" {
		personal_access_token, err = githelper.CreatePersonalAccessTokenCSRF(conf.Cloud18GitUser, conf.GetDecryptedValue("cloud18-gitlab-password"), tokenName)
		if err != nil {
			cm.logger.Errorf("none", config.ConstLogModGit, "Error creating personal access token: %v", err)
			return err
		}
	}

	if err := conf.PersonalGitTokenRefused(); err != nil {
		return err
	}
	var Secrets config.Secret
	Secrets.Value = personal_access_token
	Secrets.OldValue = conf.Secrets.Get("git-acces-token").Value
	conf.GitAccesToken = personal_access_token
	conf.Secrets.Set("git-acces-token", Secrets)

	return nil
}

func LogPanic(clogger *config.LogrusWrapper, component, cluster string, module int) {
	if r := recover(); r != nil {
		clogger.Logger.WithFields(logrus.Fields{
			"cluster":    cluster,
			"module":     config.GetTagsForLog(module),
			"component":  component,
			"panic":      fmt.Sprintf("%v", r),
			"panic_type": fmt.Sprintf("%T", r),
			"stacktrace": string(debug.Stack()),
		}).Error("Recovered panic in manager worker")
	}
}
