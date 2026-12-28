// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"gopkg.in/ini.v1"
)

// The live resize of a service on the agent: its definition's keywords edited in place, the pg
// update of its slice, its volume objects grown. What to resize and when (the plan's caps, the
// arm flag, the periodic reconciliation, the cookies a refusal sets) is the common code's; the
// backend applies it.

// ConfigSettleTimeout is how long a pg update waits for the definition just written to reach
// the node.
const ConfigSettleTimeout = 30 * time.Second

// VolumeResizeTimeout is how long a volume resize waits for its orchestration to settle.
const VolumeResizeTimeout = 60 * time.Second

// EditObjectConfig reads the live definition of an object (namespace/kind/name), lets edit
// change it and writes it back when edit says it changed it.
func (b *Backend) EditObjectConfig(serviceName string, edit func(cfg *ini.File) bool) (ns, kind, svcname string, err error) {
	svcparts := strings.SplitN(serviceName, "/", 3)
	if len(svcparts) != 3 {
		return "", "", "", fmt.Errorf("invalid service name %q, expected namespace/kind/name", serviceName)
	}
	ns, kind, svcname = svcparts[0], svcparts[1], svcparts[2]
	raw, err := b.Svc.GetObjectConfigFileV3(ns, kind, svcname)
	if err != nil {
		return ns, kind, svcname, err
	}
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(raw))
	if err != nil {
		return ns, kind, svcname, fmt.Errorf("failed to parse service config for %s: %w", serviceName, err)
	}
	if !edit(cfg) {
		return ns, kind, svcname, nil
	}
	var buf bytes.Buffer
	if _, err = cfg.WriteTo(&buf); err != nil {
		return ns, kind, svcname, err
	}
	if _, err = b.Svc.UpdateObjectV3(ns, kind, svcname, buf.Bytes()); err != nil {
		return ns, kind, svcname, err
	}
	return ns, kind, svcname, nil
}

// WriteObjectKeywords sets the keywords of one section of a live definition.
func (b *Backend) WriteObjectKeywords(serviceName string, section string, kv map[string]string) (ns, kind, svcname string, err error) {
	return b.EditObjectConfig(serviceName, func(cfg *ini.File) bool {
		for k, v := range kv {
			cfg.Section(section).Key(k).SetValue(v)
		}
		return true
	})
}

// ApplyPGKeywords writes the pg keywords of the service's DEFAULT section, then runs the pg
// update on each node once the definition settled there.
func (b *Backend) ApplyPGKeywords(serviceName string, nodes []string, kv map[string]string) error {
	ns, kind, svcname, err := b.WriteObjectKeywords(serviceName, "DEFAULT", kv)
	if err != nil {
		return err
	}
	var errs []error
	for _, node := range nodes {
		if err := b.SettleAndPGUpdate(ns, kind, svcname, node); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// SettleAndPGUpdate waits for the definition to settle on node, then runs its pg update there.
func (b *Backend) SettleAndPGUpdate(ns, kind, svcname, node string) error {
	if err := b.Svc.WaitObjectConfigSettledV3(node, ns, kind, svcname, ConfigSettleTimeout); err != nil {
		return err
	}
	if err := b.Svc.PGUpdateInstanceV3(node, ns+"/"+kind+"/"+svcname, ""); err != nil {
		return fmt.Errorf("pg update on %s: %w", node, err)
	}
	return nil
}

// ResizeVolume grows the volume object ns/vol/volname to gb gigabytes (ResizeVolumeTo).
func (b *Backend) ResizeVolume(ns, volname string, gb int, who string) (applied bool, above int64, err error) {
	return b.ResizeVolumeTo(ns, volname, strconv.Itoa(gb)+"g", int64(gb)*1024*1024*1024, who)
}

// ResizeVolumeTo grows the volume object ns/vol/volname to size (want bytes) and waits for the
// orchestration. A volume above the size is left as it is (the orchestrator does not shrink):
// above is then its size, -1 when it cannot be read.
func (b *Backend) ResizeVolumeTo(ns, volname, size string, want int64, who string) (applied bool, above int64, err error) {
	svc := b.Svc
	id, err := svc.ResizeVolumeV3(ns, volname, size)
	if err != nil {
		if strings.Contains(err.Error(), "resize only grows") {
			volBytes, verr := svc.GetVolumeSizeV3(ns, volname)
			if verr != nil || volBytes == 0 {
				volBytes = -1
			}
			b.Log(config.LvlInfo, "OpenSVC volume %s/vol/%s stays at %s above the declared %s on %s: the orchestrator does not shrink yet", ns, volname, misc.HumanBytes(volBytes), size, who)
			return false, volBytes, nil
		}
		return false, 0, err
	}
	b.Log(config.LvlInfo, "OpenSVC volume resize queued on %s: %s/vol/%s -> %s (orchestration %s)", who, ns, volname, size, id)
	outcome, err := svc.WaitVolumeResizeV3(ns, volname, VolumeResizeTimeout)
	if err != nil {
		return false, 0, fmt.Errorf("resize queued (%s) but its outcome could not be read: %w", id, err)
	}
	switch outcome {
	case "idle":
		if volBytes, verr := svc.GetVolumeSizeV3(ns, volname); verr == nil && volBytes > want {
			b.Log(config.LvlInfo, "OpenSVC volume %s/vol/%s stays at %s above the declared %s on %s: the orchestrator does not shrink yet", ns, volname, misc.HumanBytes(volBytes), size, who)
			return false, volBytes, nil
		}
		b.Log(config.LvlInfo, "OpenSVC volume resize done on %s: %s/vol/%s is %s", who, ns, volname, size)
		return true, 0, nil
	case "resize failed":
		return false, 0, fmt.Errorf("the orchestrator's instance resize of %s/vol/%s to %s failed (see: om %s/vol/%s logs)", ns, volname, size, ns, volname)
	default:
		return false, 0, fmt.Errorf("the resize of %s/vol/%s to %s did not settle within %s (orchestration %s)", ns, volname, size, VolumeResizeTimeout, id)
	}
}

// DefinitionKeywords reads the keywords of one section of the service's live definition, nil
// when it cannot be read.
func (b *Backend) DefinitionKeywords(serviceName, section string, keys []string) map[string]string {
	svcparts := strings.SplitN(serviceName, "/", 3)
	if len(svcparts) != 3 {
		return nil
	}
	raw, err := b.Svc.GetObjectConfigFileV3(svcparts[0], svcparts[1], svcparts[2])
	if err != nil {
		return nil
	}
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		out[k] = strings.TrimSpace(cfg.Section(section).Key(k).String())
	}
	return out
}

// VolumeRefusal is a volume object whose grow to its definition's size was refused.
type VolumeRefusal struct {
	Owner   string // the server URL or the app name, as logged
	OwnerID string // the server URL or the app id, to drop the refusal once its owner is gone
	Server  bool   // a database server's volume (else an app's)
	Size    string
	Reason  string
}

// DefinitionVolume is a volume object a service definition declares.
type DefinitionVolume struct {
	Rid   string // the service's resource ("volume#03")
	Name  string // the volume object's name, {name}/{namespace} resolved
	Size  string // as declared ("2g")
	Bytes int64  // the same, in bytes, as om3 reads it
}

var (
	// DefinitionVolumeWait and DefinitionVolumePause bound the wait for a volume object made
	// from its service's resource.
	DefinitionVolumeWait  = 2 * time.Minute
	DefinitionVolumePause = 2 * time.Second
)
