// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
)

// #2642: the failover state of a provisioning is released once, on every way out.
func TestHoldFailoverStateReleasedOnce(t *testing.T) {
	cl, _, _ := newDispatchTestCluster(t, config.ConstOrchestratorOpenSVC)
	release := cl.holdFailoverState()
	if !cl.StateMachine.IsInFailover() {
		t.Fatal("holdFailoverState did not set the failover state")
	}
	release()
	if cl.StateMachine.IsInFailover() {
		t.Fatal("the release did not remove the failover state")
	}
	// another operation (a failover, a switchover) sets it after the release: the deferred
	// release of the provisioning must not remove it
	cl.StateMachine.SetFailoverState()
	release()
	if !cl.StateMachine.IsInFailover() {
		t.Fatal("a second release removed a failover state another operation set")
	}
}

// A panic between the set and the release leaves no failover state: the HTTP server recovers
// the panic of a provisioning called by the API, and the process lives on.
func TestHoldFailoverStateReleasedOnPanic(t *testing.T) {
	cl, _, _ := newDispatchTestCluster(t, config.ConstOrchestratorOpenSVC)
	func() {
		defer func() { recover() }()
		release := cl.holdFailoverState()
		defer release()
		panic("provisioning bug")
	}()
	if cl.StateMachine.IsInFailover() {
		t.Fatal("the failover state stayed after a panic")
	}
}

// A full provisioning whose database never answers (WaitDatabaseCanConn) returns its error,
// releases its failover state, and leaves ErrProvisionStopped naming the server; the next
// provisioning that reaches its end clears it, and leaves no failover state either.
func TestProvisionServicesDatabaseNeverAnswers(t *testing.T) {
	cl, server, orch := newDispatchTestCluster(t, config.ConstOrchestratorOpenSVC)
	// one tick of one second: WaitDatabaseCanConn gives up after it
	cl.Conf.MonitoringTicker = 1
	cl.Conf.MonitorWaitRetry = 1
	err := cl.ProvisionServices()
	if err == nil || !strings.Contains(err.Error(), server.URL) {
		t.Fatalf("ProvisionServices: %v, want the error naming %s, which never answered", err, server.URL)
	}
	if len(orch.calls) != 1 || orch.calls[0] != "ProvisionDatabaseService" {
		t.Fatalf("calls = %v, want the database provisioned", orch.calls)
	}
	if cl.StateMachine.IsInFailover() {
		t.Fatal("the failover state of the failed provisioning was left behind: the monitor skips the cluster (#2642)")
	}
	reason := cl.provisionStopped.Load()
	if reason == nil || !strings.Contains(*reason, server.URL) {
		t.Fatalf("provisionStopped = %v, want the reason naming %s", reason, server.URL)
	}
	if !cl.StateMachine.IsInState(ErrProvisionStopped) {
		t.Fatalf("%s not open after a provisioning that stopped before its end", ErrProvisionStopped)
	}
	// re-asserted every tick while kept
	cl.StateMachine.ClearState()
	cl.checkProvisionStopped()
	if !cl.StateMachine.CurState.Search(ErrProvisionStopped) {
		t.Fatalf("%s not re-asserted by the tick", ErrProvisionStopped)
	}

	// the database answers now: the provisioning reaches its end and clears the state
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server.Conn = sqlx.NewDb(db, "sqlmock")
	if err := cl.ProvisionServices(); err != nil {
		t.Fatalf("ProvisionServices with the database answering: %v", err)
	}
	if cl.StateMachine.IsInFailover() {
		t.Fatal("the failover state of the provisioning was left behind")
	}
	if cl.provisionStopped.Load() != nil {
		t.Fatal("a provisioning that reached its end kept the state of the one before")
	}
	cl.StateMachine.ClearState()
	cl.checkProvisionStopped()
	if cl.StateMachine.CurState.Search(ErrProvisionStopped) {
		t.Fatalf("%s still asserted after a provisioning that reached its end", ErrProvisionStopped)
	}
}

// An unprovision clears the state of a provisioning that stopped before its end.
func TestUnprovisionClearsProvisionStopped(t *testing.T) {
	cl, _, _ := newDispatchTestCluster(t, config.ConstOrchestratorOpenSVC)
	cl.setProvisionStopped("Connections to databases failure: db1:3306 did not answer within 1 monitoring ticks")
	cl.Conf.MonitoringTicker = 1
	cl.Conf.MonitorWaitRetry = 1
	cl.Unprovision()
	if cl.provisionStopped.Load() != nil {
		t.Fatal("the unprovision kept the state of the provisioning that stopped")
	}
	if cl.StateMachine.IsInFailover() {
		t.Fatal("the unprovision left its failover state")
	}
}

// InitDatabaseService releases its failover state on an error of the orchestrator too.
func TestInitDatabaseServiceErrorReleasesFailoverState(t *testing.T) {
	cl, server, _ := newDispatchTestCluster(t, config.ConstOrchestratorOpenSVC)
	failing := &failingProvisionOrchestrator{recordingOrchestrator: newRecordingOrchestrator(config.ConstOrchestratorOpenSVC)}
	failing.unsupportedOrchestrator.orch = failing
	cl.Orchestrators = map[string]Orchestrator{config.ConstOrchestratorOpenSVC: failing}
	if err := cl.InitDatabaseService(server); err == nil {
		t.Fatal("InitDatabaseService: no error, want the orchestrator's")
	}
	if cl.StateMachine.IsInFailover() {
		t.Fatal("the failover state of a failed provision was left behind")
	}
}

// failingProvisionOrchestrator answers every database provisioning with an error.
type failingProvisionOrchestrator struct {
	*recordingOrchestrator
}

func (o *failingProvisionOrchestrator) Provision(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.recordingOrchestrator.Provision(d)
	}
	o.record("ProvisionDatabaseService")
	return errors.New("the service could not be created")
}
