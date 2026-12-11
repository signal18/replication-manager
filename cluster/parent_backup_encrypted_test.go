package cluster

import (
	"os"
	"path/filepath"
	"testing"
	"time"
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

// A plaintext backup left from before backup-encryption was switched on never shadows a newer
// encrypted one; an older encrypted one leaves the plaintext as the backup.
func TestNewerEncryptedArtifact(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "mysqldump.sql.gz")
	enc := plain + ".enc"
	for _, f := range []string{plain, enc} {
		if err := os.WriteFile(f, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	old, recent := time.Now().Add(-time.Hour), time.Now()
	os.Chtimes(plain, old, old)
	os.Chtimes(enc, recent, recent)
	if got, ok := newerEncryptedArtifact(plain, old); !ok || got != enc {
		t.Fatalf("newer .enc not chosen: %q %v", got, ok)
	}
	os.Chtimes(plain, recent, recent)
	os.Chtimes(enc, old, old)
	if _, ok := newerEncryptedArtifact(plain, recent); ok {
		t.Fatal("an older .enc shadows the plaintext")
	}
	splitDir := filepath.Join(dir, "splitdump")
	os.MkdirAll(splitDir, 0700)
	os.Chtimes(splitDir, old, old)
	os.WriteFile(splitDir+".tar.enc", []byte("x"), 0600)
	if got, ok := newerEncryptedArtifact(splitDir, old); !ok || got != splitDir+".tar.enc" {
		t.Fatalf("newer .tar.enc not chosen: %q %v", got, ok)
	}
}
