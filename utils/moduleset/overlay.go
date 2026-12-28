// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package moduleset

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// The configurator overlay (doc/implementation/cluster/configurator/OVERLAY.md): files of the
// repository added to, or replacing, those of a moduleset's compliance in a server's archive.
//
//	share/configurator/overlay/<top>/<branch...>/<path in the archive>
//
// <top> names a moduleset (OverlayRoot), each <branch> directory level one segment of a ruleset
// of it, without the moduleset's ".cnf" prefix (generic/enginespider = <moduleset>.cnf.generic.
// enginespider). BuildOverlay writes, in each branch, a symbolic link to the decompiled tree's file
// for every file that ruleset writes (and the ruleset's own symbolic links), and the manifest
// (OverlayManifest) of the real entries: what the render applies, the embedded binary having
// neither the links nor the modes of git. A symbolic link of the overlay that leaves the archive
// (mysql/generic/init/dbjobs_new -> ../../../mariadb/generic/init/dbjobs_new) is a file shared
// with another branch or product: its manifest line names the file it links to.

// AppPathPrefix is the prefix of a file's path in a moduleset: the root of the archive.
const AppPathPrefix = "%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%"

// OverlayManifest is the name of the manifest of the overlay, beside its directory.
const OverlayManifest = "overlay.txt"

// overlayBootstrap is the one archive directory the compliance does not have: bootstrap/<arch>/.
const overlayBootstrap = "bootstrap"

// OverlayRoot is the top directory of the overlay of moduleset ms and the name of its root
// ruleset (the branches are its descendants): proxy for the proxies' moduleset, the product for a
// <product>.svc.mrm.db one; ok false for a moduleset without an overlay (the node ones). The
// database moduleset has one top directory per database product (OverlayTops), mariadb first.
func OverlayRoot(ms string) (dir string, root string, ok bool) {
	switch {
	case ms == "mariadb.svc.mrm.proxy":
		return "proxy", ms + ".cnf", true
	case strings.HasSuffix(ms, ".svc.mrm.db") && !strings.Contains(strings.TrimSuffix(ms, ".svc.mrm.db"), "."):
		return strings.TrimSuffix(ms, ".svc.mrm.db"), ms + ".cnf", true
	}
	return "", "", false
}

// DatabaseModuleset is the moduleset of the MariaDB, MySQL and Percona servers.
const DatabaseModuleset = "mariadb.svc.mrm.db"

// DatabaseProducts are the top directories of the database moduleset's overlay, one per product
// (decided 25/12: MySQL and MariaDB have diverged, their binaries come from different
// repositories): a server takes the directory of its product only. Each mirrors the branches of
// the compliance and carries its links; a file common to the three is one file, the others' copy
// a relative symbolic link to it (BuildOverlay).
var DatabaseProducts = []string{"mariadb", "mysql", "percona"}

// OverlayTops are the top directories of the overlay of moduleset ms (OverlayRoot): one per
// database product for the database moduleset, else OverlayRoot's.
func OverlayTops(ms string) []string {
	if ms == DatabaseModuleset {
		return DatabaseProducts
	}
	if dir, _, ok := OverlayRoot(ms); ok {
		return []string{dir}
	}
	return nil
}

// IsOverlayBranch tells whether ruleset name is a branch of the overlay of root (OverlayRoot): the
// root itself or one of its descendants, the host scripts' rulesets excepted.
func IsOverlayBranch(root, name string) bool {
	return (name == root || strings.HasPrefix(name, root+".")) && !strings.Contains(name, HostRulesetSegment)
}

// BranchDir is the directory of ruleset name under the overlay's top directory ("" for the root).
func BranchDir(root, name string) string {
	if name == root {
		return ""
	}
	return strings.ReplaceAll(strings.TrimPrefix(name, root+"."), ".", "/")
}

// SplitOverlayPath cuts rel, a slash path under an overlay's top directory, into the ruleset of
// its branch and its path in the archive: the longest leading directories naming a branch
// (isBranch) followed by a first archive directory (roots). ok false: rel is in no branch.
func SplitOverlayPath(root, rel string, isBranch func(string) bool, roots map[string]bool) (string, string, bool) {
	parts := strings.Split(rel, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		name := root
		if i > 0 {
			name += "." + strings.Join(parts[:i], ".")
		}
		if isBranch(name) && i < len(parts)-1 && roots[parts[i]] {
			return name, strings.Join(parts[i:], "/"), true
		}
	}
	return "", "", false
}

// TreeEntry is one entry a ruleset of the decompiled tree writes into the archive: a file (its
// content file in the ruleset's directory) or a symbolic link (its target).
type TreeEntry struct {
	Ruleset string
	Archive string // the path in the archive
	Content string // the content file, beside the ruleset's ruleset.json; "" for a link
	Target  string // a link's target; "" for a file
}

// TreeEntries are the entries the overlay branches of moduleset ms write, read from its decompiled
// tree, in the order of its rulesets.
func TreeEntries(tree, ms string) ([]TreeEntry, error) {
	_, root, ok := OverlayRoot(ms)
	if !ok {
		return nil, nil
	}
	meta, err := readJSON(filepath.Join(tree, ms, modulesetFile))
	if err != nil {
		return nil, err
	}
	names, _ := meta.Get("rulesets")
	var out []TreeEntry
	for _, n := range names.Items {
		if !IsOverlayBranch(root, n.Text) {
			continue
		}
		r, err := readJSON(filepath.Join(tree, ms, rulesetsDir, n.Text, rulesetFile))
		if err != nil {
			return nil, err
		}
		vars, _ := r.Get("variables")
		inline := inlineFiles(vars)
		for i, v := range vars.Items {
			class, _ := v.Get("var_class")
			raw, _ := v.Get("var_value")
			switch class.Text {
			case "file", "fileprop":
				var inner Value
				var content string
				if raw.Kind == Object {
					inner, _ = raw.Get(valueKey)
					c, _ := inner.Get("fmt")
					content = strings.TrimPrefix(c.Text, filePrefix)
				} else if f, ok := inline[i]; ok {
					inner, _ = Parse([]byte(raw.Text))
					content = f
				} else {
					continue
				}
				p, _ := inner.Get("path")
				if a, ok := archivePath(p.Text); ok && content != "" {
					out = append(out, TreeEntry{Ruleset: n.Text, Archive: a, Content: content})
				}
			case "symlink":
				l, err := Parse([]byte(raw.Text))
				if err != nil {
					continue
				}
				s, _ := l.Get("symlink")
				target, _ := l.Get("target")
				if a, ok := archivePath(s.Text); ok && target.Text != "" {
					out = append(out, TreeEntry{Ruleset: n.Text, Archive: a, Target: target.Text})
				}
			}
		}
	}
	return out, nil
}

// archivePath is a moduleset path in the archive; ok false for a directory or a path outside it.
func archivePath(p string) (string, bool) {
	if !strings.HasPrefix(p, AppPathPrefix+"/") || strings.HasSuffix(p, "/") {
		return "", false
	}
	a := path.Clean(strings.TrimPrefix(p, AppPathPrefix+"/"))
	return a, a != "." && !strings.HasPrefix(a, "../")
}

// inlineFiles are the content files of the file variables whose value stays a string in the tree
// (no content, a reference, a content that cannot be split exactly: post_bootstrap, the .pem
// files, dbjobs_new), by index: the variable's name with the extension of its path, written by
// Decompile beside the ruleset (never read by Build), so that the overlay can link them as the
// others. A name already taken has none.
func inlineFiles(vars Value) map[int]string {
	used := map[string]bool{rulesetFile: true}
	for _, v := range vars.Items {
		if raw, _ := v.Get("var_value"); raw.Kind == Object {
			inner, _ := raw.Get(valueKey)
			c, _ := inner.Get("fmt")
			used[strings.TrimPrefix(c.Text, filePrefix)] = true
		}
	}
	out := map[int]string{}
	for i, v := range vars.Items {
		class, _ := v.Get("var_class")
		raw, _ := v.Get("var_value")
		name, _ := v.Get("var_name")
		if class.Text != "file" || raw.Kind != String || !safeName.MatchString(name.Text) {
			continue
		}
		inner, err := Parse([]byte(raw.Text))
		if err != nil || inner.Kind != Object {
			continue
		}
		p, _ := inner.Get("path")
		if _, ok := archivePath(p.Text); !ok {
			continue
		}
		file := name.Text
		if ext := path.Ext(p.Text); ext != "" && safeName.MatchString(strings.TrimPrefix(ext, ".")) {
			file += ext
		}
		if used[file] {
			continue
		}
		used[file] = true
		out[i] = file
	}
	return out
}

// inlineContent is the content of an inline file variable: its fmt, empty when it has none.
func inlineContent(raw string) string {
	inner, _ := Parse([]byte(raw))
	c, _ := inner.Get("fmt")
	return c.Text
}

func readJSON(p string) (Value, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return Value{}, err
	}
	v, err := Parse(data)
	if err != nil {
		return Value{}, fmt.Errorf("%s: %w", p, err)
	}
	return v, nil
}

// overlayModuleset is what BuildOverlay knows of one moduleset with an overlay.
type overlayModuleset struct {
	root     string
	branches map[string]bool
	roots    map[string]bool   // the first directories of the archive
	links    map[string]string // its generated links
}

// BuildOverlay writes, under overlay (share/configurator/overlay), the links of every branch of the
// modulesets of the decompiled tree, removes the stale ones, and writes the manifest of the real
// entries at manifest; with check, it writes nothing and names every missing, stale or extra link
// and a manifest that differs. A real entry in no branch of its moduleset is an error, as is a top
// directory naming no moduleset. A real file is never touched.
func BuildOverlay(tree, overlay, manifest string, check bool) ([]string, error) {
	names, err := Names(tree)
	if err != nil {
		return nil, err
	}
	// the links are relative: computed between the resolved directories (a temporary directory
	// may sit behind a symbolic link)
	realTree, realOverlay := resolved(tree), resolved(overlay)
	tops := map[string]*overlayModuleset{}
	links := map[string]string{} // every generated link: its path under overlay -> its target
	for _, ms := range names {
		_, root, ok := OverlayRoot(ms)
		if !ok {
			continue
		}
		entries, err := TreeEntries(tree, ms)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ms, err)
		}
		meta, _ := readJSON(filepath.Join(tree, ms, modulesetFile))
		rs, _ := meta.Get("rulesets")
		for _, dir := range OverlayTops(ms) {
			m := &overlayModuleset{root: root, branches: map[string]bool{}, roots: map[string]bool{overlayBootstrap: true}, links: map[string]string{}}
			for _, n := range rs.Items {
				if IsOverlayBranch(root, n.Text) {
					m.branches[n.Text] = true
				}
			}
			for _, e := range entries {
				m.roots[strings.Split(e.Archive, "/")[0]] = true
				link := path.Join(dir, BranchDir(root, e.Ruleset), e.Archive)
				if _, dup := m.links[link]; dup {
					continue
				}
				target := e.Target
				if e.Content != "" {
					abs := filepath.Join(realTree, ms, rulesetsDir, e.Ruleset, e.Content)
					target, err = filepath.Rel(filepath.Join(realOverlay, filepath.FromSlash(path.Dir(link))), abs)
					if err != nil {
						return nil, err
					}
					target = filepath.ToSlash(target)
				}
				m.links[link] = target
				links[link] = target
			}
			tops[dir] = m
		}
	}

	var problems []string
	var lines []string
	seen := map[string]bool{}
	err = filepath.WalkDir(overlay, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) && p == overlay {
				return filepath.SkipDir
			}
			return err
		}
		rel, _ := filepath.Rel(overlay, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		top, under, _ := strings.Cut(rel, "/")
		m := tops[top]
		if m == nil {
			return fmt.Errorf("overlay %s: %s names no moduleset", rel, top)
		}
		if d.IsDir() || under == "" {
			if !d.IsDir() {
				return fmt.Errorf("overlay %s: a file outside any branch", rel)
			}
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		isLink := info.Mode()&fs.ModeSymlink != 0
		target := ""
		if isLink {
			target, _ = os.Readlink(p)
		}
		if want, generated := m.links[rel]; generated && isLink {
			seen[rel] = true
			if target != want {
				if check {
					problems = append(problems, "stale link "+rel)
				} else if err := relink(p, want); err != nil {
					return err
				}
			}
			return nil
		}
		if isLink && strings.Contains(target, "opensvc/modulesets/") {
			// a link to the decompiled tree that no ruleset writes any more
			if check {
				problems = append(problems, "extra link "+rel)
				return nil
			}
			return os.Remove(p)
		}
		seen[rel] = true // a real file replaces the link of its path
		ruleset, archive, ok := SplitOverlayPath(m.root, under, func(n string) bool { return m.branches[n] }, m.roots)
		if !ok {
			return fmt.Errorf("overlay %s matches no compliance branch of %s", rel, m.root)
		}
		source := rel
		if isLink && escapesArchive(archive, target) {
			// a file shared with another branch or product: the content of the overlay file it
			// links to (go:embed keeps no link), never a link in the archive
			shared, err := sharedFile(realOverlay, p)
			if err != nil {
				return fmt.Errorf("overlay %s: %w", rel, err)
			}
			if info, err = os.Stat(p); err != nil {
				return err
			}
			isLink, source = false, shared
		}
		mode := "0644"
		switch {
		case isLink:
			mode = "link"
		case info.Mode()&0o111 != 0:
			mode = "0755"
		}
		line := strings.Join([]string{mode, ruleset, archive, rel}, "\t")
		if isLink {
			line += "\t" + target
		} else if source != rel {
			line += "\t" + source
		}
		lines = append(lines, line)
		return nil
	})
	if err != nil {
		return nil, err
	}
	var missing []string
	for rel := range links {
		if !seen[rel] {
			missing = append(missing, rel)
		}
	}
	sort.Strings(missing)
	for _, rel := range missing {
		if check {
			problems = append(problems, "missing link "+rel)
		} else if err := relink(filepath.Join(overlay, filepath.FromSlash(rel)), links[rel]); err != nil {
			return nil, err
		}
	}
	sort.Strings(lines)
	data := []byte("# The real entries of share/configurator/overlay (mode, ruleset, path in the archive, path in the overlay[, link target, or the file a shared file links to]).\n# Generated by make modulesets (tools/moduleset), never edited.\n" + strings.Join(lines, "\n") + "\n")
	if check {
		if have, err := os.ReadFile(manifest); err != nil || !bytes.Equal(have, data) {
			problems = append(problems, manifest+" differs")
		}
	} else if err := os.WriteFile(manifest, data, 0o644); err != nil {
		return nil, err
	}
	sort.Strings(problems)
	return problems, nil
}

// escapesArchive tells whether a link at archive path a, to target, leaves the archive: a link
// to another overlay file (../../../mariadb/generic/init/dbjobs_new), which the archive gets the
// content of; a link that stays in the archive (../replication-manager.d/x.cnf) is written as it is.
func escapesArchive(a, target string) bool {
	if path.IsAbs(target) {
		return false
	}
	j := path.Join(path.Dir(a), target)
	return j == ".." || strings.HasPrefix(j, "../")
}

// sharedFile is the path under the overlay of the regular file the link p resolves to; an error
// when it resolves to no regular file of the overlay.
func sharedFile(realOverlay, p string) (string, error) {
	if _, err := filepath.EvalSymlinks(p); err != nil {
		return "", fmt.Errorf("a link to no file: %w", err)
	}
	r := resolved(p)
	st, err := os.Stat(r)
	if err != nil || !st.Mode().IsRegular() {
		return "", fmt.Errorf("a link to %s, no regular file", r)
	}
	rel, err := filepath.Rel(realOverlay, r)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("a link to %s, outside the overlay", r)
	}
	return filepath.ToSlash(rel), nil
}

// resolved is the absolute path of p, its symbolic links resolved as far as it exists.
func resolved(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	return filepath.Join(resolved(filepath.Dir(abs)), filepath.Base(abs))
}

// relink makes p a symbolic link to target, its directory created.
func relink(p, target string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Symlink(target, p)
}

// OverlayLine is one entry of the manifest.
type OverlayLine struct {
	Mode    string // 0644, 0755 or link
	Ruleset string
	Archive string
	Path    string // the entry's own path under the overlay directory (its top directory first)
	Source  string // the file its content is read from, under the overlay directory: Path, or the
	// file a shared file links to
	Target string // a link's
}

// ParseOverlayManifest reads the manifest BuildOverlay writes.
func ParseOverlayManifest(data []byte) []OverlayLine {
	var out []OverlayLine
	for _, l := range strings.Split(string(data), "\n") {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) < 4 {
			continue
		}
		o := OverlayLine{Mode: f[0], Ruleset: f[1], Archive: f[2], Path: f[3], Source: f[3]}
		if len(f) > 4 {
			if o.Mode == "link" {
				o.Target = f[4]
			} else {
				o.Source = f[4]
			}
		}
		out = append(out, o)
	}
	return out
}
