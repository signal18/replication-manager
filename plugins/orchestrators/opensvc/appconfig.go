// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
)

// The configuration of an app on the agent: its variable maps (a sec and a cfg object named after
// the app in the cluster's namespace), the marker of the rendering they hold, the refresh of its
// definition after a push, its live disk and cap. What goes into the maps (the deployment
// variables, the git clones, the S3 mounts, the configurator's script) is resolved by the common
// code; the backend writes it, in the order it is given.

// MapKey is one key of an app's maps: a secret (the sec object) or a config value (the cfg
// object).
type MapKey struct {
	Secret bool
	Name   string
	Value  string
	// Conditional: the per-agent value of a variable (<NAME>@<agent>), so named in the log line.
	Conditional bool
	// Bare: the name is written unquoted in the error (config key PG_WAL_ARCHIVE: ...).
	Bare bool
}

// AppMaps are the maps of one app, in the order they are written.
type AppMaps struct {
	Namespace string
	Object    string
	Agent     string
	// Variables are the app's deployment variables: their per-agent keys no longer set are
	// removed after VariableKeys are written.
	Variables    config.VariableMaps
	VariableKeys []MapKey
	// Then are the groups written after that cleanup, each resolved by the common code when the
	// backend reaches it (an S3 endpoint, the configurator's script): an error stops the push.
	Then []func() ([]MapKey, error)
}

// ErrMapsCollectorAPI: the collector API has no maps.
var ErrMapsCollectorAPI = errors.New("No support of Maps in Collector API")

// PushAppMaps creates the app's sec and cfg objects when they are not there and writes its keys;
// report is told each secret written (the cluster's report of the orchestrator secrets). A key
// that fails is logged and the others are written: the failures come back joined.
func (b *Backend) PushAppMaps(m AppMaps, report func(object, key, value string)) error {
	svc := b.Svc
	ns, object := m.Namespace, m.Object

	err := svc.CreateSecret(ns, object, m.Agent)
	if err != nil {
		if IsAlreadyExists(err) {
			b.Log(config.LvlInfo, "Secret object already exists for app %s, proceeding with key upserts", object)
		} else {
			return err
		}
	}
	err = svc.CreateConfig(ns, object, m.Agent)
	if err != nil {
		if IsAlreadyExists(err) {
			b.Log(config.LvlInfo, "Config object already exists for app %s, proceeding with key upserts", object)
		} else {
			return err
		}
	}

	var keyErrs []error
	write := func(keys []MapKey) {
		for _, k := range keys {
			if err := b.writeMapKey(ns, object, k, report); err != nil {
				keyErrs = append(keyErrs, err)
			}
		}
	}
	write(m.VariableKeys)

	// A per-agent value removed from a variable leaves its <NAME>@<agent> key behind
	// (#2282). The key is inert once the template no longer maps it, so a failed cleanup
	// is a warning, never a map error: it must not block a provisioning.
	for _, obj := range []struct {
		kind   string
		secret bool
		list   func(namespace, service string) ([]string, error)
		del    func(namespace, service, key string) error
	}{
		{"secret", true, svc.ListSecretKeys, svc.DeleteSecretKeyValue},
		{"config", false, svc.ListConfigKeys, svc.DeleteConfigKeyValue},
	} {
		keys, err := obj.list(ns, object)
		if err != nil {
			b.Log(config.LvlWarn, "Can not list %s keys of app %s, removed per-agent values stay in place: %s", obj.kind, object, err)
			continue
		}
		for _, key := range StaleConditionalKeys(m.Variables, keys, obj.secret) {
			if err := obj.del(ns, object, key); err != nil {
				b.Log(config.LvlWarn, "Can not remove per-agent %s key %s of app %s: %s", obj.kind, key, object, err)
			} else {
				b.Log(config.LvlInfo, "Removed per-agent %s key %s of app %s", obj.kind, key, object)
			}
		}
	}

	for _, group := range m.Then {
		keys, err := group()
		if err != nil {
			return err
		}
		write(keys)
	}

	if len(keyErrs) > 0 {
		return fmt.Errorf("partial map update for app %s: %d key(s) failed: %w", object, len(keyErrs), errors.Join(keyErrs...))
	}
	return nil
}

// writeMapKey writes one key; a failure is logged and returned named.
func (b *Backend) writeMapKey(ns, object string, k MapKey, report func(object, key, value string)) error {
	conditional := ""
	if k.Conditional {
		conditional = "conditional "
	}
	if k.Secret {
		err := b.Svc.CreateSecretKeyValue(ns, object, k.Name, k.Value)
		if err == nil {
			if report != nil {
				report(object, k.Name, k.Value)
			}
			return nil
		}
		b.Log(config.LvlErr, "Can not add "+conditional+"key to secret: %s %s ", k.Name, err)
		return fmt.Errorf("secret key %q: %w", k.Name, err)
	}
	err := b.Svc.CreateConfigKeyValue(ns, object, k.Name, k.Value)
	if err == nil {
		return nil
	}
	b.Log(config.LvlErr, "Can not add "+conditional+"key to config: %s %s ", k.Name, err)
	if k.Bare {
		return fmt.Errorf("config key %s: %w", k.Name, err)
	}
	return fmt.Errorf("config key %q: %w", k.Name, err)
}

// StaleConditionalKeys returns the keys of a cfg (secret=false) or sec (secret=true) object
// that hold a per-agent value no longer set: <NAME>@<agent> where <NAME> is a variable of
// that type and <agent> is not in its Conditional. Any other key, including one that is a
// variable name itself, is left alone.
func StaleConditionalKeys(vars config.VariableMaps, existing []string, secret bool) []string {
	names := make(map[string]bool, len(vars))
	current := make(map[string]map[string]bool)
	for _, v := range vars {
		names[v.Name] = true
		if (v.Type == config.VariableTypeSecret) != secret {
			continue
		}
		agents := make(map[string]bool, len(v.Conditional))
		for _, cd := range v.Conditional {
			agents[cd.Agent] = true
		}
		current[v.Name] = agents
	}
	var stale []string
	for _, key := range existing {
		i := strings.LastIndex(key, "@")
		if i <= 0 || names[key] {
			continue
		}
		agents, ok := current[key[:i]]
		if !ok || agents[key[i+1:]] {
			continue
		}
		stale = append(stale, key)
	}
	return stale
}

// AppMapsMarkerPrefix names the key of an app's config object that records which rendering of its
// variable maps it holds: <prefix><digest>. The state lives in the orchestrator, so a repman
// killed between a plan change and a restart, or a change made while it was down, is still seen
// (F5: what the orchestrator holds, not what repman remembers).
const AppMapsMarkerPrefix = "repman-maps-"

// MarkAppMaps records in the app's config object the rendering its maps were just pushed from
// (digest), and drops the markers of former ones.
func (b *Backend) MarkAppMaps(ns, object, digest string) error {
	svc := b.Svc
	marker := AppMapsMarkerPrefix + digest
	if err := svc.CreateConfigKeyValue(ns, object, marker, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return fmt.Errorf("maps pushed, their marker not written: %w", err)
	}
	keys, err := svc.ListConfigKeys(ns, object)
	if err != nil {
		return nil // the new marker is there; an old one left is harmless (it names another rendering)
	}
	for _, k := range keys {
		if strings.HasPrefix(k, AppMapsMarkerPrefix) && k != marker {
			_ = svc.DeleteConfigKeyValue(ns, object, k)
		}
	}
	return nil
}

// AppMapsCurrent: the app's config object holds the marker of the rendering digest.
func (b *Backend) AppMapsCurrent(ns, object, digest string) (bool, error) {
	keys, err := b.Svc.ListConfigKeys(ns, object)
	if err != nil {
		return false, err
	}
	marker := AppMapsMarkerPrefix + digest
	for _, k := range keys {
		if k == marker {
			return true, nil
		}
	}
	return false, nil
}

// AppConfigRefresh is the app whose definition follows a push of its maps.
type AppConfigRefresh struct {
	ServiceName string
	Agent       string
	// ProvType is prov-db-service-type, named in the v2 line when no environment is rendered.
	ProvType string
	// Render renders the app's definition (the common code keeps its refusal state).
	Render func() (Sections, error)
	// Refresh pushes the app's definition in place (v3).
	Refresh func() error
}

// RefreshAppConfig is the second half of update-opensvc-config, once the maps are pushed: on
// OpenSVC v3 the definition of a provisioned app refreshed, so the scoped keywords of per-agent
// values follow their keys and a recreate of the container applies them, however it is recreated
// (#2282); an app whose service does not exist yet only got its maps. On v2, which has no in-place
// refresh, the environment keywords are set on the live object instead.
func (b *Backend) RefreshAppConfig(a AppConfigRefresh) error {
	svc := b.Svc
	if b.Settings.UseCollectorAPI {
		return nil
	}
	if !svc.IsV3() {
		return b.updateAppEnvironmentV2(a)
	}
	parts := strings.SplitN(a.ServiceName, "/", 3)
	if len(parts) != 3 {
		return fmt.Errorf("config/secret maps updated, service definition not refreshed: invalid service name %q", a.ServiceName)
	}
	if _, err := svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2]); err != nil {
		var se *opensvc.StatusError
		if errors.As(err, &se) && se.StatusCode == http.StatusNotFound {
			return nil // not provisioned: the provisioning writes the definition
		}
		return fmt.Errorf("config/secret maps updated, service definition not checked: %w", err)
	}
	if err := a.Refresh(); err != nil {
		return fmt.Errorf("config/secret maps updated, service definition not refreshed: %w", err)
	}
	return nil
}

// updateAppEnvironmentV2 is the v2 counterpart of the definition refresh of
// update-opensvc-config: the environment keywords of container#app, the default and the
// per-agent ones as the template renders them, are set on the live object, and the
// per-agent ones of the other cluster nodes unset. The agent of o-node ANY writes them and
// copies them to the other nodes; the next start of an instance uses them (#2282).
func (b *Backend) updateAppEnvironmentV2(a AppConfigRefresh) error {
	svc := b.Svc
	exists, err := svc.ObjectExistsV2(a.ServiceName, a.Agent)
	if err != nil {
		return fmt.Errorf("config/secret maps updated, service definition not checked: %w", err)
	}
	if !exists {
		return nil // not provisioned: the provisioning writes the definition
	}
	hosts, err := svc.GetNodes()
	if err != nil {
		return fmt.Errorf("config/secret maps updated, service definition not refreshed: %w", err)
	}
	nodes := make([]string, 0, len(hosts))
	for _, h := range hosts {
		nodes = append(nodes, h.Node_name)
	}
	// the whole definition is rendered, as on v3: a refused value raises APPERR012 and a good
	// one clears it on this path too
	svcsection, err := a.Render()
	if err != nil {
		return fmt.Errorf("config/secret maps updated, service definition not refreshed: %w", err)
	}
	set, unset := AppEnvironmentKeywordsV2(svcsection["container#app"], nodes)
	if len(set) == 0 {
		b.Log(config.LvlInfo, "Environment keywords of %s left as they are: none rendered for prov-db-service-type %q", a.ServiceName, a.ProvType)
		return nil
	}
	b.Log(config.LvlInfo, "Setting the environment keywords of %s", a.ServiceName)
	if err := svc.SetServiceConfigKeysCheckedV2(a.ServiceName, "ANY", set); err != nil {
		return fmt.Errorf("config/secret maps updated, service definition not refreshed: %w", err)
	}
	if len(unset) > 0 {
		if err := svc.UnsetServiceConfigKeysCheckedV2(a.ServiceName, "ANY", unset); err != nil {
			return fmt.Errorf("config/secret maps updated, service definition not refreshed: %w", err)
		}
	}
	return nil
}

// AppEnvironmentKeywordsV2 returns, from a rendered container#app section, the set entries
// of its environment keywords (section.keyword=value) and the unset entries of the
// per-agent keywords that nodes without a value of their own may still carry. A keyword the
// section does not render (no container environment for a prov-db-service-type other than
// docker or podman) is neither set nor unset, so the live one stays as it is.
func AppEnvironmentKeywordsV2(section map[string]string, nodes []string) (set, unset []string) {
	const prefix = "container#app."
	for _, kw := range []string{"configs_environment", "secrets_environment"} {
		def, ok := section[kw]
		if !ok {
			continue
		}
		set = append(set, prefix+kw+"="+def)
		var scoped []string
		for k := range section {
			if strings.HasPrefix(k, kw+"@") {
				scoped = append(scoped, k)
			}
		}
		sort.Strings(scoped)
		for _, k := range scoped {
			set = append(set, prefix+k+"="+section[k])
		}
		for _, n := range nodes {
			if _, ok := section[kw+"@"+n]; !ok {
				unset = append(unset, prefix+kw+"@"+n)
			}
		}
	}
	return set, unset
}

// ResizeAppDisk moves each volume of the app that follows its disk to gb: env.size on the app's
// service (what volume#N declares, so a later provision agrees), then the om3 resize action on
// each volume object (ResizeVolume, the database server path). A volume not made yet (the app not
// provisioned) is left to its provision. v3 only, not through the collector API. above: a volume
// stays above gb (the orchestrator does not shrink).
func (b *Backend) ResizeAppDisk(serviceName string, volumes []string, gb int, app string) (applied, above bool, err error) {
	svc := b.Svc
	if !svc.IsV3() || b.Settings.UseCollectorAPI {
		return false, false, nil
	}
	ns, _, _ := strings.Cut(serviceName, "/")
	// the volumes made already: an app not provisioned yet (no service, no volume) takes its
	// declared disk at its provision, nothing to move
	var vols []string
	for _, v := range volumes {
		if _, err := svc.GetVolumeSizeV3(ns, v); err != nil {
			b.LogModule(config.ConstLogModApp, config.LvlInfo,
				"App %s: volume %s/vol/%s not readable (%s): left to its provision at the declared disk", app, ns, v, err)
			continue
		}
		vols = append(vols, v)
	}
	if len(vols) == 0 {
		return false, false, nil
	}
	if _, _, _, err := b.WriteObjectKeywords(serviceName, "env", map[string]string{"size": strconv.Itoa(gb) + "g"}); err != nil {
		return false, false, err
	}
	applied = true
	for _, v := range vols {
		ok, over, err := b.ResizeVolume(ns, v, gb, app)
		if err != nil {
			return false, false, err
		}
		if over != 0 {
			above = true
		}
		applied = applied && ok
	}
	if above {
		return false, true, nil
	}
	return applied, false, nil
}

// HasSection tells whether the service's definition on the agent has the section (a service
// provisioned before the section existed has not). Nothing to check (v2, a name that is not
// namespace/kind/name, an unreadable definition): true, the run says.
func (b *Backend) HasSection(serviceName, section string) bool {
	parts := strings.SplitN(serviceName, "/", 3)
	if len(parts) != 3 || !b.Svc.IsV3() {
		return true
	}
	raw, err := b.Svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2])
	if err != nil {
		return true
	}
	return strings.Contains(string(raw), "["+section+"]")
}

// ErrAppCapNotRead: the cap in force of the app's service could not be read from its definition.
var ErrAppCapNotRead = errors.New("the cap in force of the app's service is not readable")

// AppResourceCap is the cap the app's service runs under as its definition on the v3 agent says
// (AppCapFromDefinition).
func (b *Backend) AppResourceCap(serviceName string) (memMB int, cpuPct int, err error) {
	parts := strings.SplitN(serviceName, "/", 3)
	if len(parts) != 3 || !b.Svc.IsV3() {
		return 0, 0, ErrAppCapNotRead
	}
	raw, err := b.Svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2])
	if err != nil {
		return 0, 0, ErrAppCapNotRead
	}
	memMB, cpuPct, ok := AppCapFromDefinition(string(raw))
	if !ok {
		return 0, 0, ErrAppCapNotRead
	}
	return memMB, cpuPct, nil
}

var (
	appRunArgsMemoryRe = regexp.MustCompile(`--memory=(\d+)m\b`)
	appRunArgsCPUsRe   = regexp.MustCompile(`--cpus=([0-9.]+)`)
)

// AppCapFromDefinition reads the cap of an app service definition: the pg keywords of its
// DEFAULT section, else the docker --memory/--cpus of its container's run_args.
func AppCapFromDefinition(raw string) (memMB int, cpuPct int, ok bool) {
	if v := ConfigValue(raw, "DEFAULT", "pg_mem_limit"); v != "" {
		if b, err := strconv.ParseInt(v, 10, 64); err == nil {
			memMB = int(b / (1024 * 1024))
		}
	}
	if v := strings.TrimSuffix(ConfigValue(raw, "DEFAULT", "pg_cpu_quota"), "%"); v != "" {
		cpuPct, _ = strconv.Atoi(v)
	}
	if memMB == 0 || cpuPct == 0 {
		runArgs := ConfigValue(raw, "container#app", "run_args")
		if memMB == 0 {
			// rendered by AppContainerSection as --memory=<MB>m
			if m := appRunArgsMemoryRe.FindStringSubmatch(runArgs); m != nil {
				memMB, _ = strconv.Atoi(m[1])
			}
		}
		if cpuPct == 0 {
			if m := appRunArgsCPUsRe.FindStringSubmatch(runArgs); m != nil {
				if f, err := strconv.ParseFloat(m[1], 64); err == nil {
					cpuPct = int(f*100 + 0.5)
				}
			}
		}
	}
	return memMB, cpuPct, memMB > 0
}

// PGUpdateInstance runs the pg update of the service on node: om3 applies the pg keywords of a
// definition on a pg update only.
func (b *Backend) PGUpdateInstance(node, serviceName string) error {
	return b.Svc.PGUpdateInstanceV3(node, serviceName, "")
}

// WaitAppConfigSettled waits for the app's cfg object, just written, to be loaded on node.
func (b *Backend) WaitAppConfigSettled(node, ns, object string) error {
	return b.Svc.WaitObjectConfigSettledV3(node, ns, "cfg", object, ConfigSettleTimeout)
}

// RunTask runs the task rid of the service on node.
func (b *Backend) RunTask(ns, serviceName, node, rid string) error {
	return b.Svc.RunTask(ns, serviceName, node, rid, "")
}
