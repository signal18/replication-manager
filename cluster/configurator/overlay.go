// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/moduleset"
	"github.com/signal18/replication-manager/utils/releases"
)

// The overlay (doc/implementation/cluster/configurator/OVERLAY.md): the real files of
// share/configurator/overlay/<top>/<branch...>/<path in the archive>, embedded, applied after the
// moduleset is rendered. A branch applies when its ruleset applies to the type (the render's own
// rule) and every ancestor ruleset with a filter matches a tag in force; bootstrap/<arch>/ only for
// the server's architecture. A file replaces the compliance's of its path or is added, its
// %%ENV%% substituted as in the moduleset, 0755 when executable in git, else 0644; a link is
// written as it is. The manifest (share/configurator/overlay.txt, make modulesets) lists them: the
// embedded files carry neither the modes nor the links of git.

// overlayFS is where the overlay is read from (the embedded share; a test may replace it).
var overlayFS fs.FS = share.EmbededDbModuleFS

const overlayDir = "configurator/overlay"

// overlayLines are the entries of the overlay of type t's moduleset under its top directory top,
// with the moduleset's root ruleset; none when the moduleset has no overlay.
func overlayLines(t, top string) ([]moduleset.OverlayLine, string, error) {
	_, root, ok := moduleset.OverlayRoot(ModulesetOf(t))
	if !ok {
		return nil, "", nil
	}
	data, err := fs.ReadFile(overlayFS, path.Join(path.Dir(overlayDir), moduleset.OverlayManifest))
	if err != nil {
		return nil, root, fmt.Errorf("configurator overlay: %w", err)
	}
	var out []moduleset.OverlayLine
	for _, l := range moduleset.ParseOverlayManifest(data) {
		if (l.Ruleset == root || strings.HasPrefix(l.Ruleset, root+".")) && strings.HasPrefix(l.Path, top+"/") {
			out = append(out, l)
		}
	}
	return out, root, nil
}

// overlayBranchApplies tells whether the branch of ruleset name applies to type t: the ruleset
// itself as the render writes its files, and every ancestor with a filter matching a tag in force.
// A branch the loaded moduleset lacks (a pull copy older than the overlay) does not apply.
func (configurator *Configurator) overlayBranchApplies(t, root, name string, byName map[string]*config.ComplianceRuleset) bool {
	rule, ok := byName[name]
	if !ok {
		return false
	}
	var self bool
	switch t {
	case TypeDB:
		self = configurator.ruleApplies(TypeDB, rule, configurator.IsFilterInTags(TypeDB, rule.Filter) || rule.Name == root+".generic")
	case TypeProxy:
		self = configurator.ruleApplies(TypeProxy, rule, configurator.IsFilterInTags(TypeProxy, rule.Filter) || rule.Filter == "")
	default:
		self = configurator.appRuleApplies(t, rule.Name, rule.Filter)
	}
	if !self {
		return false
	}
	for n := name; n != root; {
		i := strings.LastIndex(n, ".")
		if i < 0 {
			break
		}
		n = n[:i]
		if a, ok := byName[n]; ok && a.Filter != "" && !configurator.IsFilterInTags(t, a.Filter) {
			return false
		}
	}
	return true
}

// overlayTop is the top directory of type t's overlay: for a database server, the directory of
// its product (dbProduct), else the moduleset's one.
func (configurator *Configurator) overlayTop(t string, env map[string]string) string {
	if ModulesetOf(t) == moduleset.DatabaseModuleset {
		return configurator.dbProduct(env)
	}
	dir, _, _ := moduleset.OverlayRoot(ModulesetOf(t))
	return dir
}

// dbProduct is the database product of a server (mariadb, mysql, percona: moduleset.
// DatabaseProducts), the one its configuration is rendered for: the flavor of the version in its
// template environment (DBVersionEnv: the version the server reports, else the one of the MariaDB
// image it is deployed from), else the one of the cluster's database image (prov-db-docker-img,
// the product the cluster chose), mariadb when neither names one of the three (the database
// moduleset's own product, which every server took before the products had their directory).
// When the server reports another product than the image names, the server's wins: what it runs.
func (configurator *Configurator) dbProduct(env map[string]string) string {
	chosen := ""
	if img := configurator.ClusterConfig.ProvDbImg; img != "" {
		chosen = releases.FlavorOfImage(img)
	}
	if v := dbVersionOf(env); v != nil {
		reported := strings.ToLower(v.Flavor)
		if isDBProduct(reported) {
			if isDBProduct(chosen) && chosen != reported && configurator.Logger != nil {
				configurator.Logger.Warnf("Configurator overlay: the server runs %s, the database image %s names %s: the overlay of %s applies", v.Flavor, configurator.ClusterConfig.ProvDbImg, chosen, reported)
			}
			return reported
		}
	}
	if isDBProduct(chosen) {
		return chosen
	}
	return moduleset.DatabaseProducts[0]
}

func isDBProduct(p string) bool {
	for _, d := range moduleset.DatabaseProducts {
		if p == d {
			return true
		}
	}
	return false
}

// overlayEntry is one overlay entry that applies: its path in the archive, and its content and
// mode, or its link target.
type overlayEntry struct {
	archive string
	content string
	mode    os.FileMode
	target  string
}

// overlayEntries are the overlay entries of type t that apply, %%ENV%% substituted with env, for
// a server of architecture arch (uname -m: x86_64, aarch64; "" unknown: no bootstrap/ entry, and
// skipped says that one existed).
func (configurator *Configurator) overlayEntries(t string, env map[string]string, arch string) (entries []overlayEntry, skipped bool, err error) {
	lines, root, err := overlayLines(t, configurator.overlayTop(t, env))
	if err != nil || len(lines) == 0 {
		return nil, false, err
	}
	byName := map[string]*config.ComplianceRuleset{}
	rules := configurator.Rulesets(t)
	for i := range rules {
		byName[rules[i].Name] = &rules[i]
	}
	for _, l := range lines {
		if !configurator.overlayBranchApplies(t, root, l.Ruleset, byName) {
			continue
		}
		if rest, ok := strings.CutPrefix(l.Archive, "bootstrap/"); ok {
			if arch == "" {
				skipped = true
				continue
			}
			if a, _, _ := strings.Cut(rest, "/"); a != arch {
				continue
			}
		}
		if l.Mode == "link" {
			entries = append(entries, overlayEntry{archive: l.Archive, target: l.Target})
			continue
		}
		data, err := fs.ReadFile(overlayFS, path.Join(overlayDir, l.Source))
		if err != nil {
			return nil, skipped, fmt.Errorf("configurator overlay %s: %w", l.Source, err)
		}
		mode := os.FileMode(0o644)
		if l.Mode == "0755" {
			mode = 0o755
		}
		entries = append(entries, overlayEntry{archive: l.Archive, content: misc.ExtractKey(string(data), env), mode: mode})
	}
	return entries, skipped, nil
}

// applyOverlay writes the overlay entries of type t that apply under root, the directory the
// archive is made of (<datadir>/init); skipped: a bootstrap/ entry left out, the architecture
// being unknown.
func (configurator *Configurator) applyOverlay(t, root string, env map[string]string, arch string) (bool, error) {
	entries, skipped, err := configurator.overlayEntries(t, env, arch)
	if err != nil {
		return skipped, err
	}
	for _, e := range entries {
		dest := filepath.Join(root, filepath.FromSlash(e.archive))
		if err := os.MkdirAll(filepath.Dir(dest), 0o775); err != nil {
			return skipped, fmt.Errorf("configurator overlay %s: %w", e.archive, err)
		}
		if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
			return skipped, fmt.Errorf("configurator overlay %s: %w", e.archive, err)
		}
		if e.target != "" {
			err = os.Symlink(e.target, dest)
		} else if err = os.WriteFile(dest, []byte(e.content), e.mode); err == nil {
			err = os.Chmod(dest, e.mode)
		}
		if err != nil {
			return skipped, fmt.Errorf("configurator overlay %s: %w", e.archive, err)
		}
	}
	return skipped, nil
}
