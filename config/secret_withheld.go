// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"sync"

	"github.com/pelletier/go-toml"
	"github.com/signal18/replication-manager/utils/crypto"
)

// WithheldSecrets records, by file, the secret settings a save left out because they could not
// be encrypted (GetStableEncryptedValue's ok false: no local key). A secret is never written in
// clear (F9): the saved files and the event log go to the config repo. The state naming them
// (ERR00151 for a cluster, GERR006 for the instance) reads Keys at each tick, so it stays open
// while a file on disk lacks a secret and closes at the first save that writes them all.
type WithheldSecrets struct {
	mu     sync.Mutex
	byFile map[string][]string
}

// Set records what the save of file left out, nil or empty when nothing.
func (w *WithheldSecrets) Set(file string, keys []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(keys) == 0 {
		delete(w.byFile, file)
		return
	}
	if w.byFile == nil {
		w.byFile = map[string][]string{}
	}
	w.byFile[file] = append([]string(nil), keys...)
}

// Keys is every setting a file left out, sorted, once each.
func (w *WithheldSecrets) Keys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	seen := map[string]bool{}
	var keys []string
	for _, ks := range w.byFile {
		for _, k := range ks {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

// Has reports whether a file left key out.
func (w *WithheldSecrets) Has(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, ks := range w.byFile {
		for _, k := range ks {
			if k == key {
				return true
			}
		}
	}
	return false
}

// In reports whether one of files left a setting out: such a file is written again at each
// save, so the settings come back encrypted as soon as the key can be read.
func (w *WithheldSecrets) In(files ...string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, f := range files {
		if len(w.byFile[f]) > 0 {
			return true
		}
	}
	return false
}

// KeyUnreadable is why the encryption key file (monitoring-key-path) gives no key to encrypt
// with, nil when a key is loaded, when the file reads a key now (GetEncryptedString loads it at
// the next encryption), or when there is no file at all (no key, ERR00090). An empty file or a
// directory gives a key of zeros, a known key (isZeroKey): it reads the values it encrypted and
// encrypts nothing new. It reads the file into a local and never sets SecretKey: the per-tick
// state and the API add no writer of the key the saves read. The reason is the system's ("open:
// permission denied"), never a key byte.
func (conf *Config) KeyUnreadable() error {
	if conf.SecretKey != nil && !isZeroKey(conf.SecretKey) {
		return nil
	}
	if conf.SecretKey == nil {
		if _, err := os.Stat(conf.MonitoringKeyPath); os.IsNotExist(err) {
			return nil
		}
	}
	k, err := crypto.ReadKey(conf.MonitoringKeyPath)
	var pe *fs.PathError
	switch {
	case err == nil && !isZeroKey(k) && conf.SecretKey == nil:
		return nil
	case err == nil && !isZeroKey(k):
		return errors.New("the key loaded at the start is empty, restart to load the file")
	case err == nil, errors.Is(err, io.EOF):
		return errors.New("the file holds no key")
	case errors.As(err, &pe):
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	return err
}

// CanEncrypt reports whether a secret can be encrypted now: a key is loaded, or the key file
// reads one (GetEncryptedString loads it at the next encryption); a key of zeros never encrypts.
// It never sets SecretKey (see KeyUnreadable).
func (conf *Config) CanEncrypt() bool {
	if conf.SecretKey != nil {
		return !isZeroKey(conf.SecretKey)
	}
	k, err := crypto.ReadKey(conf.MonitoringKeyPath)
	return err == nil && !isZeroKey(k)
}

// isZeroKey: k holds only zeros, what crypto.ReadKey gives for an empty key file or a directory: a
// known key, so a value it would encrypt is as good as in clear (F9).
func isZeroKey(k []byte) bool {
	for _, b := range k {
		if b != 0 {
			return false
		}
	}
	return len(k) > 0
}

// EncryptSecretInTree makes secret key, left in t by a writer that marshals the struct (the
// overwrite files), hold its stored form: a value in clear is replaced by the ciphertext stored
// gives (GetEncryptedValueFromMemory), or removed when it cannot be encrypted (no key), withheld
// then true: never written in clear (F9). A ciphertext, a Vault path, and a key stored gives no
// value for (no save case) are left as they were.
func (conf *Config) EncryptSecretInTree(t *toml.Tree, key string, stored func(string) (string, bool)) (withheld bool) {
	if t == nil || !t.Has(key) {
		return false
	}
	raw := fmt.Sprintf("%v", t.Get(key))
	if IsEncryptedSecretValue(raw) || (conf.IsPath(raw) && conf.IsVaultUsed()) {
		return false
	}
	switch enc, ok := stored(key); {
	case !ok:
		t.Delete(key)
		return true
	case enc != "":
		t.Set(key, enc)
	}
	return false
}
