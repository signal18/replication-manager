// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// The variable maps of an app, as the common code resolves them: what its deployment variables,
// git clones, S3 mounts and configurator render into the keys the orchestrator stores (the
// OpenSVC backend writes them in its sec and cfg objects, plugins/orchestrators/opensvc
// PushAppMaps), and the digest of that rendering, which the orchestrator keeps as the marker of
// what it holds.

// appMapsDigest is a digest of what repman renders into the app's variable maps now: its plan
// (memory, cores), its configurator's script (heap, caches) and its deployment variables as stored.
func (cluster *Cluster) appMapsDigest(app *App) string {
	h := sha256.New()
	if app.AppConfig != nil {
		fmt.Fprintf(h, "mem=%s\ncores=%s\n", cluster.GetAppMemory(app.AppConfig), cluster.GetAppCores(app.AppConfig))
		if app.AppConfig.Deployment != nil {
			vars := make([]string, 0, len(app.AppConfig.Deployment.Variables))
			for _, v := range app.AppConfig.Deployment.Variables {
				vars = append(vars, v.Type+"|"+v.Name+"|"+v.Value)
			}
			sort.Strings(vars)
			fmt.Fprintf(h, "%s\n", strings.Join(vars, "\n"))
		}
	}
	if app.ConfiguratorType() != "" {
		script, err := cluster.AppConfiguratorScript(app)
		fmt.Fprintf(h, "script=%s err=%v\n", script, err)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// appMapKey is one key of an app's maps: a secret or a config value; conditional for the
// per-agent value of a variable, bare for a name written unquoted in its error.
type appMapKey struct {
	secret, conditional, bare bool
	name, value               string
}

// appMaps are the maps of an app in the order they are written: the deployment variables (their
// per-agent keys no longer set are removed after them), then the groups resolved one by one when
// the orchestrator reaches them, so a resolution that fails stops the push where it did before.
type appMaps struct {
	variables []appMapKey
	then      []func() ([]appMapKey, error)
}

// appVariableMaps resolves the maps of the app.
func (cluster *Cluster) appVariableMaps(app *App) appMaps {
	var m appMaps
	for _, v := range app.AppConfig.Deployment.Variables {
		secret := v.Type == "secret"
		m.variables = append(m.variables, appMapKey{secret: secret, name: v.Name, value: cluster.Conf.GetDecryptedEmbedded(v.Name, v.Value)})
		for _, cd := range v.Conditional {
			cdname := config.AgentVariableName(v.Name, cd.Agent)
			m.variables = append(m.variables, appMapKey{secret: secret, conditional: true, name: cdname, value: cluster.Conf.GetDecryptedEmbedded(cdname, cd.Value)})
		}
	}

	for _, gc := range app.AppConfig.Deployment.Storages.GitClones {
		m.then = append(m.then, func() ([]appMapKey, error) {
			var keys []appMapKey
			prefix := gc.GetVariablePrefix()
			envs := gc.GetEnvVariables()
			for k, val := range envs {
				if k == config.GitVarSuffixRepo {
					if strings.HasPrefix(val, "http://") || strings.HasPrefix(val, "https://") {
						val = strings.TrimPrefix(val, "http://")
						val = strings.TrimPrefix(val, "https://")
					}
				}
				if k == config.GitVarSuffixBranch {
					if val == "" {
						val = "master"
					}
				}
				keys = append(keys, appMapKey{name: prefix + k, value: val})
			}
			keys = append(keys, appMapKey{secret: true, name: prefix + config.GitVarSuffixPass, value: cluster.Conf.GetDecryptedPassword(gc.Name, gc.GitPass)})
			return keys, nil
		})
	}

	for _, s3m := range app.AppConfig.Deployment.Storages.S3Mounts {
		m.then = append(m.then, func() ([]appMapKey, error) {
			effectiveEndpoint, err := cluster.resolveS3MountProvisioningEndpoint(app, s3m)
			if err != nil {
				return nil, err
			}
			var keys []appMapKey
			prefix := s3m.GetVariablePrefix()
			envs := s3m.GetEnvVariables()
			for k, val := range envs {
				if k == config.S3VarSuffixEndpoint {
					val = effectiveEndpoint
				} else if k == config.S3VarSuffixMountDir {
					if val == "" {
						val = "/mnt"
					}
				} else if k == config.S3VarSuffixRegion {
					if val == "" {
						val = "fr-east-1"
					}
				} else if k == config.S3VarSuffixBucket {
					if val == "" {
						val = app.Name
					}
				}
				keys = append(keys, appMapKey{name: prefix + k, value: val})
			}
			keys = append(keys, appMapKey{secret: true, name: prefix + config.S3VarSuffixSecretKey, value: cluster.Conf.GetDecryptedPassword(s3m.Name, s3m.SecretKey)})
			return keys, nil
		})
	}

	// App configurator (app_configurator.go): the files of the configurator type the app's
	// monitor declares, rendered from the database plan for an engine server (initialized from
	// the app plan the first time) or from the app's own plan, travel as one config key the
	// container start command writes out. initDBSizingFromEngineApp is a no-op for an app that
	// is not a server.
	m.then = append(m.then, func() ([]appMapKey, error) {
		if app.ConfiguratorType() == "" {
			return nil, nil
		}
		cluster.initDBSizingFromEngineApp(app)
		script, err := cluster.AppConfiguratorScript(app)
		if err != nil {
			return nil, err
		}
		return []appMapKey{{name: appConfiguratorScriptKey, value: script}}, nil
	}, func() ([]appMapKey, error) {
		var keys []appMapKey
		// PostgreSQL WAL archive (the binlog copy of PostgreSQL): follows backup-binlogs, read by
		// the start script (archive_mode, archive_command into the shared archive directory)
		if postgresWalArchiveMount(app) != "" {
			v := "off"
			if cluster.Conf.BackupBinlogs {
				v = "on"
			}
			keys = append(keys, appMapKey{bare: true, name: "PG_WAL_ARCHIVE", value: v})
		}
		// Engine start script (app_jobs.go), run by the template's start command.
		if script := appStartScript(app); script != "" {
			keys = append(keys, appMapKey{name: appStartScriptKey, value: script})
		}
		// Jobs sidecar (app_jobs.go): the engine's jobs script travels the same way.
		if script := appJobsScript(app); script != "" {
			keys = append(keys, appMapKey{name: appJobsScriptKey, value: script})
		}
		return keys, nil
	})
	return m
}

func (cluster *Cluster) getAppDeploymentVariableValue(app *App, key string) (string, bool) {
	if app == nil || app.AppConfig == nil || app.AppConfig.Deployment == nil {
		return "", false
	}

	for _, variable := range app.AppConfig.Deployment.Variables {
		if variable.Name != key {
			continue
		}

		if variable.Type == config.VariableTypeSecret {
			return cluster.Conf.GetDecryptedEmbedded(variable.Name, variable.Value), true
		}

		return variable.Value, true
	}

	return "", false
}

func (cluster *Cluster) resolveS3MountProvisioningEndpoint(app *App, s3m *config.S3Mount) (string, error) {
	if s3m == nil {
		return "", errors.New("S3 mount is nil")
	}
	// Provider-linked mounts are hydrated server-side (API add/modify paths) so
	// provisioning can safely consume the mount's effective endpoint/credentials.
	// Provisioning never calls provider GET/list APIs and does not depend on
	// credentials being returned to UI.

	if s3m.Endpoint != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlDbg,
			"S3 mount %s uses custom endpoint %s – skipping sibling-app resolution", s3m.Name, s3m.Endpoint)
		return s3m.Endpoint, nil
	}

	if s3m.Node != nil {
		return "http://" + s3m.Node.GetS3Endpoint(), nil
	}

	prefix := s3m.GetVariablePrefix()
	legacyEndpoint, _ := cluster.getAppDeploymentVariableValue(app, prefix+config.S3VarSuffixEndpoint)
	if legacyEndpoint != "" {
		node, _ := cluster.GetAppByURL(legacyEndpoint)
		if node != nil {
			s3m.Node = node
			return "http://" + s3m.Node.GetS3Endpoint(), nil
		}
	}

	fallbackAccessKey := s3m.AccessKey
	fallbackSecretKey := s3m.SecretKey
	if fallbackAccessKey == "" {
		fallbackAccessKey, _ = cluster.getAppDeploymentVariableValue(app, prefix+config.S3VarSuffixAccessKey)
	}
	if fallbackSecretKey == "" {
		fallbackSecretKey, _ = cluster.getAppDeploymentVariableValue(app, prefix+config.S3VarSuffixSecretKey)
	}

	if legacyEndpoint != "" && fallbackAccessKey != "" && fallbackSecretKey != "" {
		s3m.Endpoint = legacyEndpoint
		s3m.AccessKey = fallbackAccessKey
		s3m.SecretKey = fallbackSecretKey
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"S3 mount %s sibling-app resolution failed; reusing legacy fallback credentials", s3m.Name)
		return legacyEndpoint, nil
	}

	return "", fmt.Errorf(
		"S3 mount %s: sibling-app unresolved and no fallback credentials available (endpoint=%q, access_key=%t, secret_key=%t)",
		s3m.Name,
		legacyEndpoint,
		fallbackAccessKey != "",
		fallbackSecretKey != "",
	)
}
