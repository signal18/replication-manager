// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Stephane Varoqui <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/share"
)

// App jobs sidecar (#1850): an app whose configurator engine ships a jobs script
// (share/scripts/<engine>_job.sh, PostgreSQL today) gets, next to its container:
//
//   - an init container that downloads replication-manager-cli into the `jobs` directory
//     of the app's first volume, the way the database init container does (same URL,
//     refreshed when the server version changes);
//   - a `jobs` sidecar from the app's own image (the engine tools are there), in the same
//     network namespace, that runs the script: it polls the jobs table replication-manager
//     fills and streams each task's output back with `replication-manager-cli stream`.
//
// The script travels as the config key appJobsScriptKey of the app, like the configurator
// script; the app's variables and secrets are the sidecar's environment.

const (
	appJobsScriptKey = "APP_JOBS_SCRIPT"
	appJobsDir       = "jobs"
	appJobsMount     = "/jobs"
)

// appStartScriptKey carries the engine's start script (share/scripts/<engine>_start.sh):
// what the engine container runs before the engine itself -- write the rendered
// configuration, seed a standby -- so the template's start command stays one line and the
// logic is versioned with replication-manager.
const appStartScriptKey = "APP_START_SCRIPT"

// appStartScript returns the start script of the app's engine, "" when it has none.
func appStartScript(app *App) string {
	return appEngineScript(app, "start")
}

// appEngineScript reads share/scripts/<type>_<kind>.sh of the configurator type the app's monitor
// declares (postgres_start.sh, postgres_job.sh).
func appEngineScript(app *App, kind string) string {
	if app == nil || app.AppConfig == nil {
		return ""
	}
	engine := appConfiguratorTypeOf(app.AppConfig)
	if engine == "" {
		return ""
	}
	b, err := share.EmbededDbModuleFS.ReadFile("scripts/" + engine + "_" + kind + ".sh")
	if err != nil {
		return ""
	}
	return string(b)
}

// appJobsScript returns the jobs script of the app's engine, "" when it has none.
func appJobsScript(app *App) string {
	return appEngineScript(app, "job")
}

// postgresWalArchiveMount is the WAL archive directory of a PostgreSQL engine app, on its
// first volume, mounted in the engine container (archive_command copies the completed
// segments there, postgres_start.sh) and in the jobs sidecar (which ships them to
// replication-manager, task pgwalarchive); "" for other engines or without a volume.
func postgresWalArchiveMount(app *App) string {
	if app == nil || app.AppConfig == nil || appConfiguratorTypeOf(app.AppConfig) != configurator.TypePostgres || app.AppConfig.Deployment == nil {
		return ""
	}
	vols := app.AppConfig.Deployment.Storages.Volumes
	if len(vols) == 0 || vols[0] == nil || vols[0].Name == "" {
		return ""
	}
	return vols[0].Name + "/wal_archive:" + postgresWalArchiveDir
}

// postgresWalArchiveDir is where the engine container and its jobs sidecar see the archive
const postgresWalArchiveDir = "/var/lib/postgresql/wal_archive"

// appJobsVolumeMount is the mount of the jobs directory, on the app's first volume; ""
// when the app has no volume (no jobs sidecar then: the client has nowhere to land).
func appJobsVolumeMount(app *App) string {
	if app.AppConfig.Deployment == nil {
		return ""
	}
	vols := app.AppConfig.Deployment.Storages.Volumes
	if len(vols) == 0 || vols[0] == nil || vols[0].Name == "" {
		return ""
	}
	return vols[0].Name + "/" + appJobsDir + ":" + appJobsMount
}

// appJobsInitCommand downloads the client when it is missing or the server moved to
// another version. /api/version and the static binary need no token.
func appJobsInitCommand() string {
	return `-c 'U=$REPLICATION_MANAGER_URL; V=$(wget --no-check-certificate -q -O- $U/api/version); ` +
		`if [ "$V" != "$(cat ` + appJobsMount + `/version 2>/dev/null)" ] || [ ! -x ` + appJobsMount + `/replication-manager-cli ]; then ` +
		`wget --no-check-certificate -q -O ` + appJobsMount + `/replication-manager-cli.new $U/static/configurator/bin/replication-manager-cli && ` +
		`mv ` + appJobsMount + `/replication-manager-cli.new ` + appJobsMount + `/replication-manager-cli && ` +
		`chmod 0755 ` + appJobsMount + `/replication-manager-cli && echo "$V" > ` + appJobsMount + `/version; fi'`
}
