package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// All next query will not use binlog, except changing database via USE
// NoBinlogConn is a single pooled connection whose session runs with sql_log_bin=0. Its
// Close discards the connection instead of returning it to the pool: a pooled connection
// keeps its session variables, so a later user of server.Conn would write without
// binlogging, silently out of replication (#1978).
type NoBinlogConn struct {
	*sqlx.Conn
}

// Close drops the connection from the pool (driver.ErrBadConn from Raw marks it bad).
func (c *NoBinlogConn) Close() error {
	if c == nil || c.Conn == nil {
		return nil
	}
	_ = c.Conn.Raw(func(any) error { return driver.ErrBadConn })
	// Raw returning ErrBadConn already closed it: ErrConnDone is the expected answer.
	if err := c.Conn.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
		return err
	}
	return nil
}

func (server *ServerMonitor) GetConnNoBinlog(db *sqlx.DB) (*NoBinlogConn, error) {
	return server.GetConnNoBinlogCtx(context.Background(), db)
}

// GetConnNoBinlogCtx is GetConnNoBinlog with a context for preparing the connection: obtaining it (the dial, the handshake and
// the authentication) and the sql_log_bin=0 statement that follows. The context's end abandons either; the statement also has
// its own JobTimeout, taken from the context's deadline when that is earlier, so the earlier of the two ends it. A connection
// that could not be prepared is dropped from the pool (NoBinlogConn.Close) and not returned. GetConnNoBinlog passes a context
// without a deadline: the dial then depends on the driver's connect and read timeouts only, and the statement on JobTimeout only.
func (server *ServerMonitor) GetConnNoBinlogCtx(ctx context.Context, db *sqlx.DB) (*NoBinlogConn, error) {
	if db == nil {
		return nil, nil
	}

	conn, err := db.Connx(ctx)
	if err != nil {
		return nil, fmt.Errorf("Error getting single connection, %s", err)
	}

	// derived from the caller's context: a deadline of the caller that is earlier than JobTimeout ends the statement first
	ctx, cancel := context.WithTimeout(ctx, JobTimeout)
	defer cancel()

	if server.DBVersion != nil && server.DBVersion.IsPostgreSQL() {
		// no binary log to keep the connection out of
		return &NoBinlogConn{conn}, nil
	}
	_, err = conn.ExecContext(ctx, "set session sql_log_bin=0")
	if err != nil {
		(&NoBinlogConn{conn}).Close()
		return nil, fmt.Errorf("Error disabling binlog, %s", err)
	}

	return &NoBinlogConn{conn}, nil
}

// This function will execute query and will use default read timeout
func (server *ServerMonitor) ConnGetQuery(conn *sqlx.Conn, dest interface{}, query string, args ...interface{}) error {
	cluster := server.ClusterGroup
	if conn == nil {
		return errors.New("No connection established")
	}

	return server.ConnGetQueryWithTimeout(conn, time.Duration(cluster.Conf.ReadTimeout)*time.Second, dest, query, args...)
}

// This function will execute query and will use default read timeout
func (server *ServerMonitor) ConnGetQueryWithTimeout(conn *sqlx.Conn, timeout time.Duration, dest interface{}, query string, args ...interface{}) error {
	if conn == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	err := conn.GetContext(ctx, dest, query, args...)
	if err != nil {
		return fmt.Errorf("Error get query (%s): %s", query, err)
	}

	return nil
}

// This function will execute query and will use default read timeout
func (server *ServerMonitor) ConnSelectQuery(conn *sqlx.Conn, dest interface{}, query string, args ...interface{}) error {
	cluster := server.ClusterGroup
	if conn == nil {
		return errors.New("No connection established")
	}

	return server.ConnSelectQueryWithTimeout(conn, time.Duration(cluster.Conf.ReadTimeout)*time.Second, dest, query, args...)
}

// This function will execute query and will use default read timeout
func (server *ServerMonitor) ConnSelectQueryWithTimeout(conn *sqlx.Conn, timeout time.Duration, dest interface{}, query string, args ...interface{}) error {
	if conn == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	err := conn.SelectContext(ctx, dest, query, args...)
	if err != nil {
		return fmt.Errorf("Error select query (%s): %s", query, err)
	}

	return nil
}

// This function will execute query and will use default read timeout
func (server *ServerMonitor) ConnExecQuery(conn *sqlx.Conn, query string, args ...interface{}) (sql.Result, error) {
	cluster := server.ClusterGroup
	if conn == nil {
		return nil, errors.New("No connection established")
	}

	return server.ConnExecQueryWithTimeout(conn, time.Duration(cluster.Conf.ReadTimeout)*time.Second, query, args...)
}

// This function will execute query and will use parameter for timeout
func (server *ServerMonitor) ConnExecQueryWithTimeout(conn *sqlx.Conn, timeout time.Duration, query string, args ...interface{}) (sql.Result, error) {
	if conn == nil {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	res, err := conn.ExecContext(ctx, query, args...)
	if err != nil {
		return res, fmt.Errorf("Error exec query (%s): %s", query, err)
	}

	return res, nil
}

func isTableMissingError(err error) bool {
	// Customize this function to match your specific DB error code for a missing table
	return err != nil && strings.HasSuffix(err.Error(), "doesn't exist")
}

func isNoConnPoolError(err error) bool {
	// Customize this function to match your specific DB error code for a missing table
	return err != nil && strings.HasPrefix(err.Error(), "No connection pool")
}

func (server *ServerMonitor) GetJobCount(conn *sqlx.Conn, task string, state int) (int, error) {
	cluster := server.ClusterGroup

	// Query to count rows
	// the live task only (done=0): a finished or failed one of the same name keeps its last state,
	// and a leftover state=2 row would read as a receiver ready while none listens
	query := "SELECT COUNT(*) FROM replication_manager_schema.jobs WHERE task=? AND state=? AND done=0"

	// Create the initial context with timeout
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cluster.Conf.ReadTimeout)*time.Second)
	defer cancel() // Ensure the context is canceled when the function exits

	var count int

	// Attempt to get the job count
	err := conn.GetContext(ctx, &count, query, task, state)
	if err != nil {
		// Check if the table is missing
		if isTableMissingError(err) {
			// Try to create the jobs table
			if err2 := server.JobsCreateTable(); err2 != nil {
				return 0, fmt.Errorf("failed to create jobs table: %v", err2)
			}

			// Create a new context for retrying the query
			ctx, cancel = context.WithTimeout(context.Background(), time.Duration(cluster.Conf.ReadTimeout)*time.Second)
			defer cancel() // Cancel the new context as well

			// Retry the query after creating the table
			err = conn.GetContext(ctx, &count, query, task, state)
			if err != nil {
				return 0, fmt.Errorf("failed to retrieve data on jobs table after retry: %v", err)
			}
		} else {
			return 0, fmt.Errorf("failed to retrieve data on jobs table: %v", err)
		}
	}

	// Return the count of matching rows
	return count, nil
}

// Get Tasks by state and done
func (server *ServerMonitor) GetTasksByState(conn *sqlx.Conn, args ...interface{}) ([]DBTask, error) {
	cluster := server.ClusterGroup
	tasks := make([]DBTask, 0)
	if server.IsPostgreSQLHost() {
		// no jobs table on PostgreSQL: its sidecar is driven through the API
		return tasks, nil
	}
	params := len(args)
	if params > 2 {
		return tasks, fmt.Errorf("Too many arguments for this function. Only state(int) and done(int) allowed. Received: %d", params)
	}

	query := "SELECT task ,count(*) as ct, max(id) as id FROM replication_manager_schema.jobs GROUP BY task"
	if params == 1 {
		query = "SELECT task ,count(*) as ct, max(id) as id FROM replication_manager_schema.jobs WHERE state=? GROUP BY task"
	} else if params == 2 {
		query = "SELECT task ,count(*) as ct, max(id) as id FROM replication_manager_schema.jobs WHERE state=? AND done=? GROUP BY task"
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cluster.Conf.ReadTimeout)*time.Second)
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		cancel()
		err2 := server.JobsCreateTable()
		if err2 != nil {
			return tasks, fmt.Errorf("Failed to retrieve data on jobs table: %v", err)
		}

		ctx, cancel = context.WithTimeout(context.Background(), time.Duration(cluster.Conf.ReadTimeout)*time.Second)
		rows, err = conn.QueryContext(ctx, query)
		if err != nil {
			cancel()
			return tasks, fmt.Errorf("Failed to retrieve data on jobs table: %v", err)
		}
	}
	defer rows.Close()
	defer cancel()

	for rows.Next() {
		var task DBTask
		rows.Scan(&task.task, &task.ct, &task.id)
		if task.ct > 0 {
			tasks = append(tasks, task)
		}
	}

	return tasks, nil
}
