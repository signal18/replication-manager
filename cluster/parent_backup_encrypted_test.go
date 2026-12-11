package cluster

import (
	"os"
	"path/filepath"
	"testing"
)

// The parent's logical backup is found in clear or encrypted (backup-encryption): the seed of a
// staging or child cluster then opens it through resolveRestoreArtifactPath, as a reseed does.
func TestRestoreArtifactExistsInClearOrEncrypted(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "mysqldump.sql.gz")
	if restoreArtifactExists(base) {
		t.Fatal("no backup on disk, found one")
	}
	if err := os.WriteFile(base+".enc", []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if !restoreArtifactExists(base) {
		t.Fatal("an encrypted dump (.enc) not found")
	}
	split := filepath.Join(dir, "splitdump")
	if err := os.WriteFile(split+".tar.enc", []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if !restoreArtifactExists(split) {
		t.Fatal("an encrypted split dump (.tar.enc) not found")
	}
	clear := filepath.Join(dir, "mydumper")
	if err := os.Mkdir(clear, 0700); err != nil {
		t.Fatal(err)
	}
	if !restoreArtifactExists(clear) {
		t.Fatal("a backup in clear not found")
	}
}
