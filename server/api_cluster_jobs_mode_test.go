// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// scheduler-jobs-mode takes api or sql only: "undefined" (a select without a value), an empty
// value or any other word is refused and the mode kept, so it never reaches the jobs scripts.
func TestSetClusterSettingSchedulerJobsMode(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	cl.Conf.SchedulerJobsMode = config.ConstSchedulerJobsModeAPI
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	for _, v := range []string{"undefined", "", "API", "sql "} {
		if err := repman.setClusterSetting(cl, "scheduler-jobs-mode", v); err == nil {
			t.Fatalf("scheduler-jobs-mode %q must be refused", v)
		}
		if cl.Conf.SchedulerJobsMode != config.ConstSchedulerJobsModeAPI {
			t.Fatalf("a refused value must leave the mode as it was, got %q", cl.Conf.SchedulerJobsMode)
		}
	}
	if err := repman.setClusterSetting(cl, "scheduler-jobs-mode", "sql"); err != nil || cl.Conf.SchedulerJobsMode != config.ConstSchedulerJobsModeSQL {
		t.Fatalf("sql is a mode: err %v, mode %q", err, cl.Conf.SchedulerJobsMode)
	}
	if err := repman.setClusterSetting(cl, "scheduler-jobs-mode", "api"); err != nil || cl.Conf.SchedulerJobsMode != config.ConstSchedulerJobsModeAPI {
		t.Fatalf("api is a mode: err %v, mode %q", err, cl.Conf.SchedulerJobsMode)
	}
}

// scheduler-jobs-cli-fetch is a cluster switch: toggled, and set on or off by value.
func TestSwitchClusterSettingSchedulerJobsCliFetch(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	cl.Conf.SchedulerJobsCliFetch = true
	repman := newTestRepmanWithCluster(t, cl.Name, cl)

	if err := repman.switchClusterSettings(cl, "scheduler-jobs-cli-fetch"); err != nil || cl.Conf.SchedulerJobsCliFetch {
		t.Fatalf("switched off: err %v, value %v", err, cl.Conf.SchedulerJobsCliFetch)
	}
	if err := repman.setClusterSetting(cl, "scheduler-jobs-cli-fetch", "true"); err != nil || !cl.Conf.SchedulerJobsCliFetch {
		t.Fatalf("set on: err %v, value %v", err, cl.Conf.SchedulerJobsCliFetch)
	}
}
