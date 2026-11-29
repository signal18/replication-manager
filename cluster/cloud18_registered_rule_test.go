// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// A registration (or an unregistration) made after the start: the cluster's own config copy still
// says "not registered", but its checks read the server's rule, so CINF0001 resolves on the next
// tick with no restart, and the unregistration opens it again.
func TestCloud18RegisteredReadsTheServersRule(t *testing.T) {
	server := &config.Config{Secrets: config.NewSecrets(nil)}
	cl := &Cluster{Name: "c1", Conf: &config.Config{Secrets: config.NewSecrets(nil)},
		ServerGlobals: &ServerGlobals{Cloud18Registered: server.Cloud18RegistrationActive}}
	cl.SecurityStateMachine = new(state.StateMachine)
	cl.SecurityStateMachine.Init()
	tick := func() bool {
		cl.SecurityStateMachine.ClearState()
		cl.assertDomainObservabilityStates()
		cl.SecurityStateMachine.ClearState()
		return cl.SecurityStateMachine.IsInState("CINF0001@security")
	}
	if !tick() {
		t.Fatal("not registered: no CINF0001")
	}
	// the registration, on the server's config only
	server.Cloud18, server.Cloud18GitUser = true, "admin@acme.example"
	server.Secrets.Set("git-acces-token", config.Secret{Value: "glpat-project"})
	if tick() {
		t.Fatal("registered on the server: the cluster still opens CINF0001")
	}
	if !cl.cloud18Registered() {
		t.Fatal("the cluster's registration check does not follow the server")
	}
	// the unregistration
	server.Cloud18 = false
	if !tick() {
		t.Fatal("unregistered: CINF0001 not open again")
	}
	// no server (a cluster alone): its own config
	cl.ServerGlobals = nil
	if cl.cloud18Registered() {
		t.Fatal("a cluster without a server and not registered says registered")
	}
}
