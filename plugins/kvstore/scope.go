// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kvstore

import (
	"errors"
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/utils/misc"
)

// A secret's level (CREDENTIAL_STORES.md "Two levels"): a server secret is the instance's
// (its setting is tagged scope:"server"), any other is a cluster's. Where a level lands is
// internal to each store plugin: the core hands a store a Scope, never a path.
type Level string

const (
	LevelServer  Level = "server"
	LevelCluster Level = "cluster"
)

// Scope is a level and, for a cluster, its name.
type Scope struct {
	Level Level
	Name  string
}

// ServerScope is the instance's scope.
func ServerScope() Scope { return Scope{Level: LevelServer} }

// ClusterScope is a cluster's scope.
func ClusterScope(name string) Scope { return Scope{Level: LevelCluster, Name: name} }

// SourceServer is the source of a server secret read in a cluster's chain.
const SourceServer = "server"

// ErrServerSecret refuses a change of a server secret through a cluster: it is the
// instance's, changed at the server level (CREDENTIAL_STORES.md "Two levels").
var ErrServerSecret = errors.New("a server secret: it is changed at the server level, for every cluster")

// ServerLevel is the first store of a cluster's chain: it answers the server secrets from the
// server's chain, read only. A cluster never holds its own version of a server secret, so a
// rotation at the server level is the value every cluster reads at its next refresh.
type ServerLevel struct {
	Chain func() *Chain         // the server's chain; nil: no server (tests), the key is not held
	Held  func(key string) bool // the server secrets
}

func (s *ServerLevel) Name() string    { return SourceServer }
func (s *ServerLevel) Versioned() bool { return true }
func (s *ServerLevel) Generates() bool { return false }

func (s *ServerLevel) held(key string) (*Chain, bool) {
	if s == nil || s.Held == nil || s.Chain == nil || !s.Held(key) {
		return nil, false
	}
	c := s.Chain()
	return c, c != nil
}

// Holds: key is a server secret this store answers.
func (s *ServerLevel) Holds(key string) bool {
	_, ok := s.held(key)
	return ok
}

func (s *ServerLevel) Get(key string) (string, bool, error) {
	c, ok := s.held(key)
	if !ok {
		return "", false, nil
	}
	v, ok := c.Raw(key)
	return v, ok, nil
}

func (s *ServerLevel) CanSet(key string) error {
	if _, ok := s.held(key); !ok {
		return fmt.Errorf("%s is not a server secret: %w", key, ErrNotHeld)
	}
	return &heldRefusal{ErrServerSecret}
}

func (s *ServerLevel) Set(key, value string) error { return s.CanSet(key) }

// LooksEncrypted tells a value encrypted the way EncryptSecretValue writes it: every entry of a
// user:password list with its password a repman-encrypted token (hash_...), or the value one
// such token. A list where one password is in clear is not encrypted. The backstop of F9
// before a file is written, not a proof of encryption.
func LooksEncrypted(value string) bool {
	found := false
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, ":") {
			_, entry = misc.SplitPair(entry)
			entry = strings.TrimSpace(entry)
		}
		if !strings.HasPrefix(entry, "hash_") {
			return false
		}
		found = true
	}
	return found
}
