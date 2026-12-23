// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// ErrCertNotLoaded is returned by the secret sink when the cluster's OpenSVC p12 could not be
// loaded: the agent is not called, and the store-behind state names this cause instead of a TLS
// error after a timeout.
var ErrCertNotLoaded = errors.New("OpenSVC cluster certificate not loaded (WARN0099)")

// Store is an OpenSVC `sec` object as a write-only copy sink (credstore.StoreWriter): the
// cluster's env secret, or the server level's system/sec/repman reached through the cluster's
// agent (Prefixed: the key then holds the instance's name, keyed by the item's Path).
type Store struct {
	Namespace string
	Object    string
	// Prefixed: the key written is <item.Path>_<item.Key> (a server entry), else item.Key.
	Prefixed bool
	// Connect is the cluster's connection to its agent, made at each call.
	Connect func() opensvc.Collector
	// CertNotLoaded reports that the agent cannot be reached for want of a client certificate
	// (the collector-API mode uses none), read after the connection recorded its load.
	CertNotLoaded func() bool
	// Timeout is the store timeout of the drift read.
	Timeout func() credstore.Timeout
	// Log is the orchestrator module's logger: keys, never values (F10).
	Log func(level string, format string, args ...interface{})
}

// compile-time check: Store is a credstore.StoreWriter.
var _ credstore.StoreWriter = (*Store)(nil)

// ReadCurrent reads the value the agent holds for key, for the WARN0275 drift reconciliation
// only, never as a Chain source (rule 7). A v2 agent has no key read: it returns ok=false, so a
// v2 drift is seen at the next rotation. The read is bounded by the store timeout (F2).
func (s *Store) ReadCurrent(key string) (value string, ok bool, err error) {
	if s.Prefixed {
		return "", false, orchestrators.ErrPrefixedReadCurrent
	}
	svc := s.Connect()
	if s.CertNotLoaded() {
		return "", false, ErrCertNotLoaded
	}
	if !svc.IsV3() {
		return "", false, nil
	}
	ctx, cancel := orchestrators.CallContext(context.Background(), s.Timeout())
	defer cancel()
	b, err := svc.GetSecretKeyValueV3Ctx(ctx, s.Namespace, s.Object, key)
	if err != nil {
		return "", false, err
	}
	return string(b), true, nil
}

// WriteAll writes each item's value into the secret and returns the items it could not write
// (the queue requeues them) with the first error. The whole call is ONE budget: a context
// derived from ctx with the store timeout, passed down to every HTTP request, so N items against
// a dead agent end within one timeout, not 3·N (the remaining items fail at once and are
// requeued). Before it overwrites a key whose value changed, it copies the current value to
// <KEY>_OLD (one-deep history; v3 only, since it needs a read). The value is plain, as the agent
// needs it, and never reaches a log (F10).
func (s *Store) WriteAll(ctx context.Context, items []credstore.StoreItem, timeout credstore.Timeout) ([]credstore.StoreItem, error) {
	return s.WriteWith(ctx, s.Connect(), items, timeout)
}

// WriteWith is WriteAll on a given agent client. It is the ONLY writer of the secret's keys
// that keeps <KEY>_OLD: a caller that wrote the key itself first (the rotation did) left the
// queue nothing to save, the old value was already gone (#2356).
func (s *Store) WriteWith(ctx context.Context, svc opensvc.Collector, items []credstore.StoreItem, timeout credstore.Timeout) ([]credstore.StoreItem, error) {
	if s.CertNotLoaded() {
		// no client certificate: every call would fail on TLS after its timeout
		return items, ErrCertNotLoaded
	}
	v3 := svc.IsV3()
	bctx, cancel := orchestrators.CallContext(ctx, timeout)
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
		key, val := orchestrators.StoreKey(s.Prefixed, it), it.Version.Value
		if v3 && !strings.HasSuffix(key, orchestrators.OldKeySuffix) {
			b, rerr := svc.GetSecretKeyValueV3Ctx(bctx, s.Namespace, s.Object, key)
			var se *opensvc.StatusError
			if rerr != nil && !(errors.As(rerr, &se) && se.StatusCode == http.StatusNotFound) && bctx.Err() == nil {
				// the key is written without its rollback copy: say so (#2357 review), the key
				// only, never a value (F10); an absent key has nothing to keep
				s.Log(config.LvlWarn, "Orchestrator secret %s/sec/%s: %s read before write failed, writing without %s%s: %s", s.Namespace, s.Object, key, key, orchestrators.OldKeySuffix, rerr)
			}
			if rerr == nil {
				old := string(b)
				skip, writeOld := orchestrators.OldAndSkip(key, val, old, true)
				if skip {
					continue // already current: no redundant write, no _OLD
				}
				if writeOld {
					// best effort: the _OLD slot must never block the current write
					if oerr := svc.CreateSecretKeyValueCtx(bctx, s.Namespace, s.Object, key+orchestrators.OldKeySuffix, old); oerr != nil {
						// the key is still written below; the rollback copy is what is lost: say so,
						// the key only, never a value (F10)
						s.Log(config.LvlWarn, "Orchestrator secret %s/sec/%s: %s%s not written, the superseded value is not kept: %s", s.Namespace, s.Object, key, orchestrators.OldKeySuffix, oerr)
					}
				}
			}
		}
		// v3: the same call as the namespace creation; v2: the v2 key API
		werr := svc.CreateSecretKeyValueCtx(bctx, s.Namespace, s.Object, key, val)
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
