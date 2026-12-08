// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The volumes that follow the app's disk are those without a size of their own.
func TestAppDiskVolumes(t *testing.T) {
	_, a := liveResizeTestApp(t)
	a.AppConfig.Deployment.Storages.Volumes = []*config.Volume{{Name: "web-drbd", PoolName: "drbd"}, {Name: "web-logs", PoolName: "zfs", Size: "5"}}
	if got := appDiskVolumes(a); !slices.Equal(got, []string{"web-drbd"}) {
		t.Fatalf("%v", got)
	}
}

// With prov-app-dynamic-resource, a new prov-app-disk-size moves the app's volumes live (no
// reprovision); a refusal is the app's tracked state, cleared by the next move that goes through;
// a backend with no live path keeps the reprovision; off, the reprovision as before.
func TestAppDiskResizeLive(t *testing.T) {
	c, a := liveResizeTestApp(t)
	a.Mutex = &sync.Mutex{} // the app's states (RecordAppError)
	a.AppConfig.ProvAppDisk = "80"
	a.AppConfig.Deployment.Storages.Volumes = []*config.Volume{{Name: "web-drbd", PoolName: "drbd"}}
	var calls []string
	c.resizerOverride = appResizer{calls: &calls, applied: true}
	if err := a.SetSetting("prov-app-disk-size", "160"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(calls) == 1 })
	if calls[0] != "disk:web:160" || a.HasReprovCookie() || a.AppConfig.ProvAppDisk != "160" {
		t.Fatalf("live: %v reprov=%v", calls, a.HasReprovCookie())
	}
	// refused: a tracked state, no reprovision
	c.resizerOverride = appResizer{calls: &calls, diskErr: errors.New("resize failed")}
	c.resizeAppDisk(a, 160, 200)
	if _, ok := a.ErrState[ErrAppDiskResize]; !ok || a.HasReprovCookie() {
		t.Fatalf("a refusal is tracked: %v reprov=%v", a.ErrState, a.HasReprovCookie())
	}
	// the next move that goes through clears it
	c.resizerOverride = appResizer{calls: &calls, applied: true}
	c.resizeAppDisk(a, 160, 200)
	if _, ok := a.ErrState[ErrAppDiskResize]; ok {
		t.Fatal("cleared by a move that went through")
	}
	// a shrink the orchestrator does not honour: no state, no reprovision (it is data)
	c.resizerOverride = appResizer{calls: &calls, diskErr: errAppDiskStaysAbove}
	c.resizeAppDisk(a, 200, 100)
	if _, ok := a.ErrState[ErrAppDiskResize]; ok || a.HasReprovCookie() {
		t.Fatal("a volume above the declared disk is no refusal")
	}
	// off: the live path is not taken
	c.Conf.ProvAppDynamicResource = false
	if a.onAppDiskResize("200", "300") {
		t.Fatal("off: no live move")
	}
	// on, but no volume follows the disk
	c.Conf.ProvAppDynamicResource = true
	a.AppConfig.Deployment.Storages.Volumes = []*config.Volume{{Name: "web-logs", Size: "5"}}
	if a.onAppDiskResize("200", "300") {
		t.Fatal("no volume follows the disk: no live move")
	}
}
