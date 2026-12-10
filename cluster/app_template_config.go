// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// The app template is configuration (APP_CONFIG_SECTION.md): an app records the version of the
// template it was rendered from (prov-app-template-version), keeps the keys an operator set on
// purpose over a reset from the template (prov-app-template-overrides), and is in drift
// (APPERR019) when its template's version moves on. Apply = the reset from the template, the
// overrides kept, then the existing refresh of the service; the cluster's action workflow takes
// it over when it exists (DEPLOY_VS_MONITOR_MODEL.md 4.5).

// ErrAppTemplateDrift: the app's template is at another version than the one it was rendered
// from (config domain, WARN).
const ErrAppTemplateDrift = "APPERR019"

// ErrAppConfigFileConflict: apps/<app>.toml says something else than the app's entry of the
// cluster's config; the entry is used, the file is not read (config domain, WARN).
const ErrAppConfigFileConflict = "APPERR020"

// appTemplateVariablePrefix names a deployment variable in the override list.
const appTemplateVariablePrefix = "variables."

// AppTemplateVersion is a template's version: the checksum of its canonical content.
func AppTemplateVersion(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// appTemplateOwnedField is a setting a reset from the template overwrites, by its setting name.
type appTemplateOwnedField struct {
	key   string // setting name (mapstructure), the override list's key
	field string // Go field name, the preview's
	get   func(*config.AppConfig) *string
}

// appTemplateOwnedFields: the template-owned settings, in the preview's order. ProvAppSizingMode
// is app-owned (how the operator manages resources), never projected; the identity (host, port,
// database account) is the app's.
var appTemplateOwnedFields = []appTemplateOwnedField{
	{"prov-app-docker-img", "ProvAppDockerImg", func(c *config.AppConfig) *string { return &c.ProvAppDockerImg }},
	{"prov-app-docker-cmd", "ProvAppDockerCmd", func(c *config.AppConfig) *string { return &c.ProvAppDockerCmd }},
	{"prov-app-service-type", "ProvAppType", func(c *config.AppConfig) *string { return &c.ProvAppType }},
	{"prov-app-memory", "ProvAppMem", func(c *config.AppConfig) *string { return &c.ProvAppMem }},
	{"prov-app-cpu-cores", "ProvAppCpuCores", func(c *config.AppConfig) *string { return &c.ProvAppCpuCores }},
	{"prov-app-disk-size", "ProvAppDisk", func(c *config.AppConfig) *string { return &c.ProvAppDisk }},
	{"prov-app-disk-iops", "ProvAppDiskIops", func(c *config.AppConfig) *string { return &c.ProvAppDiskIops }},
	{"prov-app-disk-type", "ProvAppDiskType", func(c *config.AppConfig) *string { return &c.ProvAppDiskType }},
	{"prov-app-route-addr", "ProvAppRouteAddr", func(c *config.AppConfig) *string { return &c.ProvAppRouteAddr }},
	{"prov-app-route-port", "ProvAppRoutePort", func(c *config.AppConfig) *string { return &c.ProvAppRoutePort }},
	{"prov-app-route-mask", "ProvAppRouteMask", func(c *config.AppConfig) *string { return &c.ProvAppRouteMask }},
	{"prov-app-agents", "ProvAppAgents", func(c *config.AppConfig) *string { return &c.ProvAppAgents }},
	{"prov-app-ha-topology", "ProvAppHATopology", func(c *config.AppConfig) *string { return &c.ProvAppHATopology }},
	{"prov-app-agents-failover", "ProvAppAgentsFailover", func(c *config.AppConfig) *string { return &c.ProvAppAgentsFailover }},
	// the app's monitor, which declares its configurator type (CONFIGURATOR_TYPES.md): the
	// catalogue's, with the start command that runs the configurator's script
	{"app-monitor-mode", "AppMonitorMode", func(c *config.AppConfig) *string { return &c.AppMonitorMode }},
}

// IsAppTemplateOwnedSetting: a reset from the template overwrites this setting.
func IsAppTemplateOwnedSetting(key string) bool {
	for _, f := range appTemplateOwnedFields {
		if f.key == key {
			return true
		}
	}
	return false
}

// AppTemplateVariableOverride is the override list's key of a deployment variable.
func AppTemplateVariableOverride(name string) string {
	return appTemplateVariablePrefix + name
}

// MarkTemplateOverride records that the operator set key on purpose: a reset from the template
// keeps its value. key is a template-owned setting or a variable (AppTemplateVariableOverride);
// anything else is the app's own and is never overwritten, nothing to record. It reports whether
// the list changed.
func (app *App) MarkTemplateOverride(key string) bool {
	if app == nil || app.AppConfig == nil || key == "" {
		return false
	}
	if !IsAppTemplateOwnedSetting(key) && !strings.HasPrefix(key, appTemplateVariablePrefix) {
		return false
	}
	app.lockConfig()
	defer app.unlockConfig()
	if slices.Contains(app.AppConfig.ProvAppTemplateOverrides, key) {
		return false
	}
	app.AppConfig.ProvAppTemplateOverrides = append(app.AppConfig.ProvAppTemplateOverrides, key)
	slices.Sort(app.AppConfig.ProvAppTemplateOverrides)
	return true
}

// ClearTemplateOverride forgets an override: the next reset takes the template's value.
func (app *App) ClearTemplateOverride(key string) bool {
	if app == nil || app.AppConfig == nil {
		return false
	}
	app.lockConfig()
	defer app.unlockConfig()
	i := slices.Index(app.AppConfig.ProvAppTemplateOverrides, key)
	if i < 0 {
		return false
	}
	app.AppConfig.ProvAppTemplateOverrides = slices.Delete(slices.Clone(app.AppConfig.ProvAppTemplateOverrides), i, i+1)
	return true
}

// BuildAppConfigFromTemplate renders templateName for the app as a config of its own (the reset's
// projection source), with the template's version. forceRefresh reads the template from its repo.
func (cluster *Cluster) BuildAppConfigFromTemplate(app *App, templateName string, forceRefresh bool) (*config.AppConfig, string, error) {
	var (
		content []byte
		err     error
	)

	if forceRefresh {
		content, err = cluster.RefreshTemplateContent(templateName)
	} else {
		content, err = cluster.GetTemplateContent(templateName)
	}
	if err != nil {
		return nil, "", err
	}
	version := AppTemplateVersion(content)

	parsedContent, err := cluster.ParseTemplateContent(app, content)
	if err != nil {
		return nil, "", err
	}

	canonicalContent, _, err := CanonicalizeAppContent(parsedContent, app.Name)
	if err != nil {
		return nil, "", err
	}

	newViper, err := cluster.LoadTemplateToViper(canonicalContent)
	if err != nil {
		return nil, "", err
	}

	tempConfig := &config.AppConfig{Deployment: config.NewDeploymentConfig()}
	if err := newViper.Unmarshal(tempConfig); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "Error unmarshalling parsed template file %s: %s", templateName, err)
		return nil, "", err
	}
	cluster.EncryptDeploymentSecrets(tempConfig.Deployment) // template literals (#2248)
	// a template written before the configurator types names its engine: its monitor mode
	if msg := migrateAppConfigurator(tempConfig); msg != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo, "App template %s: %s", templateName, msg)
	}

	if tempConfig.Deployment != nil {
		if resolveErrs := tempConfig.Deployment.ResolvePaths(); len(resolveErrs) > 0 {
			for _, resolveErr := range resolveErrs {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr,
					"App template %q deployment path resolution error: %v", templateName, resolveErr)
			}
			return nil, "", fmt.Errorf("invalid deployment path mapping for template %q", templateName)
		}
	}

	return tempConfig, version, nil
}

// ApplyTemplateOwnedProjection overwrites dst's template-owned settings and deployment with src's,
// rendered from templateName at version, except the overrides of dst: a template-owned setting
// keeps its value, a variable keeps its value and type (added back when the template has none).
// The identity (host, port, database account, S3 provider, stateful) and the sizing mode are the
// app's own, never overwritten.
//
// AppConfigVersion travels with Deployment: src.Deployment was canonicalized under
// src.AppConfigVersion's V1/V2 gate (CanonicalizeAppVolumesRaw), so leaving dst.AppConfigVersion
// at a stale value would let the next load/save canonicalization pass re-interpret an intentional
// V2 multi-row Deployment as V1 and merge it back to one row per pool.
func ApplyTemplateOwnedProjection(dst, src *config.AppConfig, templateName, version string) {
	if dst == nil || src == nil {
		return
	}
	overrides := dst.ProvAppTemplateOverrides

	var keptVars config.VariableMaps
	if dst.Deployment != nil {
		for _, v := range dst.Deployment.Variables {
			if slices.Contains(overrides, AppTemplateVariableOverride(v.Name)) {
				keptVars = append(keptVars, v)
			}
		}
	}
	dst.Deployment = src.Deployment
	if dst.Deployment != nil {
		for _, kept := range keptVars {
			found := false
			for i := range dst.Deployment.Variables {
				if dst.Deployment.Variables[i].Name == kept.Name {
					dst.Deployment.Variables[i] = kept
					found = true
					break
				}
			}
			if !found {
				dst.Deployment.Variables = append(dst.Deployment.Variables, kept)
			}
		}
	}
	dst.AppConfigVersion = src.AppConfigVersion
	dst.ProvAppTemplate = templateName
	if version != "" {
		dst.ProvAppTemplateVersion = version
	}
	for _, f := range appTemplateOwnedFields {
		if slices.Contains(overrides, f.key) {
			continue
		}
		*f.get(dst) = *f.get(src)
	}
}

// AppTemplateFieldChange is one line of a reset preview: the app's value, the template's, and
// whether the app keeps its value (an override).
type AppTemplateFieldChange struct {
	Field    string `json:"field"`
	Key      string `json:"key,omitempty"`
	Old      string `json:"old"`
	New      string `json:"new"`
	Override bool   `json:"override,omitempty"`
}

// TemplateProjectionImpact lists what a reset from templateName changes on current (projected
// is the template's rendering), the overrides listed as kept.
func TemplateProjectionImpact(current, projected *config.AppConfig, templateName string) []AppTemplateFieldChange {
	if current == nil || projected == nil {
		return nil
	}

	deploymentSummary := func(d *config.Deployment) string {
		if d == nil {
			return "none"
		}
		if raw, err := json.Marshal(d); err == nil {
			return string(raw)
		}
		return fmt.Sprintf("paths=%d volumes=%d git=%d s3mounts=%d", len(d.Paths), len(d.Storages.Volumes), len(d.Storages.GitClones), len(d.Storages.S3Mounts))
	}

	overrides := current.ProvAppTemplateOverrides
	changes := make([]AppTemplateFieldChange, 0)
	appendIfChanged := func(field, key, oldVal, newVal string, override bool) {
		if oldVal == newVal {
			return
		}
		changes = append(changes, AppTemplateFieldChange{Field: field, Key: key, Old: oldVal, New: newVal, Override: override})
	}

	appendIfChanged("ProvAppTemplate", "prov-app-template", current.ProvAppTemplate, templateName, false)
	for _, f := range appTemplateOwnedFields {
		appendIfChanged(f.field, f.key, *f.get(current), *f.get(projected), slices.Contains(overrides, f.key))
	}
	// the overridden variables, kept: one line each
	if current.Deployment != nil {
		for _, v := range current.Deployment.Variables {
			key := AppTemplateVariableOverride(v.Name)
			if !slices.Contains(overrides, key) {
				continue
			}
			tplValue := ""
			if projected.Deployment != nil {
				for _, pv := range projected.Deployment.Variables {
					if pv.Name == v.Name {
						tplValue = pv.Value
					}
				}
			}
			if v.Type == config.VariableTypeSecret {
				// a secret is never sent, even encrypted
				appendIfChanged("Variable "+v.Name, key, "*****", "*****", true)
				continue
			}
			appendIfChanged("Variable "+v.Name, key, v.Value, tplValue, true)
		}
	}
	appendIfChanged("Deployment", "deployment", deploymentSummary(current.Deployment), deploymentSummary(projected.Deployment), false)

	return changes
}

// ResetAppFromTemplate is the reset from the template: the app's config takes the template's
// rendering, its overrides kept, and records the template's version. Nothing reaches the service
// before its refresh.
func (cluster *Cluster) ResetAppFromTemplate(app *App, templateName string, forceRefresh bool) error {
	tempConfig, version, err := cluster.BuildAppConfigFromTemplate(app, templateName, forceRefresh)
	if err != nil {
		return err
	}
	app.lockConfig()
	ApplyTemplateOwnedProjection(app.AppConfig, tempConfig, templateName, version)
	app.unlockConfig()
	app.setTemplateDrift("")
	return nil
}

// setTemplateDrift records the app's drift (APPERR019), "" when none.
func (app *App) setTemplateDrift(msg string) {
	app.lockConfig()
	app.TemplateDrift = msg
	app.unlockConfig()
}

// getTemplateDrift is the app's drift, "" when none.
func (app *App) getTemplateDrift() string {
	app.lockConfig()
	defer app.unlockConfig()
	return app.TemplateDrift
}

// CheckAppTemplateDrift compares each app's template version with its template's current one,
// on the template refresh (never per tick, T17). An app without a recorded version (saved before
// it existed) records the current one: it starts without drift. A template that cannot be read
// changes nothing (its own errors say why).
func (cluster *Cluster) CheckAppTemplateDrift() {
	recorded := false
	for _, app := range cluster.GetAppsCopy() {
		if app == nil || app.AppConfig == nil || app.AppConfig.IsMonitorOnly() {
			continue
		}
		app.lockConfig()
		tpl, have := app.AppConfig.ProvAppTemplate, app.AppConfig.ProvAppTemplateVersion
		app.unlockConfig()
		if strings.TrimSpace(tpl) == "" {
			app.setTemplateDrift("")
			continue
		}
		content, err := cluster.GetTemplateContent(tpl)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlDbg,
				"App %s: template %s not read for the drift check: %s", app.Name, tpl, err)
			continue
		}
		now := AppTemplateVersion(content)
		switch {
		case have == "":
			app.lockConfig()
			app.AppConfig.ProvAppTemplateVersion = now
			app.unlockConfig()
			recorded = true
			app.setTemplateDrift("")
		case have != now:
			app.setTemplateDrift(fmt.Sprintf("template %s is at %s, the app was rendered from %s", tpl, shortTemplateVersion(now), shortTemplateVersion(have)))
		default:
			app.setTemplateDrift("")
		}
	}
	if recorded {
		cluster.Save()
	}
}

// shortTemplateVersion is a version as the messages show it: its first 12 hex digits.
func shortTemplateVersion(v string) string {
	h := strings.TrimPrefix(v, "sha256:")
	if len(h) > 12 {
		h = h[:12]
	}
	return h
}

// ApplyAppTemplate applies the app's template to it: the reset from its own template (prov-app-
// template), the overrides kept, written by the config save, then the cluster action
// "apply-config" over the app's instances (cluster_action.go): each stopped, its definition and
// its config and secret maps pushed, started and waited back in its monitor state, one after
// the other. An orchestrator without the push says so; the failed instance is started again on
// its previous definition and ERR00143 names it. It returns what it did.
func (cluster *Cluster) ApplyAppTemplate(app *App) ([]string, error) {
	done, err := cluster.PrepareAppTemplateApply(app)
	if err != nil {
		return done, err
	}
	if err := cluster.RunAction(DeployAction{Kind: ActionApplyConfig}, cluster.AppActionMembers(app, "")); err != nil {
		return done, err
	}
	return append(done, "applied: stopped, definition and config maps pushed, started, one instance after the other"), nil
}

// PrepareAppTemplateApply is the first half of ApplyAppTemplate, quick: the reset from the
// app's template and the config saved. The API runs the action itself in the background.
func (cluster *Cluster) PrepareAppTemplateApply(app *App) ([]string, error) {
	if app == nil || app.AppConfig == nil {
		return nil, fmt.Errorf("no app")
	}
	app.lockConfig()
	tpl := app.AppConfig.ProvAppTemplate
	app.unlockConfig()
	if strings.TrimSpace(tpl) == "" {
		return nil, fmt.Errorf("app %s has no template", app.Name)
	}
	if err := cluster.ResetAppFromTemplate(app, tpl, false); err != nil {
		return nil, fmt.Errorf("reset from template %s: %w", tpl, err)
	}
	done := []string{"reset from template " + tpl + ", overrides kept"}
	if err := cluster.WaitConfigSaved(); err != nil {
		return done, fmt.Errorf("the app's config is not saved yet (%s): nothing was sent to the service", err)
	}
	return append(done, "config saved"), nil
}

// lockConfig and unlockConfig guard the app's config with the app's mutex, when it has one (an
// App built by hand in a test has none).
func (app *App) lockConfig() {
	if app.Mutex != nil {
		app.Lock()
	}
}

func (app *App) unlockConfig() {
	if app.Mutex != nil {
		app.Unlock()
	}
}
