package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/signal18/replication-manager/config"
	"github.com/sirupsen/logrus"
)

// allowLoopbackGit lets the test reach its local git server: the server package guards every git
// client against internal addresses (ssrf.go), loopback included.
func allowLoopbackGit(t *testing.T) {
	gitclient.InstallProtocol("http", githttp.DefaultClient)
	t.Cleanup(func() { gitclient.InstallProtocol("http", githttp.NewClient(safeGitHTTPClient)) })
}

func TestPullRetrySpacing(t *testing.T) {
	var p pullRetry
	// tries after each failure: 1, 2, 4, then every 8 cycles
	for i, want := range []int{1, 2, 4, 8, 8} {
		if got := p.failed(); got != want {
			t.Fatalf("failure %d: next try in %d cycles, want %d", i+1, got, want)
		}
		skipped := 0
		for !p.due() {
			skipped++
		}
		if skipped != want-1 {
			t.Fatalf("failure %d: %d cycles skipped, want %d", i+1, skipped, want-1)
		}
	}
	p.succeeded()
	if !p.due() {
		t.Fatal("a success must reset the spacing")
	}
}

// A standby (it never pushes) whose pull token is refused asks the token renewal from its pull, and
// reports the refusal as an error state (GERR003), not a warning.
func TestSyncPullRepoAuthRefusedAsksRenewalOnStandby(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer srv.Close()
	allowLoopbackGit(t)

	var renewals atomic.Int32
	old := pullTokenRenewal
	pullTokenRenewal = func(*ReplicationManager, *config.Config) { renewals.Add(1) }
	defer func() { pullTokenRenewal = old }()

	cm := newGitSupervisionTestConfigManager(t)
	repman := &ReplicationManager{
		Conf:          &config.Config{Cloud18: true, GitUrlPull: srv.URL + "/pull.git", GitUsername: "u"},
		ConfigManager: cm,
		Logrus:        logrus.New(),
		Status:        ConstMonitorStandby,
	}
	repman.InitAlertStateMachine()

	err := repman.syncPullRepo(filepath.Join(t.TempDir(), ".pull"))
	if err == nil {
		t.Fatal("want the refused pull reported")
	}
	if renewals.Load() != 1 {
		t.Fatalf("renewal asked %d times, want 1 (err %v)", renewals.Load(), err)
	}
	cm.UpdateGitOperationStatus("pull", err)
	repman.ProduceGitSupervisionStates()
	repman.ProcessAlertStateLifecycle()
	if !repman.StateMachine.IsInState(fmt.Sprintf("%s@git", gitPullErrErrKey)) {
		t.Fatalf("a refused pull token must open %s", gitPullErrErrKey)
	}
}

// A 502 from the git server is a warning (GWARN003) and asks no renewal.
func TestSyncPullRepoServerErrorIsWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer srv.Close()
	allowLoopbackGit(t)

	var renewals atomic.Int32
	old := pullTokenRenewal
	pullTokenRenewal = func(*ReplicationManager, *config.Config) { renewals.Add(1) }
	defer func() { pullTokenRenewal = old }()

	cm := newGitSupervisionTestConfigManager(t)
	repman := &ReplicationManager{
		Conf:          &config.Config{Cloud18: true, GitUrlPull: srv.URL + "/pull.git", GitUsername: "u"},
		ConfigManager: cm,
		Logrus:        logrus.New(),
	}
	repman.InitAlertStateMachine()
	err := repman.syncPullRepo(filepath.Join(t.TempDir(), ".pull"))
	if err == nil || renewals.Load() != 0 {
		t.Fatalf("err=%v renewals=%d, want an error and no renewal", err, renewals.Load())
	}
	cm.UpdateGitOperationStatus("pull", err)
	repman.ProduceGitSupervisionStates()
	repman.ProcessAlertStateLifecycle()
	if !repman.StateMachine.IsInState(fmt.Sprintf("%s@git", gitPullWarnErrKey)) {
		t.Fatalf("a 502 must open %s (err %v)", gitPullWarnErrKey, err)
	}
}
