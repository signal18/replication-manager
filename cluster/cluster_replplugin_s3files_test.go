// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// An index of target-engine s3files (or parquet) is routed to the enterprise Parquet-files plugin,
// known by name even without its binary, never a child destination nor an app engine.
func TestS3FilesIndexEngineRouting(t *testing.T) {
	var cl *Cluster
	for _, e := range []string{"s3files", "Parquet", " S3FILES "} {
		if got := cl.IndexEngineDestination(e); got != ReplicationPluginMariaDBS3FilesCDC {
			t.Fatalf("engine %q routed to %q", e, got)
		}
	}
	d, ok := cdcPluginOf("replplugin-s3files")
	if !ok || d.name != ReplicationPluginMariaDBS3FilesCDC || d.manifest.Tier != config.ConstArchiveTierEnterprise {
		t.Fatalf("plugin %+v %v", d, ok)
	}
	if !config.IsBucketIndexEngine("parquet") || config.IsAppIndexEngine("s3files") {
		t.Fatal("s3files is a bucket engine, not an app engine")
	}
	for _, k := range KnownChildDestinations() {
		if k.Short == "s3files" {
			t.Fatal("s3files is not a child destination")
		}
	}
	if gone := cl.replPluginIndexTablesGone(config.ReplicationPluginIndex{TargetEngine: "s3files", SlaveSchema: "dw", SlaveTable: "t"}); gone != nil {
		t.Fatalf("tables gone %v", gone)
	}
}

// The s3files plugin gets its bucket from the cluster's provider, the keys only in its environment;
// a [[repl-plugin]] value wins; no provider, nothing (the off switch); an SSO provider is refused.
func TestS3FilesEnvFromProvider(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.s3Providers.providers = []config.S3Provider{
		{Name: "lake", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "http://rustfs1:9000", Region: "eu", AccessKey: "ak", SecretKey: "sk"},
		{Name: "sso", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3", Cloud18SSO: true},
	}
	if env := cl.replS3FilesEnv(nil); env != nil {
		t.Fatalf("no provider set, env %v", env)
	}
	if err := cl.SetReplicationS3FilesProvider("sso"); err == nil {
		t.Fatal("an SSO provider must be refused")
	}
	if err := cl.SetReplicationS3FilesProvider("nope"); err == nil {
		t.Fatal("an unknown provider must be refused")
	}
	if err := cl.SetReplicationS3FilesProvider("lake"); err != nil {
		t.Fatal(err)
	}
	cl.Conf.ReplicationPluginS3FilesPrefix = "dw"
	env := cl.replS3FilesEnv([]string{"REPMAN_REPL_SETTING_BUCKET=mine"})
	want := map[string]bool{
		"REPMAN_REPL_SETTING_ENDPOINT=http://rustfs1:9000": true, "REPMAN_REPL_SETTING_REGION=eu": true,
		"REPMAN_REPL_SETTING_PREFIX=dw": true, "REPMAN_REPL_SETTING_ENSURE_BUCKET=true": true,
		"REPMAN_REPLPLUGIN_S3_ACCESS_KEY=ak": true, "REPMAN_REPLPLUGIN_S3_SECRET_KEY=sk": true,
	}
	if len(env) != len(want) {
		t.Fatalf("env %v", env)
	}
	for _, kv := range env {
		if !want[kv] {
			t.Fatalf("unexpected %s in %v", kv, env)
		}
	}
	if err := cl.SetReplicationS3FilesProvider(""); err != nil || cl.replS3FilesEnv(nil) != nil {
		t.Fatal("empty is the off switch")
	}
}
