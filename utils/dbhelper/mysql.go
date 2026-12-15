// This file contains MySQL-specific utility functions.
// It provides MySQL-only operations such as errant transaction detection
// using GTID subset comparison that are not available in MariaDB or PostgreSQL.

package dbhelper

import (
	"context"
	"time"

	"github.com/jmoiron/sqlx"
)

// HaveErrantTransactions tells whether the replica holds transactions the master does not (gtid_subset), on MySQL and
// Percona with GTIDs: the caller checks the master's MySQL GTIDs, MariaDB and PostgreSQL never reach it. Bounded by
// timeout (db-servers-connect-timeout): the failover check runs it at every monitoring tick on every replica, and a
// replica a network partition cut off would hold the tick for the pool's read timeout. timeout must be positive: zero
// or less fails at once.
func HaveErrantTransactions(db *sqlx.DB, gtidMaster string, gtidSlave string, timeout time.Duration) (bool, string, error) {

	count := 0
	query := "SELECT gtid_subset(?, ?) AS slave_is_subset"
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	err := db.QueryRowxContext(ctx, query, gtidSlave, gtidMaster).Scan(&count)
	if err != nil {
		return false, query, err
	}

	if count == 0 {
		return true, query, nil
	}
	return false, query, nil
}
