// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Stephane Varoqui <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package config

import "fmt"

// scheduler-jobs-mode: how the database jobs get their tasks and report them. The value is
// read live by replication-manager and rendered into each server's jobs script
// (SVC_CONF_ENV_JOBS_MODE), where it stays until the script is upgraded: both sides take any
// value but api as sql.
const (
	// ConstSchedulerJobsModeAPI: the jobs ask the API for their tasks and report through it,
	// nothing is written in the database (the default).
	ConstSchedulerJobsModeAPI = "api"
	// ConstSchedulerJobsModeSQL: the jobs poll the replication_manager_schema.jobs table.
	ConstSchedulerJobsModeSQL = "sql"
)

// ValidateSchedulerJobsMode checks a scheduler-jobs-mode value: api or sql, nothing else. An
// empty value or a word such as "undefined" (what a select sends when it has no value) would
// silently run the jobs in sql mode, and a reseed waits for its listener in the mode
// replication-manager reads while the running script reports in the mode it was rendered with.
func ValidateSchedulerJobsMode(v string) error {
	switch v {
	case ConstSchedulerJobsModeAPI, ConstSchedulerJobsModeSQL:
		return nil
	}
	return fmt.Errorf("scheduler-jobs-mode must be %s or %s, got %q", ConstSchedulerJobsModeAPI, ConstSchedulerJobsModeSQL, v)
}
