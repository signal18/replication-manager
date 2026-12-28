// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The tags of every configurator type (CONFIGURATOR_TYPES.md sections 3 and 4): one add and one drop
// for every type, the user's (API, GUI) and a consumer's (an analytic CDC index ensuring its target
// type's tags). The db and proxy tags keep their own effects (applied live, restart cookies); the
// other types' tags change the files their apps render: those apps are marked for a reprovision.

// ErrTagClaimConflict: a tag refused because it excludes a tag in force that another consumer holds
// (config domain, WARN), open while the refusal stands (the consumer asks again at every start).
const ErrTagClaimConflict = "WARN0382"

// tagRefusals holds the standing refusals of a cluster, by type/tag/consumer.
type tagRefusals struct {
	sync.Mutex
	m map[string]string
}

// AddTypeTag puts a tag of type t in force for consumer (configurator.ClaimUser for the user). A tag
// conflicting with one in force held by another consumer is refused and opens ErrTagClaimConflict.
func (cluster *Cluster) AddTypeTag(t, tag, consumer string) error {
	if !configurator.IsType(t) {
		return fmt.Errorf("configurator type %q: unknown (%s)", t, strings.Join(configurator.Types(), ", "))
	}
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return errors.New("empty tag")
	}
	before := append([]string(nil), cluster.Configurator.Tags(t)...)
	changed, err := cluster.Configurator.EnsureTag(t, tag, consumer)
	key := t + "/" + tag + "/" + consumer
	var conflict *configurator.TagConflict
	if errors.As(err, &conflict) {
		cluster.setTagRefusal(key, conflict.Error())
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Tag refused: %s", conflict)
		return err
	}
	if err != nil {
		return err
	}
	cluster.setTagRefusal(key, "")
	if !changed {
		return nil
	}
	// EnsureTag changed the tags in force (added this one, maybe dropped this consumer's own
	// exclusive one): back to before, then each change with the type's effects
	after := append([]string(nil), cluster.Configurator.Tags(t)...)
	cluster.Configurator.SetTags(t, before)
	for _, old := range before {
		if !slices.Contains(after, old) {
			cluster.applyTypeTagChange(t, old, false)
		}
	}
	for _, added := range after {
		if !slices.Contains(before, added) {
			cluster.applyTypeTagChange(t, added, true)
		}
	}
	return nil
}

// DropTypeTag removes a tag of type t for consumer; refused while another consumer claims it.
func (cluster *Cluster) DropTypeTag(t, tag, consumer string) error {
	if !configurator.IsType(t) {
		return fmt.Errorf("configurator type %q: unknown (%s)", t, strings.Join(configurator.Types(), ", "))
	}
	if err := cluster.Configurator.CanDropTag(t, tag, consumer); err != nil {
		return err
	}
	cluster.Configurator.ReleaseTag(t, tag, consumer)
	if cluster.Configurator.HaveTag(t, tag) {
		cluster.applyTypeTagChange(t, tag, false)
	}
	return nil
}

// ReleaseTypeTag forgets a consumer's claim on a tag (an index deleted); the tag stays in force.
func (cluster *Cluster) ReleaseTypeTag(t, tag, consumer string) {
	cluster.Configurator.ReleaseTag(t, tag, consumer)
	cluster.setTagRefusal(t+"/"+tag+"/"+consumer, "")
}

// applyTypeTagChange adds or drops one tag of type t with the type's effects, and writes its key
// (prov-<type>-tags).
func (cluster *Cluster) applyTypeTagChange(t, tag string, add bool) {
	switch {
	case t == configurator.TypeDB && add:
		cluster.AddDBTag(tag, false)
		return
	case t == configurator.TypeDB:
		cluster.DropDBTag(tag, false)
		return
	case t == configurator.TypeProxy && add:
		cluster.AddProxyTag(tag)
		return
	case t == configurator.TypeProxy:
		cluster.DropProxyTag(tag)
		return
	}
	verb := "Adding"
	if add {
		if !cluster.Configurator.HaveTag(t, tag) {
			cluster.Configurator.AddTag(t, tag)
		}
	} else {
		verb = "Dropping"
		cluster.Configurator.DropTag(t, tag)
	}
	if p, _ := cluster.Conf.TypeTags(t); p != nil {
		*p = cluster.Configurator.TagsString(t)
	}
	if cluster.Configurator.TagRendersFiles(t, tag) {
		// a configuration fragment follows the normal config path, as a database tag does
		// (rendered, pushed, a restart asked): never a reprovision
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "%s %s tag %s: its apps' configuration pushed, applied at their next restart", verb, t, tag)
		go cluster.pushTypeConfiguration(t)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "%s %s tag %s: a DDL tag, the indexes written into its apps take it at their next version (reload)", verb, t, tag)
	}
	// the indexes written into an app of the type carry its tags (TargetTags): their plugins see
	// the change, an index built with other DDL tags is marked reload required
	if cluster.HasAnalyticChild() {
		if err := cluster.writeReplPluginIndexes(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "%s tag %s: the index configurations not written: %s", t, tag, err)
		}
	}
	cluster.Save()
}

// pushTypeConfiguration pushes the configuration of every provisioned app of type t (its
// configurator script among its config keys, Orchestrator().UpdateAppConfig: no restart) and asks
// for a restart (the app's restart cookie): the start command writes the files. Run in its own
// goroutine, off the monitor's path (F2); an app not provisioned yet only gets its config keys (its
// provisioning writes them anyway), no restart asked.
func (cluster *Cluster) pushTypeConfiguration(t string) {
	// its own goroutine: a panic in a render is this push's failure, never the monitor's (F2)
	defer func() {
		if p := recover(); p != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr, "The configuration of the %s tags not pushed: panic %v\n%s", t, p, debug.Stack())
		}
	}()
	for _, app := range cluster.GetAppsCopy() {
		if app == nil || app.AppConfig == nil || app.ConfiguratorType() != t || app.AppConfig.IsMonitorOnly() {
			continue
		}
		if err := cluster.Orchestrator().Refresh(cluster.describeAppIdentity(app), Refresh{Scope: refreshConfig}); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "App %s: the configuration of its %s tags not pushed: %s", app.Name, t, err)
			continue
		}
		if app.IsRunning() {
			app.SetRestartCookie() // a running app takes them at its restart
		}
	}
}

// setTagRefusal records (desc not empty) or clears a standing refusal.
func (cluster *Cluster) setTagRefusal(key, desc string) {
	r := &cluster.tagRefusals
	r.Lock()
	defer r.Unlock()
	if desc == "" {
		delete(r.m, key)
		return
	}
	if r.m == nil {
		r.m = map[string]string{}
	}
	r.m[key] = desc
}

// checkTagRefusals keeps ErrTagClaimConflict open, in the config domain, while a refusal stands.
func (cluster *Cluster) checkTagRefusals() {
	r := &cluster.tagRefusals
	r.Lock()
	descs := make([]string, 0, len(r.m))
	for _, d := range r.m {
		descs = append(descs, d)
	}
	r.Unlock()
	if len(descs) == 0 {
		cluster.ConfigStateMachine.DeleteState(ErrTagClaimConflict)
		return
	}
	sort.Strings(descs)
	cluster.ConfigStateMachine.AddState(ErrTagClaimConflict, state.State{
		ErrType: "WARNING",
		ErrKey:  ErrTagClaimConflict,
		ErrDesc: fmt.Sprintf(clusterError[ErrTagClaimConflict], strings.Join(descs, "; ")),
		ErrFrom: "CONFIG",
	})
}
