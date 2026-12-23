// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The Parquet-files destination (target-engine s3files, the enterprise repl-mariadb-s3files-cdc,
// preview in 4.0.1): its indexes write into a bucket of one of the cluster's S3 providers,
// replication-plugin-s3files-s3-provider (empty: the off switch, no s3files index runs). The plugin
// gets the provider's endpoint, region and the bucket as its settings (REPMAN_REPL_SETTING_*) and
// its keys as the core's S3 keys (REPMAN_REPLPLUGIN_S3_*), in its environment only (F9, F10). A
// value the cluster's [[repl-plugin]] entry of the plugin sets wins. A provider reached with the
// Cloud18 SSO is not taken yet (its keys live an hour and must be renewed in the running plugin).

// SetReplicationS3FilesProvider sets the provider of the s3files indexes: one of the cluster's
// providers with its own keys, or empty (the off switch).
func (cluster *Cluster) SetReplicationS3FilesProvider(value string) error {
	v := strings.TrimSpace(value)
	if v != "" {
		p, ok := cluster.s3ProviderNamed(v)
		if !ok {
			return fmt.Errorf("invalid value for replication-plugin-s3files-s3-provider: %q is not an S3 provider of the cluster", v)
		}
		if p.Cloud18SSO {
			return fmt.Errorf("invalid value for replication-plugin-s3files-s3-provider: %q is reached with the Cloud18 SSO, not taken by the Parquet-files destination yet: a provider with its own keys", v)
		}
	}
	cluster.Conf.ReplicationPluginS3FilesS3Provider = v
	return nil
}

// replS3FilesEnv is the environment of an s3files plugin for its bucket: what set has not set
// already (the [[repl-plugin]] entry wins). Without a provider, nothing: the plugin stops with the
// reason (no bucket).
func (cluster *Cluster) replS3FilesEnv(set []string) []string {
	name := strings.TrimSpace(cluster.Conf.ReplicationPluginS3FilesS3Provider)
	if name == "" {
		return nil
	}
	p, ok := cluster.s3ProviderNamed(name)
	if !ok || p.Cloud18SSO {
		return nil
	}
	endpoint, region, accessKey, secretKey := cluster.resolveProviderEffectiveValues(&p)
	bucket := cluster.Conf.ReplicationPluginS3FilesBucket
	if bucket == "" {
		bucket = strings.Trim(p.Bucket, "/")
	}
	if bucket == "" {
		bucket = "repman-cdc"
	}
	has := map[string]bool{}
	for _, kv := range set {
		if k, _, ok := strings.Cut(kv, "="); ok {
			has[k] = true
		}
	}
	var env []string
	add := func(k, v string) {
		if v != "" && !has[k] {
			env = append(env, k+"="+v)
		}
	}
	add(wire.EnvReplSettingPrefix+"ENDPOINT", endpoint)
	add(wire.EnvReplSettingPrefix+"REGION", region)
	add(wire.EnvReplSettingPrefix+"BUCKET", bucket)
	add(wire.EnvReplSettingPrefix+"PREFIX", cluster.Conf.ReplicationPluginS3FilesPrefix)
	add(wire.EnvReplSettingPrefix+"ENSURE_BUCKET", "true")
	add(wire.EnvS3AccessKey, accessKey)
	add(wire.EnvS3SecretKey, secretKey)
	return env
}
