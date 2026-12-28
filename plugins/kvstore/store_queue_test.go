// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kvstore

import (
	"fmt"
	"testing"
	"time"
)

// #2227: the newest version wins, the instance id breaks a tie
func TestVersionNewer(t *testing.T) {
	t0 := time.Now()
	if !(Version{At: t0.Add(time.Second), By: 1}).Newer(Version{At: t0, By: 9}) {
		t.Fatal("a later version must win")
	}
	if !(Version{At: t0, By: 2}).Newer(Version{At: t0, By: 1}) || (Version{At: t0, By: 1}).Newer(Version{At: t0, By: 2}) {
		t.Fatal("the instance id breaks a tie")
	}
}

// #2227: the queue keeps the latest version of each secret, at most its limit, dropping the
// oldest and counting the drops; a requeued failure never replaces a newer version
func TestStoreQueueBoundAndDrop(t *testing.T) {
	limit := 3
	q := NewStoreQueue(func() int { return limit })
	t0 := time.Now()
	for i := 0; i < 5; i++ {
		q.Push(StoreItem{Entry: "e", Path: "p", Key: fmt.Sprintf("k%d", i), Version: Version{Value: "v", At: t0}})
	}
	if q.Len() != 3 || q.Dropped() != 2 {
		t.Fatalf("len %d dropped %d", q.Len(), q.Dropped())
	}
	q.Push(StoreItem{Entry: "e", Path: "p", Key: "k4", Version: Version{Value: "newer", At: t0.Add(time.Second)}})
	q.Requeue([]StoreItem{{Entry: "e", Path: "p", Key: "k4", Version: Version{Value: "older", At: t0}}})
	items := q.Take()
	if len(items) != 3 || items[0].Key != "k2" || items[2].Key != "k4" || items[2].Version.Value != "newer" {
		t.Fatalf("items %+v", items)
	}
	if q.Len() != 0 {
		t.Fatal("take left items")
	}
	limit = 0 // unset: the default bound, never unbounded
	for i := 0; i < DefaultStoreQueueLimit+10; i++ {
		q.Push(StoreItem{Entry: "e", Path: "p", Key: fmt.Sprintf("x%d", i)})
	}
	if q.Len() != DefaultStoreQueueLimit || q.Dropped() != 12 {
		t.Fatalf("default bound: len %d dropped %d", q.Len(), q.Dropped())
	}
}

// #2227: the chain tells its hook the changes of a successful SetAll, after its lock, and a
// hook that only queues never delays it
func TestChainOnSetHook(t *testing.T) {
	conf := testConf()
	chain := NewConfigChain(conf, nil)
	var got []Change
	chain.OnSet(func(changes []Change) {
		// the chain's lock is released: reading it here must not deadlock
		chain.Source("db-servers-credential")
		got = changes
	})
	if err := chain.Set("db-servers-credential", "u:new"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Value != "u:new" {
		t.Fatalf("hook got %+v", got)
	}
}
