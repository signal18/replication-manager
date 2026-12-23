// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integration of the GNU General Public License v3

package cluster

import (
	"reflect"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
)

// notAReplPluginSetting: the fields of a plugin TOML that no replication-plugin-* setting renders:
// the plugin's identity, its endpoints, what it reads and where it starts, the per-index target
// fields (written by writeReplPluginIndexes from the index's own definition and its target app) and
// the S3 stream's own. Any other field must be rendered by applyReplPluginSettings.
var notAReplPluginSetting = map[string]bool{
	"Plugin": true, "Enabled": true, "Mode": true, "ServerID": true, "Source": true, "Target": true,
	"StateTarget": true, "TargetMembers": true, "TargetTTL": true, "TargetHash": true, "TargetVnodes": true,
	"TargetMemoryMB": true, "TargetDiskMB": true, "TargetTags": true, "TargetFormat": true, "TargetPayload": true,
	"TargetName": true, "TargetRoutingKey": true, "TargetSchemaRegistry": true, "Rules": true,
	"BatchSize": true, "StartGTID": true, "BatchMB": true, "RestoreBatchTimeoutMs": true,
	"SourceChannel": true, "Destination": true, "SourceCluster": true, "Indexes": true,
	"SourceKind": true, "SourceOptions": true, "SchemaMap": true, "Role": true, "Transport": true, "S3": true,
}

// every setting away from the value that renders a zero field
func allSetConf(dir string) *config.Config {
	return &config.Config{WorkingDir: dir, ReplicationPluginDestination: "innodb", ProvMem: "16384",
		ReplicationPluginCheckpointInterval: 7, ReplicationPluginMaxPendingMB: 4096, ReplicationPluginInitWriterMemoryMB: 1280,
		ReplicationPluginRocksdbCommitRows: 1000, ReplicationPluginMergeInterval: 30, ReplicationPluginMergeIntervalMax: 300,
		ReplicationPluginThreads: 16, ReplicationPluginThreadsMax: 32, ReplicationPluginRebuildThreads: 4,
		ReplicationPluginDdlTimeout: 9, ReplicationPluginSwitchTimeout: 11, ReplicationPluginPackThreads: 3,
		ReplicationPluginRestoreBatchGB: 2, ReplicationPluginSpoolMaxGB: 5, ReplicationPluginSortKeyMemoryMB: 128, ReplicationPluginReloadShadow: false,
		ReplicationPluginLoadPkOrder: false, ReplicationPluginInitLanes: false, ReplicationPluginLoadPkRebuild: true,
		ReplicationPluginIndexPkOnly: false, ReplicationPluginColumnstoreVersions: true, ReplicationPluginColumnstoreCpimport: true,
		BindAddr: "0.0.0.0", SchedulerSenderPorts: "4444-4450", ReplicationPluginS3Compression: "zstd",
		ReplicationPluginManticorePerPartition: false, ReplicationPluginManticoreRtMemLimit: 256}
}

// Every field of a plugin TOML is either rendered from the settings (applyReplPluginSettings) or
// declared not to be a setting: a new field added to wire.Config and forgotten here fails, instead of
// an index TOML keeping an old main TOML's value (max_pending_mb, the writer memory,
// columnstore_versions, 08/12).
func TestReplPluginSettingsAllRendered(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: allSetConf(t.TempDir())}
	var cfg wire.Config
	cl.applyReplPluginSettings(&cfg)
	v, ty := reflect.ValueOf(cfg), reflect.TypeOf(cfg)
	for i := 0; i < ty.NumField(); i++ {
		f := ty.Field(i)
		rendered := !v.Field(i).IsZero()
		if notAReplPluginSetting[f.Name] && rendered {
			t.Errorf("%s is declared not a setting but applyReplPluginSettings renders it", f.Name)
		}
		if !notAReplPluginSetting[f.Name] && !rendered {
			t.Errorf("%s is neither rendered by applyReplPluginSettings nor declared in notAReplPluginSetting", f.Name)
		}
	}
}

// An index's TOML, and the main TOML, take every setting from the configuration in force, field by
// field, whatever an older main TOML held (here: none of them, as a main TOML written before them).
func TestIndexTomlRendersEverySetting(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: allSetConf(t.TempDir())}
	old := wire.Config{Plugin: CanonicalReplicationPluginName("innodb"), Enabled: true, SourceCluster: "tpcc",
		Source: wire.Endpoint{Host: "db1.tpcc", Port: 3306}, Target: wire.Endpoint{Host: "db1.dwh", Port: 3306}, ServerID: 7}
	if err := writeReplPluginConfig(cl.analyticPluginPath(), old); err != nil {
		t.Fatal(err)
	}
	e := config.ReplicationPluginIndex{Name: "r", Mode: "table", Tables: []string{"app.r"}, SlaveSchema: "dwh_r"}
	if err := cl.Conf.PutReplicationPluginIndex(e); err != nil {
		t.Fatal(err)
	}
	if err := cl.writeReplPluginIndexes(); err != nil {
		t.Fatal(err)
	}
	var want wire.Config
	cl.applyReplPluginSettings(&want)
	e = cl.Conf.ReplicationPluginIndexList()[0]
	perIndex := map[string]any{"MergeIntervalMs": cl.indexMergeInterval(e) * 1000, "MergeIntervalMaxMs": cl.indexMergeIntervalMax(e) * 1000,
		"RestoreBatchMB": indexPartMB(e, want.RestoreBatchMB)}
	for name, path := range map[string]string{"index": cl.analyticIndexPath("r"), "main": cl.analyticPluginPath()} {
		var got wire.Config
		if _, err := toml.DecodeFile(path, &got); err != nil {
			t.Fatal(err)
		}
		gv, wv, ty := reflect.ValueOf(got), reflect.ValueOf(want), reflect.TypeOf(want)
		for i := 0; i < ty.NumField(); i++ {
			f := ty.Field(i).Name
			if notAReplPluginSetting[f] {
				continue
			}
			exp := wv.Field(i).Interface()
			if p, ok := perIndex[f]; ok && name == "index" {
				exp = p
			}
			if !reflect.DeepEqual(gv.Field(i).Interface(), exp) {
				t.Errorf("%s TOML: %s = %v, the settings render %v", name, f, gv.Field(i).Interface(), exp)
			}
		}
	}
}
