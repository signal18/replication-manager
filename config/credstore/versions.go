// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package credstore

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
)

// SourceVersions is a credential read from the versioned store, shown in the GUI.
const SourceVersions = "versions"

// FileVersion is one version of a secret as the local versioned file (secret_store.json)
// holds it: the value encrypted (F9), when and by which instance it was written.
type FileVersion struct {
	Version   int    `json:"version"`
	HashValue string `json:"hash_value"`
	RotatedAt string `json:"rotated_at"`
	WrittenBy int    `json:"written_by,omitempty"`
	// FromConfigFile: the value a config file (immutable) held when it was seen (rule 9)
	FromConfigFile bool `json:"from_config_file,omitempty"`
}

// At is when the version was written.
func (v FileVersion) At() time.Time {
	at, _ := time.Parse(time.RFC3339Nano, v.RotatedAt)
	return at
}

// VersionStore is the versions of the cluster's secrets in memory (#2227 rules 1, 1b, 2): the
// head of the cluster's chain for the secrets it holds. A change is a new version made here,
// with its time and writing instance; the config keeps the starting value forever. The
// local file (secret_store.json) is its copy on disk, written by the cluster's save callback
// only (T25) and pushed with the config; the vault entries get each version from the queue.
// A value set in a config file (immutable) is a starting value too: the versions win over it
// until an operator edits it there (TakeConfigFileValue). When no active store keeps versions
// (#2269), the config is the store: a change keeps the current and the previous value here, in
// memory only, and the current one in the dynamic config, which the save writes (encrypted)
// like any setting; a value set in a config file is then refused, nothing can hold a version
// over it.
type VersionStore struct {
	mu       sync.Mutex
	conf     func() *config.Config
	held     func(key string) bool // the secrets it holds
	keeps    func() error          // nil when an active store keeps the versions, else why not
	save     func()
	versions map[string][]FileVersion
	dirty    bool
}

// NewVersionStore is an empty version store; held names its secrets, keeps says whether an
// active store keeps the versions, save is the cluster's save event.
func NewVersionStore(conf func() *config.Config, held func(string) bool, keeps func() error, save func()) *VersionStore {
	return &VersionStore{conf: conf, held: held, keeps: keeps, save: save, versions: map[string][]FileVersion{}}
}

// heldRefusal is a refusal no later store of the chain may override: the key is this store's
// and the config must not take it instead (rule 1).
type heldRefusal struct{ err error }

func (h *heldRefusal) Error() string { return h.err.Error() }
func (h *heldRefusal) Unwrap() error { return h.err }

func (s *VersionStore) Name() string    { return SourceVersions }
func (s *VersionStore) Versioned() bool { return true }
func (s *VersionStore) Generates() bool { return false }

// Persistent: a change survives a restart when an active store keeps it, else when the config
// is saved (monitoring-save-config on, #2269).
func (s *VersionStore) Persistent() bool {
	if s.keepsVersions() {
		return true
	}
	conf := s.conf()
	return conf != nil && conf.ConfRewrite
}

// keepsVersions: an active store keeps the versions (the local file with versioning on, or a
// vault entry). Otherwise the config is the store (#2269).
func (s *VersionStore) keepsVersions() bool { return s.keeps == nil || s.keeps() == nil }

// Holds: key is one of the secrets this store versions.
func (s *VersionStore) Holds(key string) bool { return s.held != nil && s.held(key) }

func (s *VersionStore) Get(key string) (string, bool, error) {
	if !s.Holds(key) {
		return "", false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := s.versions[key]
	if len(vs) == 0 {
		return "", false, nil
	}
	return vs[len(vs)-1].HashValue, true, nil
}

func (s *VersionStore) CanSet(key string) error {
	if !s.Holds(key) {
		return fmt.Errorf("%s is not versioned: %w", key, ErrNotHeld)
	}
	conf := s.conf()
	if !s.keepsVersions() {
		// the config is the store (#2269): the value goes to the cluster config, in the push;
		// a value set in a config file has no store to hold a version over it
		if _, pinned := conf.GetImmuableFlag(key); pinned {
			return &heldRefusal{fmt.Errorf("%s is set in a config file (immutable) and no store keeps versions (monitoring-secret-versioning off, no vault entry): repman never writes the file, it is not rotated", key)}
		}
		if conf.SecretKey == nil {
			conf.LoadEncrytionKey()
		}
		if conf.SecretKey == nil {
			return &heldRefusal{ErrNoEncryptionKeyConfig}
		}
		return nil
	}
	if !canEncrypt(conf) {
		return &heldRefusal{ErrNoEncryptionKey}
	}
	return nil
}

// ErrNoEncryptionKeyConfig refuses a change the saved config could not keep encrypted: when the
// config is the store (#2269), and in the config stores themselves (DynamicConfig, ArchiveStore).
// The saved config goes to the config repo (F9).
var ErrNoEncryptionKeyConfig = errors.New("no encryption key: the new value goes to the saved config, pushed to the config repo encrypted only; create the key (monitoring-key-path)")

// configKeeps is how many values a key keeps in memory when the config is the store: the
// current one and the previous one, until the next change (#2269).
const configKeeps = 2

// ErrNoEncryptionKey refuses a version the local file could not keep encrypted: without the
// key, EncryptSecretValue returns the value as it is, and the file goes to the config repo (F9).
var ErrNoEncryptionKey = errors.New("no encryption key: the local versioned file (monitoring-secret-versioning) keeps a credential encrypted only, the new value cannot be stored; create the key (monitoring-key-path)")

// canEncrypt: the versions can be kept encrypted. Only the local file needs the key: with
// versioning off nothing is written to it, and a vault entry keeps its values server side.
// The key is loaded, or loads now, as GetEncryptedString loads it.
func canEncrypt(conf *config.Config) bool {
	if !conf.IsMonitoringSecretVersioningEnabled() {
		return true
	}
	if conf.SecretKey == nil {
		conf.LoadEncrytionKey()
	}
	return conf.SecretKey != nil
}

// Set makes a new version of key, now, by this instance.
func (s *VersionStore) Set(key, value string) error {
	if err := s.CanSet(key); err != nil {
		return err
	}
	conf := s.conf()
	stored := conf.EncryptSecretValue(value)
	s.add(key, stored, time.Now().UTC(), conf.ArbitrationSasUniqueId)
	if !s.keepsVersions() {
		// the config is the store (#2269): the current value in the dynamic config, written by
		// the save; here the previous one, until the next change
		s.trim(key, configKeeps)
		conf.SetDynamicFlag(key, stored)
	}
	return nil
}

// trim keeps the last n versions of key, in a new array (the dropped values are freed).
func (s *VersionStore) trim(key string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if vs := s.versions[key]; len(vs) > n {
		s.versions[key] = append([]FileVersion(nil), vs[len(vs)-n:]...)
	}
}

// KeepConfigValues keeps the values of key a config store keeps in memory (configKeeps): the
// bound of a secret recorded while no file keeps its versions (#2306).
func (s *VersionStore) KeepConfigValues(key string) {
	s.trim(key, configKeeps)
}

// add appends a version of key, the current one. Its time is never before the last version's:
// a merge orders the versions by time, so a monitor whose clock is behind (a standby after a
// failover) would otherwise write a rotation that sorts before the ban it replaces, and the
// compromised value would be the current one again (CREDENTIAL_STORES.md "Clocks").
func (s *VersionStore) add(key, stored string, at time.Time, by int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addLocked(key, stored, at, by)
}

// addLocked is add, s.mu held.
func (s *VersionStore) addLocked(key, stored string, at time.Time, by int) {
	vs := s.versions[key]
	n := 1
	if len(vs) > 0 {
		last := vs[len(vs)-1]
		n = last.Version + 1
		at = AfterLast(at, last.At())
	}
	s.versions[key] = append(vs, FileVersion{Version: n, HashValue: stored, RotatedAt: at.UTC().Format(time.RFC3339Nano), WrittenBy: by})
	s.dirty = true
}

// AfterLast is at, or just after last when at is not after it: a new version always sorts
// after the one it replaces, whatever this monitor's clock says.
func AfterLast(at, last time.Time) time.Time {
	if !at.After(last) {
		return last.Add(time.Nanosecond)
	}
	return at
}

// TakeConfigFileValue is the start's check of key set in a config file (immutable, rule 9),
// plain its value there. The value last seen in the file is kept as a version marked
// from_config_file: the same value changes nothing, the versions made since win over it; a
// different value is an operator's edit of the file and becomes the current version, now.
// Seen for the first time while versions exist, it is kept as seen before them, not made
// current. True when the file's value became the current one.
func (s *VersionStore) TakeConfigFileValue(key, plain string) bool {
	conf := s.conf()
	if !s.Holds(key) || plain == "" || !canEncrypt(conf) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := s.versions[key]
	seen := -1
	for i := len(vs) - 1; i >= 0; i-- {
		if vs[i].FromConfigFile {
			seen = i
			break
		}
	}
	if seen >= 0 && conf.DecryptSecretValue(key, vs[seen].HashValue) == plain {
		return false
	}
	v := FileVersion{HashValue: conf.EncryptSecretValue(plain), WrittenBy: conf.ArbitrationSasUniqueId, FromConfigFile: true}
	if seen < 0 && len(vs) > 0 {
		v.RotatedAt = vs[0].At().Add(-time.Nanosecond).UTC().Format(time.RFC3339Nano)
		vs = append([]FileVersion{v}, vs...)
		for i := range vs {
			vs[i].Version = i + 1
		}
		s.versions[key] = vs
		s.dirty = true
		return false
	}
	v.Version = 1
	at := time.Now().UTC()
	if len(vs) > 0 {
		v.Version = vs[len(vs)-1].Version + 1
		at = AfterLast(at, vs[len(vs)-1].At())
	}
	v.RotatedAt = at.Format(time.RFC3339Nano)
	s.versions[key] = append(vs, v)
	s.dirty = true
	return true
}

// EncryptKeptAsRead encrypts, once the key is there, the versions kept as they were read
// without it (a vault read with versioning off, versioning then turned on). encrypted says
// whether a stored value is already encrypted. False when such a version remains and the key
// is still missing: the file must not be written (F9). Called by the file's writer only, with
// versioning on: off, canEncrypt asks for no key and a version would stay as it was read.
func (s *VersionStore) EncryptKeptAsRead(encrypted func(string) bool) bool {
	conf := s.conf()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, vs := range s.versions {
		for i, v := range vs {
			if v.HashValue == "" || encrypted(v.HashValue) {
				continue
			}
			if !canEncrypt(conf) {
				return false
			}
			vs[i].HashValue = conf.EncryptSecretValue(v.HashValue)
			s.dirty = true
		}
	}
	return true
}

// Insert adds a version read from another store, with its own time and writer: a newer
// value becomes the current one here without a new version of it (rule 3).
// Without the key nothing is added: the value stays where it was read.
func (s *VersionStore) Insert(key string, v Version) {
	if !canEncrypt(s.conf()) {
		return
	}
	s.add(key, s.conf().EncryptSecretValue(v.Value), v.At, v.By)
}

// Record adds the current value of a key this store does not version as a new version when
// it differs from the last one (the file's history of the other secrets, as before #2227).
func (s *VersionStore) Record(key, stored, plain string) bool {
	conf := s.conf()
	// the check and the append under one lock: two saves at once record one version
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := s.versions[key]
	if len(vs) > 0 && conf.DecryptSecretValue(key, vs[len(vs)-1].HashValue) == plain {
		return false
	}
	s.addLocked(key, stored, time.Now().UTC(), conf.ArbitrationSasUniqueId)
	return true
}

// Latest is the current version of key, its value decrypted.
func (s *VersionStore) Latest(key string) (Version, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := s.versions[key]
	if len(vs) == 0 {
		return Version{}, false
	}
	last := vs[len(vs)-1]
	return Version{Value: s.conf().DecryptSecretValue(key, last.HashValue), At: last.At(), By: last.WrittenBy}, true
}

// MarkConfigFileValue records that the config file now holds key's current version, plain its
// value (the /etc writer wrote it there): that version becomes the value last seen in the file,
// so the next start's TakeConfigFileValue sees no operator's edit and makes no version. Nothing
// when the current version is not plain. True when it marked it.
func (s *VersionStore) MarkConfigFileValue(key, plain string) bool {
	conf := s.conf()
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := s.versions[key]
	if len(vs) == 0 || conf.DecryptSecretValue(key, vs[len(vs)-1].HashValue) != plain {
		return false
	}
	if !vs[len(vs)-1].FromConfigFile {
		vs[len(vs)-1].FromConfigFile = true
		s.dirty = true
	}
	return true
}

// Load replaces the versions with the file's.
func (s *VersionStore) Load(file map[string][]FileVersion) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.versions = map[string][]FileVersion{}
	for k, vs := range file {
		s.versions[k] = append([]FileVersion(nil), vs...)
	}
	s.dirty = false
}

// Merge adds the versions of a file written by the pair's other monitor (rule 11): a version
// is known by its time and writer; the merged list is in time order, renumbered. True when
// it added one.
func (s *VersionStore) Merge(file map[string][]FileVersion) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	added := false
	for k, theirs := range file {
		seen := map[string]bool{}
		for _, v := range s.versions[k] {
			seen[v.RotatedAt+"/"+fmt.Sprint(v.WrittenBy)] = true
		}
		merged := append([]FileVersion(nil), s.versions[k]...)
		for _, v := range theirs {
			if !seen[v.RotatedAt+"/"+fmt.Sprint(v.WrittenBy)] {
				merged = append(merged, v)
				added = true
			}
		}
		sort.SliceStable(merged, func(i, j int) bool {
			ai, aj := merged[i].At(), merged[j].At()
			if !ai.Equal(aj) {
				return ai.Before(aj)
			}
			return merged[i].WrittenBy < merged[j].WrittenBy
		})
		for i := range merged {
			merged[i].Version = i + 1
		}
		s.versions[k] = merged
	}
	if added {
		s.dirty = true
	}
	return added
}

// Export is a copy of the versions for the file, and whether they changed since the last
// export.
func (s *VersionStore) Export() (map[string][]FileVersion, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]FileVersion, len(s.versions))
	for k, vs := range s.versions {
		out[k] = append([]FileVersion(nil), vs...)
	}
	dirty := s.dirty
	s.dirty = false
	return out, dirty
}

// Versions is a copy of the versions of key, oldest first. Unlike Export it leaves the
// changed flag alone: a reader never takes the file's pending write away.
func (s *VersionStore) Versions(key string) []FileVersion {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]FileVersion(nil), s.versions[key]...)
}

// Take removes the versions of the keys held answers and returns them; the file is written
// without them at the next save. A server secret's versions an older release kept in a
// cluster's file are taken this way (CREDENTIAL_STORES.md "Two levels").
func (s *VersionStore) Take(held func(string) bool) map[string][]FileVersion {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]FileVersion{}
	for k, vs := range s.versions {
		if held(k) {
			out[k] = vs
			delete(s.versions, k)
		}
	}
	if len(out) > 0 {
		s.dirty = true
	}
	return out
}

// Replace sets the versions of key, none removing the key; the next save writes the file.
func (s *VersionStore) Replace(key string, versions []FileVersion) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(versions) == 0 {
		delete(s.versions, key)
	} else {
		s.versions[key] = append([]FileVersion(nil), versions...)
	}
	s.dirty = true
}

// Prune keeps, of key's versions, what keep returns from them (oldest first), under the store's
// lock: a version recorded meanwhile cannot be lost between the read and the write. With dryRun
// nothing changes. It returns how many versions there were and how many stay.
func (s *VersionStore) Prune(key string, dryRun bool, keep func(versions []FileVersion) []FileVersion) (before, after int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	versions := append([]FileVersion(nil), s.versions[key]...)
	before = len(versions)
	if before == 0 {
		return 0, 0
	}
	kept := keep(versions)
	after = len(kept)
	if dryRun || after == before {
		return before, after
	}
	if after == 0 {
		delete(s.versions, key)
	} else {
		s.versions[key] = append([]FileVersion(nil), kept...)
	}
	s.dirty = true
	return before, after
}

// MarkDirty asks the next save to write the file.
func (s *VersionStore) MarkDirty() {
	s.mu.Lock()
	s.dirty = true
	s.mu.Unlock()
}

func (s *VersionStore) saveEvent() {
	if s.save != nil {
		s.save()
	}
}

// versionSnapshot is a key as it was before a change: its versions, and the dynamic config's
// value, which a change writes too when the config is the store (#2269).
type versionSnapshot struct {
	versions       []FileVersion
	dynamic        interface{}
	dynamicPresent bool
}

func (s *VersionStore) snapshot(key string) (interface{}, bool) {
	snap := versionSnapshot{}
	snap.dynamic, snap.dynamicPresent = s.conf().GetDynamicFlag(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	snap.versions = append([]FileVersion(nil), s.versions[key]...)
	return snap, true
}

// restore puts back the versions of key as snapshot saw them, whole: the chain calls snapshot
// and restore under its lock, and every write of a version goes through the chain, so no
// version is added in between.
func (s *VersionStore) restore(key string, raw interface{}, present bool) {
	snap, _ := raw.(versionSnapshot)
	conf := s.conf()
	if snap.dynamicPresent {
		conf.SetDynamicFlag(key, snap.dynamic)
	} else {
		conf.DeleteDynamicFlag(key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(snap.versions) == 0 {
		delete(s.versions, key)
		return
	}
	s.versions[key] = snap.versions
}

// isHeldRefusal: err is a refusal the chain must not look past.
func isHeldRefusal(err error) bool {
	var h *heldRefusal
	return errors.As(err, &h)
}

// Empty: no key has a version.
func (s *VersionStore) Empty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.versions) == 0
}

// Counts is the number of versions of each key, never a value.
func (s *VersionStore) Counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.versions))
	for k, vs := range s.versions {
		out[k] = len(vs)
	}
	return out
}

// Count is how many versions key has.
func (s *VersionStore) Count(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.versions[key])
}
