// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"fmt"

	"github.com/signal18/replication-manager/config"
)

// What a namespace holds for the sidecars and jobs of its services, besides what
// CreateNamespace wrote: the sensor's credential and script, the jobs key, the monitor's URL for
// a namespace that only ever had apps. Each write is idempotent and called at every provision.

// SensorPrerequisites are the keys the sensor sidecar needs in the namespace's env objects.
type SensorPrerequisites struct {
	Namespace string
	// APIKey is the derived system credential the sidecar logs in with (SENSOR_API_KEY in the
	// env secret); empty: not written.
	APIKey string
	// ScriptKey names the env config key of the sensor script (APP_JOB_SCRIPT_<hash>); Script
	// reads the script, only when the key is not there yet.
	ScriptKey string
	Script    func() ([]byte, error)
}

// EnsureSensorPrerequisites makes sure a namespace can run the sensor sidecar: the `env` SECRET
// holds SENSOR_API_KEY (the derived system credential the sidecar logs in with) and the `env`
// CONFIG holds the current app_job.sh under its key. Idempotent and called at every app/proxy
// provision, because the maps routine only adds keys when it creates the objects: a namespace
// provisioned before the sensor existed never got the key (live 2026-10-04: the sidecar ran and
// exited "missing env"), so neither its proxies nor its apps ever reported.
func (b *Backend) EnsureSensorPrerequisites(p SensorPrerequisites) error {
	if p.APIKey != "" {
		if err := b.PublishEnvSecret(p.Namespace, "SENSOR_API_KEY", p.APIKey); err != nil {
			return fmt.Errorf("publish sensor credential key: %w", err)
		}
	}
	return b.PublishSensorScript(p.Namespace, p.ScriptKey, p.Script)
}

// PublishEnvSecret writes key=value in the namespace's `env` SECRET when it is not there with
// that value. V3: create-or-update, but only when the key differs: the daemon restarts every
// service that reads a rewritten key, everywhere, even on an identical value (live 2026-10-28:
// each definition refresh restarted all the flex instances of an app). V2: an existing key is
// fine. The value is never logged. A failed read (missing key or not) falls through to the
// write: converging on the right value beats skipping it, at the cost of one restart of the
// readers.
func (b *Backend) PublishEnvSecret(ns, key, value string) error {
	svc := b.Svc
	if svc.IsV3() {
		if cur, err := svc.GetSecretKeyValueV3(ns, EnvObject, key); err == nil && string(cur) == value {
			return nil
		}
	}
	if err := svc.CreateSecretKeyValue(ns, EnvObject, key, value); err != nil && !IsAlreadyExists(err) {
		return err
	}
	return nil
}

// PublishSensorScript makes sure the namespace `env` config object holds the sensor script
// under key. Idempotent: an existing key is left alone (a new script version is a new key).
func (b *Backend) PublishSensorScript(ns, key string, script func() ([]byte, error)) error {
	svc := b.Svc
	// Version-dispatching helpers (V3 daemon API over h2, V2 relay otherwise): the V2 ones
	// fail "tls: no application protocol" against an om3 daemon (live 2026-10-04).
	if keys, err := svc.ListConfigKeys(ns, EnvObject); err == nil {
		for _, k := range keys {
			if k == key {
				return nil
			}
		}
	}
	content, err := script()
	if err != nil {
		return err
	}
	if err := svc.CreateConfigKeyValue(ns, EnvObject, key, string(content)); err != nil {
		return fmt.Errorf("publish app sensor script key %s: %w", key, err)
	}
	b.Log(config.LvlInfo, "Published app sensor script as config key env/%s", key)
	return nil
}

// EnsureAppNamespaceEnv makes sure the namespace `env` config and secret objects exist and tell
// where replication-manager is (url). The database provisioning creates them (CreateNamespace);
// a namespace that only ever had apps never got them, so the sensor sidecar and the jobs init
// container started without REPLICATION_MANAGER_URL (live 2026-10-05: wget "bad address", an
// empty URL). Idempotent; an error is logged, the app provisioning goes on.
func (b *Backend) EnsureAppNamespaceEnv(ns, agent, url string) {
	svc := b.Svc
	if err := svc.CreateConfig(ns, EnvObject, agent); err != nil && !IsAlreadyExists(err) {
		b.Log(config.LvlWarn, "Can not create the namespace env config: %s", err)
		return
	}
	if err := svc.CreateSecret(ns, EnvObject, agent); err != nil && !IsAlreadyExists(err) {
		b.Log(config.LvlWarn, "Can not create the namespace env secret: %s", err)
	}
	if err := svc.CreateConfigKeyValue(ns, EnvObject, "REPLICATION_MANAGER_URL", url); err != nil && !IsAlreadyExists(err) {
		b.Log(config.LvlWarn, "Can not add key to config: %s %s ", "REPLICATION_MANAGER_URL", err)
	}
}

// PublishJobsKey publishes the cluster's jobs key as env/JOBS_API_KEY, which the jobs volume
// maps; nothing without a persistent key (the volume then maps the database password only).
func (b *Backend) PublishJobsKey(ns, key string) error {
	if key == "" {
		return nil
	}
	if err := b.PublishEnvSecret(ns, "JOBS_API_KEY", key); err != nil {
		return fmt.Errorf("publish the jobs key: %w", err)
	}
	return nil
}
