// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// Orchestrator credential copy as a StoreWriter (#2356, follow-up #2227).
//
// Before #2356 the OpenSVC `sec` object and the Kubernetes Secret were written by bespoke
// provisioning code (CreateSecretKeyValue*, k8sPatchSecretValues) with their own WARN0275
// retry loop, outside the version queue that drives the Vault entries. This unifies the write
// side: the orchestrator secret is a write-only StoreWriter the same bounded/timeout/requeue
// queue (T18) drives. It does NOT reverse CREDENTIAL_STORES.md rule 7 — the orchestrator stays
// a consumer, never a Chain source. ReadCurrent exists only for the WARN0275 drift
// reconciliation (the drift is observed, never trusted as a source: F5).

// orchestratorEnvObject is the cluster's shared secret object the orchestrator layer keeps
// (the OpenSVC `sec` named "env", the Kubernetes Secret).
const orchestratorEnvObject = "env"

// oldKeySuffix gives the flat orchestrator secret a one-deep history: during a rotation the
// superseded value is copied to <KEY>_OLD before <KEY> takes the new value. Bounded on purpose
// (F4/T18): only _OLD, never _OLD_1/_2. It covers the rotation transition window (a consumer or
// replica still on the previous password reads <KEY>_OLD) and gives a cheap rollback, the way
// the config versions its starting value.
const oldKeySuffix = "_OLD"

// orchestratorOldAndSkip is the one-deep history + unchanged-skip rule, shared by both sinks so
// it lives in one place (#2356). For a key whose current stored value is curVal (curKnown says
// whether it could be read), it reports whether to skip the write entirely (the agent is
// already current) and whether to first copy curVal to <KEY>_OLD. A key that is itself an _OLD
// slot is never given its own _OLD.
func orchestratorOldAndSkip(key, newVal, curVal string, curKnown bool) (skip, writeOld bool) {
	if !curKnown || strings.HasSuffix(key, oldKeySuffix) {
		return false, false
	}
	if curVal == newVal {
		return true, false
	}
	return false, curVal != ""
}

// orchestratorCallContext bounds one orchestrator call by the store timeout (a safe default when
// unset), under the caller's context: the HTTP request itself carries the deadline, so a dead
// agent ends the call, no goroutine is left behind, and a timed-out write cannot land later (F2,
// T18). Shared by the OpenSVC and Kubernetes sinks.
func orchestratorCallContext(parent context.Context, timeout credstore.Timeout) (context.Context, context.CancelFunc) {
	d := time.Duration(timeout)
	if d <= 0 {
		d = time.Duration(credstore.DefaultStoreWriteTimeout)
	}
	return context.WithTimeout(parent, d)
}

// storeKey is the key an item is written under in the object.
func storeKey(prefixed bool, it credstore.StoreItem) string {
	if prefixed {
		return it.PrefixedKey()
	}
	return it.Key
}

// orchestratorStore is a cluster's orchestrator secret as a write-only copy sink: the version
// queue drives WriteAll; ReadCurrent serves the WARN0275 drift reconciliation only (rule 7).
type orchestratorStore interface {
	credstore.StoreWriter
	ReadCurrent(key string) (value string, ok bool, err error)
}

// orchestratorStoreEntry is the reserved version-queue entry whose writer is the cluster's
// orchestrator secret — not a user-configurable Vault entry (the sponsor cannot turn it off).
const orchestratorStoreEntry = "orchestrator"

// orchestratorStoreWriter returns the sink for the cluster's orchestrator, or nil when the
// cluster is not orchestrated by OpenSVC or Kubernetes (localhost/onpremise/slapos have no
// shared secret object to copy a credential into).
func (cluster *Cluster) orchestratorStoreWriter() orchestratorStore {
	orch := cluster.Orchestrator()
	if !orch.Traits().HasSharedSecret {
		return nil
	}
	return orch.SecretStore()
}

// queueOrchestrator queues one env-named credential to the orchestrator sink, so its copy is
// kept current through the same bounded/timeout/requeue queue (T18) as the Vault entries,
// instead of the bespoke per-orchestrator write path. Nothing on a standby monitor, an empty
// value, or a cluster with no orchestrator secret.
func (cluster *Cluster) queueOrchestrator(key, value string) {
	if !cluster.IsActive() || value == "" {
		return
	}
	if cluster.orchestratorStoreWriter() == nil {
		return
	}
	cluster.storeQueue().Push(credstore.StoreItem{Entry: orchestratorStoreEntry, Key: key, Version: cluster.selfVersion(value)})
	cluster.startSecretStores()
}

// errPrefixedReadCurrent: a server entry's writer keys each item by its Path; the drift read
// takes a bare key, so it is the cluster sink's only.
var errPrefixedReadCurrent = errors.New("the drift read is the cluster's env secret's only, not a server store's")

// errServerStoreOrchestrator: the cluster a server entry names is not on that entry's
// orchestrator.
var errServerStoreOrchestrator = errors.New("the cluster named by the server credential store is not on its orchestrator")

// ServerOrchestratorStore is a server credential store of plugin (secret_kv-opensvc or
// secret_kv-kubernetes) reached through this cluster's connection: the OpenSVC secret
// system/sec/repman, or the Kubernetes Secret repman-system in namespace. Each item is written
// under <item.Path>_<item.Key>, the Path being the instance's name (config.
// ServerOrchestratorKeyPrefix). The server secrets never enter the cluster's own env secret,
// its queue or its states: the server level drives this writer.
func (cluster *Cluster) ServerOrchestratorStore(plugin, namespace string) (credstore.StoreWriter, error) {
	switch plugin {
	case config.ConstSecretKvPluginOpenSVC, config.ConstSecretKvPluginKubernetes:
		// the backend of the cluster writes its own plugin's store (ServerSecretStore)
		w, err := cluster.serviceOrchestrator().ServerSecretStore(plugin, namespace)
		if errors.Is(err, ErrOrchestratorNotSupported) {
			return nil, errServerStoreOrchestrator
		}
		return w, err
	}
	return nil, fmt.Errorf("plugin %s does not write through an orchestrator", plugin)
}

// initCredential is a key of the cluster's orchestrator secret a container logs in to
// replication-manager with, and the value it must hold now.
type initCredential struct {
	key, value string
	// onlyIfPresent: repaired where the provisioning put it, never added (a service whose
	// definition does not map it would get a key nobody reads)
	onlyIfPresent bool
}

// initCredentials are the logins of the cluster's orchestrator secret:
//   - the init containers' admin login, OpenSVC REPLICATION_MANAGER_PASSWORD
//     (seedOrchestratorPasswords), Kubernetes REPMAN_AUTH_HEADER (k8sAPIAuthHeaderValue);
//   - the cluster's jobs key, JOBS_API_KEY (GetJobsKey), which the jobs containers log in with
//     and which a definition maps only once the secret holds it (openSVCPublishJobsKey).
func (cluster *Cluster) initCredentials() []initCredential {
	return cluster.serviceOrchestrator().InitCredentials()
}

// jobsKeyCredential is the jobs key every backend with an init login adds to its list
// (InitCredentials).
func (cluster *Cluster) jobsKeyCredential() initCredential {
	return initCredential{key: "JOBS_API_KEY", value: cluster.GetJobsKey()}
}

// checkInitCredentials repairs the logins of the cluster's orchestrator secret
// (initCredentials) once each time this monitor becomes active: each key is read
// (ReadCurrent, bounded by the store timeout) and one that differs from the current value, or a
// jobs key that is missing, is queued to the orchestrator writer (queueOrchestrator: its own
// goroutine and timeout, <KEY>_OLD kept, behind state and retry on a failed write). Until then an
// admin password changed elsewhere (a rotation, the global settings, another release) left every
// init container failing its login: no config fetched, the database started on its old files.
// The read runs in a goroutine, never on the tick; an unanswered read is tried again every
// secret-kv-retry-interval. No value is logged (F10).
func (cluster *Cluster) checkInitCredentials() {
	c := &cluster.secretKv
	if c.initChecked.Load() || cluster.orchestratorStoreWriter() == nil {
		return
	}
	retry := time.Duration(cluster.Conf.SecretKvRetryInterval) * time.Second
	if retry <= 0 {
		retry = time.Minute
	}
	if time.Since(time.Unix(c.initTried.Load(), 0)) < retry || !c.initChecking.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer c.initChecking.Store(false)
		if cluster.repairInitCredentials(cluster.orchestratorStoreWriter()) {
			c.initChecked.Store(true)
		} else {
			c.initTried.Store(time.Now().Unix())
		}
	}()
}

// repairInitCredentials reads each init credential from w and queues those to repair. It returns
// whether every read got an answer (an absent key or secret is an answer).
func (cluster *Cluster) repairInitCredentials(w orchestratorStore) bool {
	answered := true
	for _, ic := range cluster.initCredentials() {
		if ic.value == "" {
			continue
		}
		cur, present, err := w.ReadCurrent(ic.key)
		if err != nil {
			if !orchestratorAbsent(err) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Cannot read %s of the orchestrator secret of %s, read again later: %s", ic.key, cluster.Name, err)
				answered = false
				continue
			}
			present = false
		}
		switch {
		case present && cur == ic.value:
			continue
		case !present && ic.onlyIfPresent:
			continue
		}
		what := "differs from the current one"
		if !present {
			what = "is missing"
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Orchestrator secret of %s: %s %s, written again", cluster.Name, ic.key, what)
		cluster.queueOrchestrator(ic.key, ic.value)
	}
	return answered
}

// orchestratorAbsent: the error of a read says the secret or the key does not exist (OpenSVC 404,
// Kubernetes NotFound): an answer, nothing to read.
func orchestratorAbsent(err error) bool {
	var se *opensvc.StatusError
	return (errors.As(err, &se) && se.StatusCode == http.StatusNotFound) || apierrors.IsNotFound(err)
}
