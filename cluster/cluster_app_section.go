// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pelletier/go-toml"
	"github.com/signal18/replication-manager/config"
)

// An app instance is configuration of its cluster (APP_CONFIG_SECTION.md): one
// [[saved-<cluster>.apps]] entry of the cluster's dynamic config, with the app's name and its
// settings, written by the config save only (T25), pushed with the cluster's config to the config
// repo and replayed by the peers from the event log like any setting. apps/<app>.toml, the store
// before, is migrated into it at the start and kept as <app>.toml.migrated.

// appsSectionTable is the table of the app entries: the key of the cluster's app list
// (config.Config.Apps), read back by the same loader as any setting of the saved section.
const appsSectionTable = "apps"

// appMigratedSuffix is added to apps/<app>.toml once its app is in the section: the file stays,
// as a backup, and is no longer read.
const appMigratedSuffix = ".migrated"

// appConfigInSection: the apps are saved in the cluster's config (app-config-in-section), unless a
// config file sets the app list itself (an apps table in /etc): the list is then pinned and the
// files stay the store, as before.
func (cluster *Cluster) appConfigInSection() bool {
	if cluster == nil || cluster.Conf == nil || !cluster.Conf.AppConfigInSection {
		return false
	}
	_, pinned := cluster.Conf.GetImmuableFlag(appsSectionTable)
	return !pinned
}

// clusterConfigFilePath is <working dir>/<cluster>/<cluster>.toml, the saved config.
func (cluster *Cluster) clusterConfigFilePath() string {
	return filepath.Join(cluster.Conf.WorkingDir, cluster.Name, cluster.Name+".toml")
}

// appEntryContent is the app's config as the content of its entry: the TOML of its AppConfig,
// the same bytes an apps/<app>.toml file held.
func appEntryContent(appcnf *config.AppConfig) (*toml.Tree, error) {
	readconf, err := toml.Marshal(appcnf)
	if err != nil {
		return nil, err
	}
	return toml.LoadBytes(readconf)
}

// AppsToml renders the apps as [[<section>.apps]] tables, sorted by name, each with its name
// first: what the config save appends to the cluster's config.
func (cluster *Cluster) AppsToml(section string) (string, error) {
	cluster.Lock()
	apps := make([]*App, len(cluster.Apps))
	copy(apps, cluster.Apps)
	cluster.Unlock()
	sort.SliceStable(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })

	entries := make([]*toml.Tree, 0, len(apps))
	seen := make(map[string]bool, len(apps))
	for _, app := range apps {
		if app == nil || app.AppConfig == nil || app.Name == "" || seen[app.Name] {
			continue
		}
		seen[app.Name] = true
		t, err := appEntryContent(app.AppConfig)
		if err != nil {
			return "", fmt.Errorf("app %s: %w", app.Name, err)
		}
		t.Set("name", app.Name)
		entries = append(entries, t)
	}
	if len(entries) == 0 {
		return "", nil
	}
	sec, err := toml.TreeFromMap(map[string]interface{}{})
	if err != nil {
		return "", err
	}
	sec.Set(appsSectionTable, entries)
	root, err := toml.TreeFromMap(map[string]interface{}{})
	if err != nil {
		return "", err
	}
	root.Set(section, sec)
	out, err := root.ToTomlString()
	if err != nil {
		return "", err
	}
	// the section's header is the config file's own, written once at its top
	out = strings.TrimPrefix(strings.TrimLeft(out, "\n"), "["+section+"]\n")
	if strings.HasPrefix(strings.TrimSpace(out), "["+section+"]") {
		return "", fmt.Errorf("the app list renders its section's header")
	}
	return "\n" + out, nil
}

// appSectionEntry is one app read from the section: its name and its config as the content of
// an apps/<app>.toml file.
type appSectionEntry struct {
	name    string
	content []byte
}

// readAppSectionEntries reads the app entries of the saved config file, in file order. No file,
// no section: none.
func (cluster *Cluster) readAppSectionEntries() ([]appSectionEntry, error) {
	path := cluster.clusterConfigFilePath()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, err := toml.LoadBytes(raw)
	if err != nil {
		return nil, err
	}
	sec, ok := t.Get("saved-" + cluster.Name).(*toml.Tree)
	if !ok || sec == nil {
		return nil, nil
	}
	subs, ok := sec.GetPath([]string{appsSectionTable}).([]*toml.Tree)
	if !ok {
		return nil, nil
	}
	out := make([]appSectionEntry, 0, len(subs))
	for i, sub := range subs {
		name, _ := sub.Get("name").(string)
		if name == "" || !isSafeAppHostToken(name) {
			return nil, fmt.Errorf("%s: app entry %d has no valid name", path, i+1)
		}
		content, err := appSectionEntryContent(sub)
		if err != nil {
			return nil, fmt.Errorf("%s: app %s: %w", path, name, err)
		}
		out = append(out, appSectionEntry{name: name, content: content})
	}
	return out, nil
}

// appSectionEntryContent is an entry's config without its name, as a file held it.
func appSectionEntryContent(entry *toml.Tree) ([]byte, error) {
	c, err := toml.LoadBytes([]byte(entry.String()))
	if err != nil {
		return nil, err
	}
	if c.Has("name") {
		if err := c.Delete("name"); err != nil {
			return nil, err
		}
	}
	s, err := c.ToTomlString()
	if err != nil {
		return nil, err
	}
	return []byte(s), nil
}

// loadAppConfigsFromSection loads the apps of the section, then the apps/<app>.toml files of the
// apps the section does not have (the migration: the next save writes them into the section and
// renames their files; app-config-in-section off, the save writes the files and drops the
// section). A file whose app is in the section is not read: when it says something
// else than the entry, the app keeps the state APPERR020 until the file is removed.
func (cluster *Cluster) loadAppConfigsFromSection(dirname string) error {
	entries, err := cluster.readAppSectionEntries()
	if err != nil {
		return fmt.Errorf("reading the apps of the cluster's config: %w", err)
	}

	// the saved section's loader decoded the entries into the list already, without the
	// checks and the normalization an app gets: the list is read again, through the app parser
	cluster.Lock()
	cluster.Conf.Apps = make([]*config.AppConfig, 0, len(entries))
	cluster.Unlock()

	var firstErr error
	failed := 0
	inSection := make(map[string]*config.AppConfig, len(entries))
	source := cluster.clusterConfigFilePath()
	for _, e := range entries {
		appcnf, _, _, err := cluster.parseAppConfig(e.content, e.name, source+" [apps "+e.name+"]")
		if err == nil {
			cluster.encryptAppSecrets(appcnf)
			cluster.Lock()
			err = cluster.addLoadedAppConfig(appcnf, e.name, source)
			cluster.Unlock()
			var parseErrs config.ErrorConfigs
			if errors.As(err, &parseErrs) {
				err = nil // measurement warnings, logged, as for a file
			}
		}
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr,
				"Failed to load app %s from the cluster's config: %v", e.name, err)
			continue
		}
		inSection[e.name] = appcnf
	}

	files, err := os.ReadDir(dirname)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	migrating := make(map[string]string)
	conflicts := make(map[string]string)
	for _, f := range files {
		if f.IsDir() || filepath.Ext(f.Name()) != ".toml" {
			continue
		}
		appname := strings.TrimSuffix(f.Name(), ".toml")
		path := filepath.Join(dirname, f.Name())
		if cnf, ok := inSection[appname]; ok {
			if same, err := cluster.appFileSameAsEntry(path, appname, cnf); err != nil || !same {
				reason := "it differs from the app's entry"
				if err != nil {
					reason = "it cannot be read: " + err.Error()
				}
				conflicts[appname] = reason
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
					"App %s: %s is not read, the app's entry of the cluster's config is (%s)", appname, path, reason)
			} else {
				migrating[appname] = path // the same: renamed by the next save like a migrated one
			}
			continue
		}
		cluster.Lock()
		before := len(cluster.Conf.Apps)
		loadErr := cluster.LoadAppConfig(dirname, appname)
		added := len(cluster.Conf.Apps) > before
		cluster.Unlock()
		if loadErr != nil {
			var parseErrs config.ErrorConfigs
			if !errors.As(loadErr, &parseErrs) {
				failed++
				if firstErr == nil {
					firstErr = loadErr
				}
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr,
					"Failed to load app config %q: %v", path, loadErr)
				continue
			}
		}
		if added {
			if cluster.appConfigInSection() && cluster.encryptAppSecrets(cluster.Conf.Apps[len(cluster.Conf.Apps)-1]) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
					"App %s: a secret its file held in clear is encrypted before the app enters the cluster's config", appname)
			}
			migrating[appname] = path
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
				"App %s: migrating %s into the cluster's config (app-config-in-section), the file is kept as %s%s", appname, path, f.Name(), appMigratedSuffix)
		}
	}

	if !cluster.appConfigInSection() {
		// the files are the store: the save writes every app's file, nothing to rename, and a
		// file and an entry converge at that save
		migrating, conflicts = nil, nil
	}
	cluster.appSectionMu.Lock()
	cluster.appFilesMigrating = migrating
	cluster.appFileConflicts = conflicts
	cluster.appSectionMu.Unlock()

	if failed > 0 {
		return fmt.Errorf("failed to load %d app config(s): %w", failed, firstErr)
	}
	return nil
}

// appByName is the app of that name (the entry's and the file's name), nil when none.
func (cluster *Cluster) appByName(name string) *App {
	for _, app := range cluster.GetAppsCopy() {
		if app != nil && app.Name == name {
			return app
		}
	}
	return nil
}

// appFileSameAsEntry: the file reads as the app's entry does, its secrets compared in clear (a
// secret the file held in clear is encrypted in the entry).
func (cluster *Cluster) appFileSameAsEntry(path, appname string, entry *config.AppConfig) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	a, err := cluster.appConfigComparable(raw, appname, path)
	if err != nil {
		return false, err
	}
	entryContent, err := toml.Marshal(entry)
	if err != nil {
		return false, err
	}
	b, err := cluster.appConfigComparable(entryContent, appname, "entry "+appname)
	if err != nil {
		return false, err
	}
	return bytes.Equal(a, b), nil
}

// appConfigComparable is an app's config read from content, its secrets decrypted: two configs
// that give the service the same compare equal whatever their ciphertexts.
func (cluster *Cluster) appConfigComparable(content []byte, appname, source string) ([]byte, error) {
	cnf, _, _, err := cluster.parseAppConfig(content, appname, source)
	if err != nil {
		return nil, err
	}
	for key, v := range cnf.SecretValues() {
		plain := cluster.Conf.GetDecryptedPassword(key, v)
		switch key {
		case "app-db-pass":
			cnf.AppDbPass = plain
		case "app-random-password":
			cnf.AppRandomPassword = plain
		case "app-api-token":
			cnf.AppAPIToken = plain
		}
	}
	if cnf.Deployment != nil {
		for i, v := range cnf.Deployment.Variables {
			if v.Type == config.VariableTypeSecret {
				cnf.Deployment.Variables[i].Value = cluster.Conf.GetDecryptedPassword(v.Name, v.Value)
				for j, c := range v.Conditional {
					cnf.Deployment.Variables[i].Conditional[j].Value = cluster.Conf.GetDecryptedPassword(v.Name+"@"+c.Agent, c.Value)
				}
			}
		}
	}
	return toml.Marshal(cnf)
}

// retireMigratedAppFiles renames the apps/<app>.toml files whose app the config save has just
// written into the section: <app>.toml.migrated, kept as a backup, never deleted. Called by the
// save, after the cluster's config is written.
func (cluster *Cluster) retireMigratedAppFiles() {
	cluster.appSectionMu.Lock()
	pending := cluster.appFilesMigrating
	cluster.appFilesMigrating = nil
	cluster.appSectionMu.Unlock()
	for name, path := range pending {
		if cluster.appByName(name) == nil {
			continue // not in the list any more: the file stays as it is
		}
		if err := os.Rename(path, path+appMigratedSuffix); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
				"App %s: its config is in the cluster's config, but %s could not be renamed: %s", name, path, err)
			continue
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
			"App %s: migrated into the cluster's config, %s kept as %s%s", name, path, filepath.Base(path), appMigratedSuffix)
	}
}

// appFileConflict is why apps/<app>.toml is not read while the app is in the section, "" when it
// is not the case (APPERR020).
func (cluster *Cluster) appFileConflict(name string) string {
	cluster.appSectionMu.Lock()
	defer cluster.appSectionMu.Unlock()
	return cluster.appFileConflicts[name]
}

// ApplyPeerAppEntry applies an app's entry a peer saved (the event apps.<name> of its event
// log): the app's config is replaced by the entry, an app the cluster does not have is added, an
// unset removes the app from the list (its service is the peer's: nothing is unprovisioned here).
func (cluster *Cluster) ApplyPeerAppEntry(name, content string, unset bool) error {
	if !cluster.appConfigInSection() {
		return fmt.Errorf("app-config-in-section is off on this cluster")
	}
	if !isSafeAppHostToken(name) {
		return fmt.Errorf("invalid app name %q", name)
	}
	app := cluster.appByName(name)
	if unset {
		if app == nil {
			return nil
		}
		cluster.dropAppFromList(app)
		cluster.Save()
		return nil
	}
	appcnf, _, _, err := cluster.parseAppConfig([]byte(content), name, "peer event apps."+name)
	if err != nil {
		return err
	}
	cluster.encryptAppSecrets(appcnf)
	if app != nil {
		app.lockConfig()
		*app.AppConfig = *appcnf
		app.unlockConfig()
		cluster.Save()
		return nil
	}
	cluster.Lock()
	err = cluster.addLoadedAppConfig(appcnf, name, "peer event apps."+name)
	cluster.Unlock()
	var parseErrs config.ErrorConfigs
	if err != nil && !errors.As(err, &parseErrs) {
		return err
	}
	if err := cluster.newAppList(); err != nil {
		return err
	}
	cluster.Save()
	return nil
}

// persistAppNow writes the app's config before it returns, for a change that must be on disk
// before its next step (a renewed API token before the old one is revoked): the config save
// (WaitConfigSaved) while the app is in the section, its apps/<app>.toml file otherwise.
func (cluster *Cluster) persistAppNow(app *App) error {
	if cluster.appConfigInSection() {
		return cluster.WaitConfigSaved()
	}
	_, err := cluster.SaveApp(app, "")
	return err
}

// encryptAppSecrets encrypts the app's secrets held in clear, its secret settings and its
// deployment's secrets (a template literal or a value from before #2248): the app's entry is
// pushed to the config repo with the cluster's config, never with a secret in clear (F9). Done
// once at the load, so the ciphertext is stable from save to save. It reports whether one changed.
func (cluster *Cluster) encryptAppSecrets(appcnf *config.AppConfig) bool {
	if appcnf == nil {
		return false
	}
	a := appcnf.EncryptClearSecrets(cluster.Conf.GetEncryptedString)
	b := cluster.EncryptDeploymentSecrets(appcnf.Deployment)
	return a || b
}

// dropAppFromList removes the app from the cluster's lists only (the replay of a peer's removal):
// the peer that removed it withdrew its routes, its DNS and its service; this repman touches
// neither the orchestrator nor the gateway, it forgets the app.
func (cluster *Cluster) dropAppFromList(app *App) {
	cluster.Lock()
	defer cluster.Unlock()
	apps := make([]*App, 0, len(cluster.Apps))
	for _, a := range cluster.Apps {
		if a != app {
			apps = append(apps, a)
		}
	}
	cluster.Apps = apps
	confs := make([]*config.AppConfig, 0, len(cluster.Conf.Apps))
	for _, c := range cluster.Conf.Apps {
		if c != app.AppConfig {
			confs = append(confs, c)
		}
	}
	cluster.Conf.Apps = confs
	cluster.bumpAppListVersion()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
		"App %s removed by a peer's config: dropped from the list, its service and routes are the peer's", app.Name)
}
