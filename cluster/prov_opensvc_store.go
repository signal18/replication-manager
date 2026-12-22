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

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
)

// openSVCStore is an OpenSVC `sec` object as a write-only copy sink (credstore.StoreWriter):
// the cluster's env secret, or the server level's system/sec/repman reached through this
// cluster's agent (keyPrefix then holds the instance's name, keyed by the item's Path).
type openSVCStore struct {
	cluster   *Cluster
	namespace string
	object    string
	// prefixed: the key written is <item.Path>_<item.Key> (a server entry), else item.Key
	prefixed bool
}

func (cluster *Cluster) openSVCStore() *openSVCStore {
	return &openSVCStore{cluster: cluster, namespace: cluster.Name, object: orchestratorEnvObject}
}

// certNotLoaded reports that the agent cannot be reached for want of a client certificate (the
// collector-API mode uses none).
func (s *openSVCStore) certNotLoaded() bool {
	return !s.cluster.Conf.ProvOpensvcUseCollectorAPI && s.cluster.openSVCCertFailed()
}

// ReadCurrent reads the value the agent holds for key, for the WARN0275 drift reconciliation
// only — never as a Chain source (rule 7). A v2 agent has no key read: it returns ok=false, so
// a v2 drift is seen at the next rotation. The read is bounded by the store timeout (F2).
func (s *openSVCStore) ReadCurrent(key string) (value string, ok bool, err error) {
	if s.prefixed {
		return "", false, errPrefixedReadCurrent
	}
	svc := s.cluster.OpenSVCConnect()
	if s.certNotLoaded() {
		return "", false, errOpenSVCCertNotLoaded
	}
	if !svc.IsV3() {
		return "", false, nil
	}
	ctx, cancel := orchestratorCallContext(context.Background(), s.cluster.storeTimeout())
	defer cancel()
	b, err := svc.GetSecretKeyValueV3Ctx(ctx, s.namespace, s.object, key)
	if err != nil {
		return "", false, err
	}
	return string(b), true, nil
}

// WriteAll writes each item's value into the cluster's env secret and returns the items it
// could not write (the queue requeues them) with the first error. The whole call is ONE budget:
// a context derived from ctx with the store timeout, passed down to every HTTP request, so N
// items against a dead agent end within one timeout, not 3·N (the remaining items fail at once
// and are requeued). Before it overwrites a key whose value changed, it copies the current value
// to <KEY>_OLD (one-deep history; v3 only, since it needs a read). The value is plain, as the
// agent needs it, and never reaches a log (F10).
func (s *openSVCStore) WriteAll(ctx context.Context, items []credstore.StoreItem, timeout credstore.Timeout) ([]credstore.StoreItem, error) {
	return s.writeWith(ctx, s.cluster.OpenSVCConnect(), items, timeout)
}

// writeWith is WriteAll on a given agent client. It is the ONLY writer of the env secret's keys
// that keeps <KEY>_OLD: a caller that wrote the key itself first (the rotation did) left the
// queue nothing to save, the old value was already gone (seen on dev4, #2356).
func (s *openSVCStore) writeWith(ctx context.Context, svc opensvc.Collector, items []credstore.StoreItem, timeout credstore.Timeout) ([]credstore.StoreItem, error) {
	if s.certNotLoaded() {
		// no client certificate: every call would fail on TLS after its timeout
		return items, errOpenSVCCertNotLoaded
	}
	v3 := svc.IsV3()
	bctx, cancel := orchestratorCallContext(ctx, timeout)
	defer cancel()
	var failed []credstore.StoreItem
	var firstErr error
	for i, it := range items {
		if err := bctx.Err(); err != nil {
			// budget spent or caller cancelled: requeue the rest without calling the agent
			failed = append(failed, items[i:]...)
			if firstErr == nil {
				firstErr = fmt.Errorf("orchestrator write stopped before %s: %w", it.Key, err)
			}
			return failed, firstErr
		}
		key, val := storeKey(s.prefixed, it), it.Version.Value
		if v3 && !strings.HasSuffix(key, oldKeySuffix) {
			b, rerr := svc.GetSecretKeyValueV3Ctx(bctx, s.namespace, s.object, key)
			var se *opensvc.StatusError
			if rerr != nil && !(errors.As(rerr, &se) && se.StatusCode == http.StatusNotFound) && bctx.Err() == nil {
				// the key is written without its rollback copy: say so (#2357 review), the key
				// only, never a value (F10); an absent key has nothing to keep
				s.cluster.LogModulePrintf(s.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Orchestrator secret %s/sec/%s: %s read before write failed, writing without %s%s: %s", s.namespace, s.object, key, key, oldKeySuffix, rerr)
			}
			if rerr == nil {
				old := string(b)
				skip, writeOld := orchestratorOldAndSkip(key, val, old, true)
				if skip {
					continue // already current: no redundant write, no _OLD
				}
				if writeOld {
					// best effort: the _OLD slot must never block the current write
					if oerr := svc.CreateSecretKeyValueCtx(bctx, s.namespace, s.object, key+oldKeySuffix, old); oerr != nil {
						// the key is still written below; the rollback copy is what is lost: say so,
						// the key only, never a value (F10)
						s.cluster.LogModulePrintf(s.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Orchestrator secret %s/sec/%s: %s%s not written, the superseded value is not kept: %s", s.namespace, s.object, key, oldKeySuffix, oerr)
					}
				}
			}
		}
		// v3: the same call prov_opensvc.go uses (openSVCCreateMapsV3); v2: the v2 key API
		werr := svc.CreateSecretKeyValueCtx(bctx, s.namespace, s.object, key, val)
		if werr != nil {
			failed = append(failed, it)
			if firstErr == nil {
				// the key, never the value (F10)
				firstErr = fmt.Errorf("orchestrator write %s: %w", key, werr)
			}
		}
	}
	return failed, firstErr
}

// compile-time check: openSVCStore is a credstore.StoreWriter.
var _ credstore.StoreWriter = (*openSVCStore)(nil)

// seedOrchestratorPasswords writes the provisioning's password keys of the env secret through
// the store writer (#2356): REPLICATION_MANAGER_PASSWORD (the admin API password, copied to the
// orchestrator secret only, never to the Chain/Vault, rule 6), MYSQL_ROOT_PASSWORD and
// SHARDPROXY_ROOT_PASSWORD. A reprovision over an existing secret keeps the superseded value in
// <KEY>_OLD, as a rotation does. The database and proxy passwords then go to the stores as a
// version (reportOrchestratorSecret). It returns the error of each key it could not write.
func (cluster *Cluster) seedOrchestratorPasswords(svc opensvc.Collector) map[string]error {
	values := []struct{ key, value string }{
		{"REPLICATION_MANAGER_PASSWORD", cluster.GetAPIUsers()["admin"].Password},
		{"MYSQL_ROOT_PASSWORD", cluster.GetDbPass()},
		{"SHARDPROXY_ROOT_PASSWORD", cluster.GetShardPass()},
	}
	items := make([]credstore.StoreItem, 0, len(values))
	for _, kv := range values {
		// written even when empty, as before: a service template may reference the key
		items = append(items, credstore.StoreItem{Entry: orchestratorStoreEntry, Key: kv.key, Version: cluster.selfVersion(kv.value)})
	}
	// one budget for the three keys, as a queue pass (#2357 review)
	failed, err := cluster.openSVCStore().writeWith(context.Background(), svc, items, cluster.storeTimeout())
	errs := make(map[string]error)
	for _, it := range failed {
		errs[it.Key] = err
	}
	for _, kv := range values {
		if _, ko := errs[kv.key]; ko {
			// not written: the version queue retries it, as it does a Vault entry; the direct
			// write it replaced was followed by an unconditional queue push (#2357 review)
			cluster.queueOrchestrator(kv.key, kv.value)
			continue
		}
		if kv.key != "REPLICATION_MANAGER_PASSWORD" {
			cluster.reportOrchestratorSecret("env", kv.key, kv.value)
		}
	}
	return errs
}
