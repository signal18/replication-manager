// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	osvcbackend "github.com/signal18/replication-manager/plugins/orchestrators/opensvc"
	"github.com/signal18/replication-manager/utils/state"
	"gopkg.in/ini.v1"
)

// The volumes a pushed definition sizes itself: the -shm and -sec volumes and an app volume
// with a size; the data volume ({env.size}) follows the disk paths and is left out.
func TestDefinitionVolumes(t *testing.T) {
	def := `[DEFAULT]
nodes = n1 n2

[env]
size = 20g

[volume#01]
name = {name}
pool = drbd
size = {env.size}

[volume#02]
name = {name}-sec
type = shm
size = 1m

[volume#03]
name = {name}-shm
type = shm
size = 2g

[volume#04]
name = web-logs
size = 5g

[container#db]
image = mariadb:11.8
`
	vols, err := osvcbackend.DefinitionVolumes([]byte(def), "ns1", "db1")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"db1-sec": 1 << 20, "db1-shm": 2 << 30, "web-logs": 5 << 30}
	if len(vols) != len(want) {
		t.Fatalf("%+v", vols)
	}
	rids := map[string]string{"db1-sec": "volume#02", "db1-shm": "volume#03", "web-logs": "volume#04"}
	for _, v := range vols {
		if want[v.Name] != v.Bytes || rids[v.Name] != v.Rid {
			t.Fatalf("%s: %d %s, want %d %s", v.Name, v.Bytes, v.Rid, want[v.Name], rids[v.Name])
		}
	}
}

// The shm volume rendered for a ColumnStore server is one of them, at its declared size.
func TestDefinitionVolumesColumnstoreShm(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cfg := ini.Empty()
	sec := cfg.Section("volume#03")
	for k, v := range cl.openSVCGetColumnstoreShmSection() {
		sec.Key(k).SetValue(v)
	}
	var buf bytes.Buffer
	if _, err := cfg.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	vols, err := osvcbackend.DefinitionVolumes(buf.Bytes(), "ns1", "db1")
	if err != nil || len(vols) != 1 || vols[0].Name != "db1-shm" || vols[0].Size != columnstoreShmSize || vols[0].Bytes < 1<<30 {
		t.Fatalf("%+v %v", vols, err)
	}
}

func loadVolCfg(t *testing.T, s string) *ini.File {
	t.Helper()
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, []byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A volume object's size and kind, as om3 writes them.
func TestVolumeObjectSize(t *testing.T) {
	size, tmpfs, err := osvcbackend.VolumeObjectSize(loadVolCfg(t, "[DEFAULT]\npool = shm\nsize = 512mi\n\n[fs#0]\ntype = tmpfs\ndev = none\nsize = {DEFAULT.size}\n"))
	if err != nil || size != 512<<20 || !tmpfs {
		t.Fatalf("%d %v %v", size, tmpfs, err)
	}
	size, tmpfs, err = osvcbackend.VolumeObjectSize(loadVolCfg(t, "[DEFAULT]\npool = drbd\nsize = 20g\n\n[disk#1]\ntype = drbd\n\n[fs#1]\ntype = xfs\n"))
	if err != nil || size != 20<<30 || tmpfs {
		t.Fatalf("%d %v %v", size, tmpfs, err)
	}
	if _, _, err := osvcbackend.VolumeObjectSize(loadVolCfg(t, "[DEFAULT]\npool = shm\n")); err == nil {
		t.Fatal("no size: an error")
	}
}

// A tmpfs volume of the older layout (its size in mnt_opt, no size keyword) is moved to the size
// keyword, so a grown size is the one the next mount takes; the current layout is left alone.
func TestTmpfsSizeFollowsVolume(t *testing.T) {
	legacy := loadVolCfg(t, "[DEFAULT]\npool = shm\nsize = 1048576\n\n[fs#1]\ntype = tmpfs\ndev = shmfs\nmnt = /srv/db3-sec\nmnt_opt = size=1m\n")
	if !osvcbackend.TmpfsSizeFollowsVolume(legacy) {
		t.Fatal("the legacy layout changes")
	}
	fs := legacy.Section("fs#1")
	if fs.Key("size").String() != "{DEFAULT.size}" || fs.HasKey("mnt_opt") {
		t.Fatalf("size=%q mnt_opt=%v", fs.Key("size").String(), fs.HasKey("mnt_opt"))
	}
	// other mount options are kept
	opts := loadVolCfg(t, "[DEFAULT]\nsize = 512m\n\n[fs#0]\ntype = tmpfs\nmnt_opt = size=512m,mode=1777,noexec\n")
	if !osvcbackend.TmpfsSizeFollowsVolume(opts) || opts.Section("fs#0").Key("mnt_opt").String() != "mode=1777,noexec" {
		t.Fatalf("mnt_opt=%q", opts.Section("fs#0").Key("mnt_opt").String())
	}
	current := loadVolCfg(t, "[DEFAULT]\nsize = 1mi\n\n[fs#0]\ntype = tmpfs\ndev = none\nsize = {DEFAULT.size}\nmode = 700\n")
	if osvcbackend.TmpfsSizeFollowsVolume(current) {
		t.Fatal("the current layout is left alone")
	}
	other := loadVolCfg(t, "[DEFAULT]\nsize = 1g\n\n[fs#1]\ntype = xfs\nmnt_opt = size=1m\n")
	if osvcbackend.TmpfsSizeFollowsVolume(other) || other.Section("fs#1").Key("mnt_opt").String() != "size=1m" {
		t.Fatal("a non-tmpfs fs is left alone")
	}
}

// A refused grow is WARN0384 in the config domain while it stands; cleared by a push that finds
// the volume at its size, dropped when its server is gone.
func TestVolumeResizeRefusalState(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.ConfigStateMachine = new(state.StateMachine)
	cl.ConfigStateMachine.Init()
	cl.Servers = []*ServerMonitor{{Host: "db1", Port: "3306", URL: "db1:3306"}}
	cl.setVolumeResizeRefusal("ns1/vol/db1-shm", &volumeResizeRefusal{Owner: "db1:3306", OwnerID: "db1:3306", Server: true, Size: "2g", Reason: "resize failed"})
	cl.checkVolumeResizeRefusals()
	cur := *cl.ConfigStateMachine.CurState
	if st, ok := cur[ErrVolumeResizeRefused]; !ok || !strings.Contains(st.ErrDesc, "ns1/vol/db1-shm of db1:3306 to 2g: resize failed") {
		t.Fatalf("open: %+v", cur)
	}
	cl.setVolumeResizeRefusal("ns1/vol/db1-shm", nil)
	cl.checkVolumeResizeRefusals()
	if cl.ConfigStateMachine.CurState.Search(ErrVolumeResizeRefused) {
		t.Fatal("cleared")
	}
	cl.setVolumeResizeRefusal("ns1/vol/db9-shm", &volumeResizeRefusal{Owner: "db9:3306", OwnerID: "db9:3306", Server: true, Size: "2g", Reason: "x"})
	cl.checkVolumeResizeRefusals()
	if cl.ConfigStateMachine.CurState.Search(ErrVolumeResizeRefused) || len(cl.volumeResizeRefusals.m) != 0 {
		t.Fatal("a refusal of a server gone is dropped")
	}
}

// A volume the pushed definition gained is made only on a node where the service is provisioned,
// whole or but for what it just gained (mixed); never before the service's own provision.
func TestInstanceProvisionedOn(t *testing.T) {
	states := []opensvc.InstanceStateV3{{Node: "n1", Provisioned: "mixed"}, {Node: "n2", Provisioned: "false"}, {Node: "n3", Provisioned: "true"}}
	for node, want := range map[string]bool{"n1": true, "n2": false, "n3": true, "n4": false} {
		if osvcbackend.InstanceProvisionedOn(states, node) != want {
			t.Fatalf("%s: %v", node, !want)
		}
	}
}

// The volume object is asked for once, then read until it exists; a refused provision and an
// object that never comes are errors (the refusal state), never a wait for ever.
func TestMakeVolumeObject(t *testing.T) {
	asked, reads := 0, 0
	err := osvcbackend.MakeVolumeObject(func() error { asked++; return nil }, func() (bool, error) { reads++; return reads >= 3, nil }, time.Second, time.Millisecond)
	if err != nil || asked != 1 || reads != 3 {
		t.Fatalf("%v asked %d reads %d", err, asked, reads)
	}
	if err := osvcbackend.MakeVolumeObject(func() error { return errors.New("403") }, func() (bool, error) { t.Fatal("read after a refusal"); return false, nil }, time.Second, time.Millisecond); err == nil || !strings.Contains(err.Error(), "provision refused") {
		t.Fatal(err)
	}
	if err := osvcbackend.MakeVolumeObject(func() error { return nil }, func() (bool, error) { return false, nil }, 20*time.Millisecond, 5*time.Millisecond); err == nil || !strings.Contains(err.Error(), "not there after") {
		t.Fatal(err)
	}
}
