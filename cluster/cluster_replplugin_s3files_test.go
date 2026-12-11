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
