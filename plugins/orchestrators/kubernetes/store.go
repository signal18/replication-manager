// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kclient "k8s.io/client-go/kubernetes"
)

// Store is a Kubernetes Secret as a write-only copy sink (credstore.StoreWriter, #2356), the twin
// of OpenSVC's for a Kubernetes-orchestrated cluster. Same contract: the version queue drives it,
// it never reads a credential back as a Chain source (CREDENTIAL_STORES.md rule 7), ReadCurrent is
// for the WARN0275 drift reconciliation only, and a rotation keeps a one-deep <KEY>_OLD history.
// The Kubernetes client is context-native, so each call is bounded by the store timeout through the
// context (F2).
type Store struct {
	// Backend is the backend of the call (its settings, its logger, its client seam).
	Backend   *Backend
	Namespace string
	Secret    string
	// Prefixed: the key written is <item.Path>_<item.Key> (a server entry), else item.Key.
	Prefixed bool
	// Timeout is the store timeout of the drift read.
	Timeout func() credstore.Timeout
}

// compile-time check: Store is a credstore.StoreWriter.
var _ credstore.StoreWriter = (*Store)(nil)

// ReadCurrent reads the value the Secret holds for key, for the drift reconciliation only. The
// Secret's read side is Data (decoded bytes), StringData being write-only.
func (s *Store) ReadCurrent(key string) (value string, ok bool, err error) {
	if s.Prefixed {
		return "", false, orchestrators.ErrPrefixedReadCurrent
	}
	client, err := s.Backend.clientOrConnect()
	if err != nil {
		return "", false, err
	}
	ctx, cancel := orchestrators.CallContext(context.Background(), s.Timeout())
	defer cancel()
	sec, err := client.CoreV1().Secrets(s.Namespace).Get(ctx, s.Secret, metav1.GetOptions{})
	if err != nil {
		return "", false, err
	}
	b, present := sec.Data[key]
	if !present {
		return "", false, nil
	}
	return string(b), true, nil
}

// WriteAll patches the Secret with the items' values in one merge Patch, bounded by the store
// timeout. A key whose stored value already equals the new one is skipped (no redundant patch, no
// spurious _OLD); for a key whose value changed it also writes <KEY>_OLD = the superseded value
// (one-deep history, read from the Secret's Data). A failed patch requeues every item.
func (s *Store) WriteAll(ctx context.Context, items []credstore.StoreItem, timeout credstore.Timeout) ([]credstore.StoreItem, error) {
	client, err := s.Backend.clientOrConnect()
	if err != nil {
		return items, err
	}
	return s.WriteWith(ctx, client, items, timeout)
}

// WriteWith is WriteAll on a given client. It is the only writer of the Secret's keys that keeps
// <KEY>_OLD: the rotation goes through it too, a direct patch first would leave nothing to save.
func (s *Store) WriteWith(ctx context.Context, client kclient.Interface, items []credstore.StoreItem, timeout credstore.Timeout) ([]credstore.StoreItem, error) {
	// current values, once, for the _OLD slot and the unchanged-skip (best effort: an absent
	// Secret means no current value, so everything is written)
	// one budget for the read and the patch, as on OpenSVC
	bctx, cancel := orchestrators.CallContext(ctx, timeout)
	defer cancel()
	var cur map[string][]byte
	if sec, gerr := client.CoreV1().Secrets(s.Namespace).Get(bctx, s.Secret, metav1.GetOptions{}); gerr == nil && sec != nil {
		cur = sec.Data
	} else if gerr != nil && !apierrors.IsNotFound(gerr) {
		// best effort: everything is written and no _OLD is kept, which loses the rollback copy:
		// a warning, the error naming no value (F10). An absent Secret (the first provision) has
		// nothing to keep.
		s.Backend.Log(config.LvlWarn, "Kubernetes secret read before write failed, writing without _OLD: %s", gerr)
	}
	values := make(map[string]string, len(items))
	for _, it := range items {
		key, val := orchestrators.StoreKey(s.Prefixed, it), it.Version.Value
		curVal, curKnown := "", false
		if cur != nil {
			if b, present := cur[key]; present {
				curVal, curKnown = string(b), true
			}
		}
		skip, writeOld := orchestrators.OldAndSkip(key, val, curVal, curKnown)
		if skip {
			continue // already current: skip the redundant patch (and _OLD)
		}
		if writeOld {
			values[key+orchestrators.OldKeySuffix] = curVal
		}
		values[key] = val
	}
	if len(values) == 0 {
		return nil, nil
	}
	if err := s.Backend.PatchNamedSecret(bctx, client, s.Namespace, s.Secret, values); err != nil {
		return items, err
	}
	return nil, nil
}
