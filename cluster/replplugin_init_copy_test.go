package cluster

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The decrypted split dump of an index init lives in an owner-only folder of the child, one per
// parent, and is removed once no index initialised from a backup is left to fill.
func TestReplPluginInitCopyDirAndCleanup(t *testing.T) {
	c := &Cluster{Name: "child", Conf: &config.Config{WorkingDir: t.TempDir()}}
	dst := c.replPluginInitCopyDir("parent")
	if filepath.Dir(dst) != c.replPluginInitCopiesDir() || filepath.Base(dst) != "parent-splitdump" {
		t.Fatalf("copy dir %s", dst)
	}
	if err := os.MkdirAll(dst, 0700); err != nil {
		t.Fatal(err)
	}
	c.cleanReplPluginInitCopies() // no index initialised from a backup: removed
	if _, err := os.Stat(c.replPluginInitCopiesDir()); !os.IsNotExist(err) {
		t.Fatalf("the decrypted copies were kept with no backup init left: %v", err)
	}
}
