package cluster

import (
	"fmt"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/utils/state"
)

// ServerGlobals holds instance-wide shared resources passed from the server
// to all clusters at init time. This avoids import cycles between server/
// and cluster/ while giving clusters access to global coordination primitives.
type ServerGlobals struct {
	// BackupSemaphore limits the number of concurrent backups (logical or
	// physical) across all clusters. Sized by backup-concurrent-slots.
	// A cluster acquires a slot before starting a backup and releases it on
	// completion. Nil when no limit is configured (0 = unlimited).
	BackupSemaphore chan struct{}

	// IssueAppAPIToken mints the read-only API token of an app whose template references
	// {{app.api.token}} (#2158), owned by the cluster's admin user and scoped to the cluster;
	// RevokeAppAPIToken revokes it. The token store lives in the server: nil (tests, no
	// server) refuses the token.
	IssueAppAPIToken  func(clusterName, appName string) (id, token string, expires time.Time, err error)
	RevokeAppAPIToken func(id string) error

	// ServerSecrets answers the server secrets (scope:"server") in every cluster's chain, from
	// the server's (CREDENTIAL_STORES.md "Two levels"); nil (tests, no server): the cluster's own
	// stores answer. CheckServerSecrets has a standby merge the server's versioned file.
	ServerSecrets      *credstore.ServerLevel
	CheckServerSecrets func()
	// AdoptServerVersions takes the server secrets' versions an older release kept in a
	// cluster's file (the server's file is their only place now); nil error once the server's
	// file holds them, so the cluster may drop its copy
	AdoptServerVersions func(file map[string][]credstore.FileVersion) error
	// ServerStoresBehind is why each server credential store is behind: every cluster shows it
	// (WARN0320), a broken server store is broken for every cluster reading the server secrets
	ServerStoresBehind func() map[string]string
	// Cloud18Registered is the server's registration rule (config.Cloud18RegistrationActive on
	// the server's running config): every cluster check of the registration reads it, never the
	// cluster's own copy, which a registration or an unregistration made after the start left behind
	Cloud18Registered func() bool
}

// AcquireBackupSlot blocks until a backup slot is available.
// Returns immediately if no semaphore is configured.
func (sg *ServerGlobals) AcquireBackupSlot() {
	if sg == nil || sg.BackupSemaphore == nil {
		return
	}
	sg.BackupSemaphore <- struct{}{}
}

// ReleaseBackupSlot frees a backup slot. Non-blocking: a semaphore release must
// NEVER block the caller. Release is receive-from-channel, which blocks forever on
// an empty channel — and release is driven by state resolution (WARN0073/WARN0175 in
// StateProcessing), which is not guaranteed to be paired with a held slot. A blocking
// receive there deadlocked the whole monitor loop (Cluster.Run -> StateProcessing) for
// hours: no CheckFailed, no failover, frozen workLoad. The select/default makes
// releasing an unheld slot a harmless no-op instead of a permanent hang.
// Safe to call even if no semaphore is configured.
func (sg *ServerGlobals) ReleaseBackupSlot() {
	if sg == nil || sg.BackupSemaphore == nil {
		return
	}
	select {
	case <-sg.BackupSemaphore:
	default: // no slot held — nothing to release, never block the monitor loop
	}
}

// waitForBackupSlot opens a WARN0174 state while waiting for a global backup
// slot, then clears it once the slot is acquired. Returns false if the
// cluster is shutting down before a slot could be acquired.
func (cluster *Cluster) waitForBackupSlot() bool {
	if cluster.ServerGlobals == nil || cluster.ServerGlobals.BackupSemaphore == nil {
		return true
	}
	inUse := len(cluster.ServerGlobals.BackupSemaphore)
	total := cap(cluster.ServerGlobals.BackupSemaphore)
	if inUse >= total {
		cluster.SetState("WARN0174", state.State{
			ErrType: "WARNING",
			ErrDesc: fmt.Sprintf(config.ClusterError["WARN0174"], inUse, total),
			ErrFrom: "BACKUP",
		})
	}
	for {
		select {
		case cluster.ServerGlobals.BackupSemaphore <- struct{}{}:
			// counted before the stop check: a Stop that drains the count after it gives this
			// slot back, one that drained before it is seen here and this slot is given back
			cluster.backupSlotsHeld.Add(1)
			if cluster.exit.Load() {
				cluster.releaseBackupSlot()
				return false
			}
			return true
		case <-time.After(2 * time.Second):
			if cluster.exit.Load() {
				return false
			}
			inUse = len(cluster.ServerGlobals.BackupSemaphore)
			total = cap(cluster.ServerGlobals.BackupSemaphore)
			cluster.SetState("WARN0174", state.State{
				ErrType: "WARNING",
				ErrDesc: fmt.Sprintf(config.ClusterError["WARN0174"], inUse, total),
				ErrFrom: "BACKUP",
			})
		}
	}
}

// releaseBackupSlot gives back one global backup slot this cluster holds, and none when it holds
// none: the release driven by state resolution (WARN0073/WARN0175) is not guaranteed to be paired
// with a held slot, and a slot released for nothing would be another cluster's.
func (cluster *Cluster) releaseBackupSlot() {
	for {
		held := cluster.backupSlotsHeld.Load()
		if held <= 0 {
			return
		}
		if cluster.backupSlotsHeld.CompareAndSwap(held, held-1) {
			cluster.ServerGlobals.ReleaseBackupSlot()
			return
		}
	}
}

// releaseBackupSlots gives back every global backup slot this cluster still holds. A stopped
// cluster (deleted, or replication-manager stopping) no longer runs the monitor loop whose state
// resolution gives them back: held by a deleted cluster, they were taken from every other cluster
// until a restart.
func (cluster *Cluster) releaseBackupSlots() {
	for cluster.backupSlotsHeld.Load() > 0 {
		cluster.releaseBackupSlot()
	}
}
