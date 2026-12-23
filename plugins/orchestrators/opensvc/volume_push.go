// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/utils/misc"
	"gopkg.in/ini.v1"
)

// The volumes of a pushed service definition follow it. On OpenSVC v3 a volume#N of a service
// is an object of its own (<namespace>/vol/<name>), made once, at the first start or provision,
// with the size the definition declared then. A later push of the definition
// (update-opensvc-template, update-opensvc-config) rewrote the service only: a ColumnStore
// server's /dev/shm ({name}-shm), declared 2g since its workernode died on 512m, kept the 512mi
// of its volume object, cpimport's 1 GB preflight failed and every load fell back to LOAD DATA.
//
// So each push compares, for every volume#N the definition declares with a size of its own
// (a literal: the -shm and -sec volumes, an app volume with a size), the size of the existing
// volume object, and grows it through the om3 resize action (ResizeVolumeTo, the disk
// path's). A volume whose size is {env.size} follows the disk (prov-db-disk-size,
// prov-app-disk-size) and keeps its own path, gated by the dynamic resource switches. A volume
// not made yet takes the declared size when it is. A shrink is never done live (the volume is
// data, or memory in use): logged, left as it is. A grow the orchestrator refuses is

// DefinitionVolume is a volume#N of a rendered service definition with a size of its own.
// DefinitionVolumes returns the volumes of a rendered service definition (an om3 ini) that
// declare a size of their own, their names resolved for the service <ns>/<kind>/<svcname>. A
// volume whose name or size still refers to a keyword ({env.size}) is left out: it follows the
// disk paths.
func DefinitionVolumes(definition []byte, ns, svcname string) ([]DefinitionVolume, error) {
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(definition))
	if err != nil {
		return nil, err
	}
	var out []DefinitionVolume
	for _, sec := range cfg.Sections() {
		if !strings.HasPrefix(sec.Name(), "volume#") {
			continue
		}
		name := strings.TrimSpace(sec.Key("name").String())
		size := strings.TrimSpace(sec.Key("size").String())
		name = strings.NewReplacer("{name}", svcname, "{svcname}", svcname, "{namespace}", ns).Replace(name)
		if name == "" || size == "" || strings.Contains(name, "{") || strings.Contains(size, "{") {
			continue
		}
		b, err := opensvc.ParseOpenSVCSize(size)
		if err != nil || b <= 0 {
			continue
		}
		out = append(out, DefinitionVolume{Rid: sec.Name(), Name: name, Size: size, Bytes: b})
	}
	return out, nil
}

// VolumeObjectSize reads DEFAULT.size of a volume object's configuration, in bytes, and whether
// it is a tmpfs volume (every fs section of type tmpfs, at least one).
func VolumeObjectSize(cfg *ini.File) (size int64, tmpfs bool, err error) {
	size, err = opensvc.ParseOpenSVCSize(cfg.Section(ini.DefaultSection).Key("size").String())
	if err != nil {
		return 0, false, err
	}
	fs := 0
	for _, sec := range cfg.Sections() {
		if !strings.HasPrefix(sec.Name(), "fs#") {
			continue
		}
		fs++
		if strings.TrimSpace(sec.Key("type").String()) != "tmpfs" {
			return size, false, nil
		}
	}
	return size, fs > 0, nil
}

// TmpfsSizeFollowsVolume makes each tmpfs fs section of a volume object's configuration mount
// the volume's size (size = {DEFAULT.size}, what om3 makes now and what its resize records), and
// drops the size= of its mnt_opt (the older layout, which a later mount took instead). Reports
// whether it changed anything.
func TmpfsSizeFollowsVolume(cfg *ini.File) bool {
	changed := false
	for _, sec := range cfg.Sections() {
		if !strings.HasPrefix(sec.Name(), "fs#") || strings.TrimSpace(sec.Key("type").String()) != "tmpfs" {
			continue
		}
		if !sec.HasKey("size") {
			sec.Key("size").SetValue("{DEFAULT.size}")
			changed = true
		}
		if !sec.HasKey("mnt_opt") {
			continue
		}
		var keep []string
		dropped := false
		for _, o := range strings.Split(sec.Key("mnt_opt").String(), ",") {
			o = strings.TrimSpace(o)
			switch {
			case o == "":
			case strings.HasPrefix(o, "size="):
				dropped = true
			default:
				keep = append(keep, o)
			}
		}
		if !dropped {
			continue
		}
		changed = true
		if len(keep) == 0 {
			sec.DeleteKey("mnt_opt")
		} else {
			sec.Key("mnt_opt").SetValue(strings.Join(keep, ","))
		}
	}
	return changed
}

// GrowDefinitionVolumes grows the existing volume objects of the service serviceName to
// the sizes of its pushed definition (see the top of this file), through the backend's connection, the push's
// connection. owner names the server (its
// URL, server true) or the app (its name; ownerID its id). Never fails the push: a refusal is a
// tracked state, an unreadable volume a log line.
func (b *Backend) GrowDefinitionVolumes(serviceName, node string, definition []byte, owner, ownerID string, server bool) {
	parts := strings.SplitN(serviceName, "/", 3)
	if len(parts) != 3 {
		return
	}
	ns, svcname := parts[0], parts[2]
	vols, err := DefinitionVolumes(definition, ns, svcname)
	if err != nil {
		b.Log(config.LvlWarn,
			"Volumes of %s not compared with its definition: %s", serviceName, err)
		return
	}
	for _, v := range vols {
		b.growDefinitionVolume(serviceName, node, ns, v, owner, ownerID, server)
	}
}

func (b *Backend) growDefinitionVolume(serviceName, node, ns string, v DefinitionVolume, owner, ownerID string, server bool) {
	path := ns + "/vol/" + v.Name
	raw, err := b.Svc.GetObjectConfigFileV3(ns, "vol", v.Name)
	if err != nil {
		var se *opensvc.StatusError
		if errors.As(err, &se) && se.StatusCode == http.StatusNotFound {
			// not made yet: a volume the definition gained (a server given ColumnStore by a tag
			// gets {name}-shm) is made now; a service not provisioned yet makes it at its provision
			b.makeDefinitionVolume(serviceName, node, ns, v, owner, ownerID, server)
			return
		}
		b.Log(config.LvlWarn,
			"Volume %s of %s not compared with its definition (%s): %s", path, owner, v.Size, err)
		return
	}
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(raw))
	if err != nil {
		b.Log(config.LvlWarn,
			"Volume %s of %s not compared with its definition: %s", path, owner, err)
		return
	}
	cur, tmpfs, err := VolumeObjectSize(cfg)
	if err != nil {
		b.Log(config.LvlWarn,
			"Volume %s of %s not compared with its definition: its size: %s", path, owner, err)
		return
	}
	switch {
	case cur == v.Bytes:
		b.SetVolumeRefusal(path, nil)
		return
	case cur > v.Bytes:
		b.SetVolumeRefusal(path, nil)
		b.Log(config.LvlInfo,
			"Volume %s of %s is %s, its definition declares %s: a volume is never shrunk live, left as it is", path, owner, misc.HumanBytes(cur), v.Size)
		return
	}
	b.Log(config.LvlInfo,
		"Volume %s of %s is %s, its definition declares %s: growing it", path, owner, misc.HumanBytes(cur), v.Size)
	if tmpfs && TmpfsSizeFollowsVolume(cfg) {
		// the older layout first, so the size grown now is the one every later mount takes
		if _, _, _, err := b.EditObjectConfig(path, TmpfsSizeFollowsVolume); err != nil {
			b.Log(config.LvlWarn,
				"Volume %s of %s: its mounts not moved to the volume size keyword: %s", path, owner, err)
		} else {
			b.Log(config.LvlInfo,
				"Volume %s of %s: its tmpfs mounts take the volume's size (size = {DEFAULT.size}, no size in mnt_opt)", path, owner)
		}
	}
	_, _, err = b.ResizeVolumeTo(ns, v.Name, v.Size, v.Bytes, owner)
	if err != nil && tmpfs {
		// a tmpfs not mounted (its service stopped) is not remounted, but om3 recorded the size:
		// its next start mounts it
		if after, rerr := b.Svc.GetVolumeSizeV3(ns, v.Name); rerr == nil && after >= v.Bytes {
			b.Log(config.LvlInfo,
				"Volume %s of %s is not mounted: its size %s is recorded, its next start mounts it", path, owner, v.Size)
			err = nil
		}
	}
	if err != nil {
		b.SetVolumeRefusal(path, &VolumeRefusal{Owner: owner, OwnerID: ownerID, Server: server, Size: v.Size, Reason: err.Error()})
		b.Log(config.LvlErr,
			"Volume %s of %s: grow to %s refused: %s", path, owner, v.Size, err)
		return
	}
	b.SetVolumeRefusal(path, nil)
}

// makeDefinitionVolume makes the volume object of v, which the pushed definition of
// serviceName declares and which does not exist. A start does not make it: om3 makes a volume
// object only at a provision with the leader flag, so a server given ColumnStore by a tag (its
// definition gains {name}-shm, its /dev/shm) stayed down with "volume ... does not exist" after
// its restart (a dev child, 09/12). So, when the service's instance on node is provisioned (all of
// it, or all but what the definition just gained: mixed), its resource v.Rid is provisioned there
// with the leader flag (`om <svc> instance provision --rid volume#N --leader`), which makes the
// volume object from its pool at the declared size, and the push waits for the object to exist,
// before the restart that takes the definition. A service not provisioned yet is left to its
// provision. A failure is the volume refusal state (WARN0384), never a reprovision of the service.
func (b *Backend) makeDefinitionVolume(serviceName, node, ns string, v DefinitionVolume, owner, ownerID string, server bool) {
	path := ns + "/vol/" + v.Name
	if node == "" || v.Rid == "" {
		b.SetVolumeRefusal(path, nil)
		return
	}
	states, err := b.Svc.GetInstanceStatesV3(serviceName)
	if err != nil {
		b.Log(config.LvlWarn,
			"Volume %s of %s not made (%s): the instances of %s: %s", path, owner, v.Rid, serviceName, err)
		return
	}
	if !InstanceProvisionedOn(states, node) {
		// its provision makes every volume of the definition
		b.SetVolumeRefusal(path, nil)
		return
	}
	b.Log(config.LvlInfo,
		"Volume %s of %s does not exist, its definition declares it (%s, %s): provisioning %s on %s", path, owner, v.Rid, v.Size, v.Rid, node)
	err = MakeVolumeObject(func() error { return b.Svc.ProvisionInstanceResourceV3(node, serviceName, v.Rid, true) },
		func() (bool, error) {
			_, err := b.Svc.GetObjectConfigFileV3(ns, "vol", v.Name)
			var se *opensvc.StatusError
			if errors.As(err, &se) && se.StatusCode == http.StatusNotFound {
				return false, nil
			}
			return err == nil, err
		}, DefinitionVolumeWait, DefinitionVolumePause)
	if err != nil {
		b.SetVolumeRefusal(path, &VolumeRefusal{Owner: owner, OwnerID: ownerID, Server: server, Size: v.Size, Reason: "not made: " + err.Error()})
		b.Log(config.LvlErr,
			"Volume %s of %s (%s) not made: %s", path, owner, v.Rid, err)
		return
	}
	b.SetVolumeRefusal(path, nil)
	b.Log(config.LvlInfo,
		"Volume %s of %s made at %s", path, owner, v.Size)
}

// InstanceProvisionedOn: the instance on node exists and is provisioned, whole or in part (a
// resource the definition just gained: mixed).
func InstanceProvisionedOn(states []opensvc.InstanceStateV3, node string) bool {
	for _, st := range states {
		if st.Node == node {
			return st.Provisioned == "true" || st.Provisioned == "mixed"
		}
	}
	return false
}

// MakeVolumeObject asks for the volume object (provision) and waits until exists says it is
// there, at most wait, reading every pause. The provision is queued by the daemon: only the
// object's presence says it was made (F5).
func MakeVolumeObject(provision func() error, exists func() (bool, error), wait, pause time.Duration) error {
	if err := provision(); err != nil {
		return fmt.Errorf("provision refused: %w", err)
	}
	deadline := time.Now().Add(wait)
	var last error
	for {
		ok, err := exists()
		if ok {
			return nil
		}
		last = err
		if time.Now().After(deadline) {
			if last != nil {
				return fmt.Errorf("not there after %s: %w", wait, last)
			}
			return fmt.Errorf("not there after %s", wait)
		}
		time.Sleep(pause)
	}
}
