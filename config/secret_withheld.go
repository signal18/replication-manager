// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"sync"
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

// KeyUnreadable is why the encryption key file (monitoring-key-path) is there and no key is
// loaded from it, nil when a key is loaded or when there is no file at all (no key, ERR00090).
// It loads the key again: a file made readable is used from then on, as GetEncryptedString
// loads it. The reason is the system's ("open: permission denied"), never a key byte.
func (conf *Config) KeyUnreadable() error {
	if conf.SecretKey != nil {
		return nil
	}
	if _, err := os.Stat(conf.MonitoringKeyPath); os.IsNotExist(err) {
		return nil
	}
	_, err := conf.LoadEncrytionKey()
	if conf.SecretKey != nil {
		return nil
	}
	var pe *fs.PathError
	switch {
	case errors.As(err, &pe):
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	case err == nil:
		return errors.New("no key read from it")
	}
	return err
}
