// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package orchestrators

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config/credstore"
)

// The rules every orchestrator secret sink follows (the OpenSVC sec object, the Kubernetes
// Secret): one-deep history, the skip of an unchanged key, one budget per call, the key an item
// is written under.

// OldKeySuffix gives the flat orchestrator secret a one-deep history: during a rotation the
// superseded value is copied to <KEY>_OLD before <KEY> takes the new value. Bounded on purpose
// (F4/T18): only _OLD, never _OLD_1/_2. It covers the rotation transition window (a consumer or
// replica still on the previous password reads <KEY>_OLD) and gives a cheap rollback.
const OldKeySuffix = "_OLD"

// OldAndSkip is the one-deep history + unchanged-skip rule, shared by every sink so it lives in
// one place (#2356). For a key whose current stored value is curVal (curKnown says whether it
// could be read), it reports whether to skip the write entirely (the agent is already current)
// and whether to first copy curVal to <KEY>_OLD. A key that is itself an _OLD slot is never given
// its own _OLD.
func OldAndSkip(key, newVal, curVal string, curKnown bool) (skip, writeOld bool) {
	if !curKnown || strings.HasSuffix(key, OldKeySuffix) {
		return false, false
	}
	if curVal == newVal {
		return true, false
	}
	return false, curVal != ""
}

// CallContext bounds one orchestrator call by the store timeout (a safe default when unset),
// under the caller's context: the HTTP request itself carries the deadline, so a dead agent ends
// the call, no goroutine is left behind, and a timed-out write cannot land later (F2,
// T18). Shared by every sink.
func CallContext(parent context.Context, timeout credstore.Timeout) (context.Context, context.CancelFunc) {
	d := time.Duration(timeout)
	if d <= 0 {
		d = time.Duration(credstore.DefaultStoreWriteTimeout)
	}
	return context.WithTimeout(parent, d)
}

// StoreKey is the key an item is written under in the object: <item.Path>_<item.Key> for a
// server entry (prefixed), item.Key otherwise.
func StoreKey(prefixed bool, it credstore.StoreItem) string {
	if prefixed {
		return it.PrefixedKey()
	}
	return it.Key
}

// ErrPrefixedReadCurrent: the drift read serves the cluster's own env secret, never a server
// store.
var ErrPrefixedReadCurrent = errors.New("the drift read is the cluster's env secret's only, not a server store's")
