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
	"github.com/signal18/replication-manager/utils/version"
)

// The overlay (doc/implementation/cluster/configurator/OVERLAY.md): the real files of
// share/configurator/overlay/<top>/<branch...>/<path in the archive>, embedded, applied after the
// moduleset is rendered. A branch applies when its ruleset applies to the type (the render's own
// rule) and every ancestor ruleset with a filter matches a tag in force; bootstrap/<arch>/ from the
// branch the delivery selects only (bootstrapRuleset), for the server's architecture, every
// architecture when it is unknown. A file replaces the compliance's of its path or is added, its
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
// its product (DBProduct), else the moduleset's one.
func (configurator *Configurator) overlayTop(t string, env map[string]string) string {
	if ModulesetOf(t) == moduleset.DatabaseModuleset {
		return string(configurator.DBProduct(dbVersionOf(env)))
	}
	dir, _, _ := moduleset.OverlayRoot(ModulesetOf(t))
	return dir
}

// DBProduct is the database product of a server (mariadb, mysql, percona: moduleset.
// DatabaseProducts), the one its configuration and its host scripts are for: the flavor of v, the
// version its configuration is rendered for (SVC_CONF_ENV_DB_VERSION: the version the server
// reports, else the one of the MariaDB image it is deployed from; nil when unknown), else the one
// of the cluster's database image (prov-db-docker-img, the product the cluster chose), mariadb when
// neither names one of the three (the database moduleset's own product, which every server took
// before the products had their directory). When the server reports another product than the image
// names, the server's wins: what it runs.
func (configurator *Configurator) DBProduct(v *version.Version) Product {
	chosen := ""
	if img := configurator.ClusterConfig.ProvDbImg; img != "" {
		chosen = releases.FlavorOfImage(img)
	}
	if v != nil {
		reported := strings.ToLower(v.Flavor)
		if isDBProduct(reported) {
			if isDBProduct(chosen) && chosen != reported && configurator.Logger != nil {
				configurator.Logger.Warnf("Configurator overlay: the server runs %s, the database image %s names %s: the overlay of %s applies", v.Flavor, configurator.ClusterConfig.ProvDbImg, chosen, reported)
			}
			return Product(reported)
		}
	}
	if isDBProduct(chosen) {
		return Product(chosen)
	}
	return Product(moduleset.DatabaseProducts[0])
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
// a server of architecture arch (uname -m: x86_64, aarch64; "" unknown: every bootstrap/<arch>/ the
// overlay has, the host's bootstrap taking its own) and, for a proxy, of type proxyType. The host
// scripts (bootstrap/) come from the one branch the delivery selects (bootstrapRuleset), never from
// the collector's filters.
func (configurator *Configurator) overlayEntries(t string, env map[string]string, arch string, proxyType string) ([]overlayEntry, error) {
	lines, root, err := overlayLines(t, configurator.overlayTop(t, env))
	if err != nil || len(lines) == 0 {
		return nil, err
	}
	byName := map[string]*config.ComplianceRuleset{}
	rules := configurator.Rulesets(t)
	for i := range rules {
		byName[rules[i].Name] = &rules[i]
	}
	hostRuleset := configurator.bootstrapRuleset(t, root, proxyType)
	var entries []overlayEntry
	for _, l := range lines {
		if rest, ok := strings.CutPrefix(l.Archive, "bootstrap/"); ok {
			if hostRuleset == "" || l.Ruleset != hostRuleset {
				continue
			}
			if a, _, _ := strings.Cut(rest, "/"); arch != "" && a != arch {
				continue
			}
		} else if !configurator.overlayBranchApplies(t, root, l.Ruleset, byName) {
			continue
		}
		if l.Mode == "link" {
			entries = append(entries, overlayEntry{archive: l.Archive, target: l.Target})
			continue
		}
		data, err := fs.ReadFile(overlayFS, path.Join(overlayDir, l.Source))
		if err != nil {
			return nil, fmt.Errorf("configurator overlay %s: %w", l.Source, err)
		}
		mode := os.FileMode(0o644)
		if l.Mode == "0755" {
			mode = 0o755
		}
		entries = append(entries, overlayEntry{archive: l.Archive, content: misc.ExtractKey(string(data), env), mode: mode})
	}
	return entries, nil
}

// HostScript is the raw content of the host script name of the overlay branch dir under top
// (OVERLAY.md: <top>/<dir>/bootstrap/<arch>/<name>), for the architecture arch: the VM install
// fragment read by the guest's installer, outside any archive. An error when the overlay has none.
func HostScript(top, dir, arch, name string) ([]byte, error) {
	data, err := fs.ReadFile(overlayFS, path.Join(path.Dir(overlayDir), moduleset.OverlayManifest))
	if err != nil {
		return nil, fmt.Errorf("configurator overlay: %w", err)
	}
	want := path.Join(top, dir, "bootstrap", arch, name)
	for _, l := range moduleset.ParseOverlayManifest(data) {
		if l.Path == want && l.Mode != "link" {
			return fs.ReadFile(overlayFS, path.Join(overlayDir, l.Source))
		}
	}
	return nil, fmt.Errorf("%w: no %s in the configurator overlay", ErrNotDelivered, want)
}

// applyOverlay writes the overlay entries of type t that apply (overlayEntries) under root, the
// directory the archive is made of (<datadir>/init), each file with the header of a generated file
// as the moduleset's files get it (withGeneratedHeader).
func (configurator *Configurator) applyOverlay(t, root string, env map[string]string, arch string, proxyType string) error {
	entries, err := configurator.overlayEntries(t, env, arch, proxyType)
	if err != nil {
		return err
	}
	for _, e := range entries {
		dest := filepath.Join(root, filepath.FromSlash(e.archive))
		if err := os.MkdirAll(filepath.Dir(dest), 0o775); err != nil {
			return fmt.Errorf("configurator overlay %s: %w", e.archive, err)
		}
		if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("configurator overlay %s: %w", e.archive, err)
		}
		if e.target != "" {
			err = os.Symlink(e.target, dest)
		} else if err = os.WriteFile(dest, []byte(withGeneratedHeader(e.content, env["%%ENV:GENLINE%%"])), e.mode); err == nil {
			err = os.Chmod(dest, e.mode)
		}
		if err != nil {
			return fmt.Errorf("configurator overlay %s: %w", e.archive, err)
		}
	}
	return nil
}
