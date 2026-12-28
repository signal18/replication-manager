package cluster

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
)

// The decrypted split dump of an index init lives in an owner-only folder of the child, one per
// parent backup; it is kept while an index initialised from a backup is still to fill, never
// removed while young, and always removed past its age bound.
func TestReplPluginInitCopyDirAndCleanup(t *testing.T) {
	c := &Cluster{Name: "child", Conf: &config.Config{WorkingDir: t.TempDir()}}
	t1, t2 := time.Unix(1700000000, 0), time.Unix(1700000600, 0)
	if c.replPluginInitCopyDir("parent", t1) == c.replPluginInitCopyDir("parent", t2) {
		t.Fatal("two parent backups share one copy folder")
	}
	if filepath.Dir(c.replPluginInitCopyDir("parent", t1)) != c.replPluginInitCopiesDir() {
		t.Fatal("copy outside the init copies folder")
	}
	mk := func(name string, age time.Duration) string {
		d := filepath.Join(c.replPluginInitCopiesDir(), name)
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		os.Chtimes(d, when, when)
		return d
	}
	exists := func(d string) bool { _, err := os.Stat(d); return err == nil }

	// no index initialised from a backup: an old copy goes, a young one stays
	young, old := mk("p-splitdump.1", time.Minute), mk("p-splitdump.2", time.Hour)
	c.cleanReplPluginInitCopies()
	if !exists(young) || exists(old) {
		t.Fatalf("no backup init: young kept=%v (want true), old kept=%v (want false)", exists(young), exists(old))
	}

	// an index initialised from a backup, not filled yet: an old copy stays, one past the bound goes
	c.Conf.ReplicationPluginIndexes = []config.ReplicationPluginIndex{{Name: "i1", SlaveSchema: "s", SlaveTable: "t", Init: wire.InitBackup}}
	old = mk("p-splitdump.3", time.Hour)
	stale := mk("p-splitdump.4", 25*time.Hour)
	c.cleanReplPluginInitCopies()
	if !exists(old) || exists(stale) {
		t.Fatalf("pending backup init: old kept=%v (want true), stale kept=%v (want false)", exists(old), exists(stale))
	}
}
