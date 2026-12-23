// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/utils/state"
)

// The volumes of a pushed service definition follow it: the backend grows them
// (plugins/orchestrators/opensvc volume_push.go, GrowDefinitionVolumes); the cluster keeps their
// refusals as a state of the config domain.

// ErrVolumeResizeRefused in the config domain, never a reprovision; the next push asks again.
//
// A tmpfs volume (the shm pool) grows live: om3 remounts it with the new size, and the
// containers that bind-mount it see it at once. Its size must also be the one every later mount
// takes: a volume made by an older om3 has its size in fs#N.mnt_opt (size=512m) and no size
// keyword, so the next start mounted the old size again. Its fs sections get
// size = {DEFAULT.size}, the layout om3 now makes, and lose the size= of mnt_opt (which om3
// would otherwise report ignored, a warn on the volume). A tmpfs volume down (its service
// stopped) cannot be remounted: om3 records the size and reports the resize failed; its next
// start mounts the new size, which is not a refusal.

// ErrVolumeResizeRefused: the orchestrator refused to grow a volume to the size its pushed
// service definition declares (config domain).
const ErrVolumeResizeRefused = "WARN0384"

type volumeResizeRefusals struct {
	sync.Mutex
	m map[string]volumeResizeRefusal // by volume object path
}

func (cluster *Cluster) setVolumeResizeRefusal(path string, r *volumeResizeRefusal) {
	v := &cluster.volumeResizeRefusals
	v.Lock()
	defer v.Unlock()
	if r == nil {
		delete(v.m, path)
		return
	}
	if v.m == nil {
		v.m = map[string]volumeResizeRefusal{}
	}
	v.m[path] = *r
}

// checkVolumeResizeRefusals keeps ErrVolumeResizeRefused open, in the config domain, while a
// refusal stands; a refusal whose server or app is gone is dropped. No I/O.
func (cluster *Cluster) checkVolumeResizeRefusals() {
	if cluster.ConfigStateMachine == nil {
		return
	}
	v := &cluster.volumeResizeRefusals
	v.Lock()
	descs := make([]string, 0, len(v.m))
	for path, r := range v.m {
		if (r.Server && cluster.GetServerFromURL(r.OwnerID) == nil) || (!r.Server && cluster.GetAppFromName(r.OwnerID) == nil) {
			delete(v.m, path)
			continue
		}
		descs = append(descs, fmt.Sprintf("%s of %s to %s: %s", path, r.Owner, r.Size, r.Reason))
	}
	v.Unlock()
	if len(descs) == 0 {
		cluster.ConfigStateMachine.DeleteState(ErrVolumeResizeRefused)
		return
	}
	sort.Strings(descs)
	cluster.ConfigStateMachine.AddState(ErrVolumeResizeRefused, state.State{
		ErrType: "WARNING",
		ErrKey:  ErrVolumeResizeRefused,
		ErrDesc: fmt.Sprintf(clusterError[ErrVolumeResizeRefused], strings.Join(descs, "; ")),
		ErrFrom: "CONFIG",
	})
}

// openSVCGrowDefinitionVolumes grows the volume objects of a pushed definition (the backend's
// GrowDefinitionVolumes) through the push's connection.
func (cluster *Cluster) openSVCGrowDefinitionVolumes(svc opensvc.Collector, serviceName, node string, definition []byte, owner, ownerID string, server bool) {
	cluster.openSVCBackendWith(svc).GrowDefinitionVolumes(serviceName, node, definition, owner, ownerID, server)
}
