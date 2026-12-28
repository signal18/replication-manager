// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package moduleset

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The tree of a moduleset, one directory per moduleset (share/opensvc/modulesets/<moduleset>):
//
//	moduleset.json                the export without its rulesets: the modulesets, the
//	                              filtersets, the order of the rulesets, and the style the export
//	                              is written in ($style)
//	rulesets/<ruleset>/ruleset.json  the ruleset (type, public, filterset, children, groups) and
//	                              its variables: class, name, and the value, or, for a file
//	                              variable, its path, mode and owner, its content in a file beside
//	rulesets/<ruleset>/<variable>[.<ext>]  a file variable's content, as it is (a cnf fragment,
//	                              a script)
//
// Build writes the export back byte for byte (TestRoundTrip): every key in its order, every
// number as written, the strings escaped as the collector's export escapes them.

const (
	modulesetFile = "moduleset.json"
	rulesetFile   = "ruleset.json"
	rulesetsDir   = "rulesets"
	styleKey      = "$style"
	valueKey      = "$value"
	filePrefix    = "@file:"
)

// treeStyle is how the tree's own JSON files are written: indented, readable, UTF-8 kept.
var treeStyle = Style{Indent: "  ", ItemSep: ",", KeySep: ": ", FinalLine: true}

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// Decompile writes the tree of the export data under dir, which it creates.
func Decompile(data []byte, dir string) error {
	top, err := Parse(data)
	if err != nil {
		return err
	}
	style, ok := StyleOf(data, top)
	if !ok {
		return fmt.Errorf("the export is written in no known style")
	}
	rulesets, ok := top.Get("rulesets")
	if !ok || rulesets.Kind != Array {
		return fmt.Errorf("the export has no rulesets")
	}
	var names []Value
	for _, r := range rulesets.Items {
		name, ok := r.Get("ruleset_name")
		if !ok || name.Kind != String || !safeName.MatchString(name.Text) {
			return fmt.Errorf("ruleset name %q cannot name a directory", name.Text)
		}
		names = append(names, Str(name.Text))
		if err := decompileRuleset(r, filepath.Join(dir, rulesetsDir, name.Text)); err != nil {
			return fmt.Errorf("ruleset %s: %w", name.Text, err)
		}
	}
	meta := Value{Kind: Object, Fields: []Field{{styleKey, styleValue(style)}}}
	for _, f := range top.Fields {
		if f.Key == "rulesets" {
			f.Value = Value{Kind: Array, Items: names}
		}
		meta.Fields = append(meta.Fields, f)
	}
	return os.WriteFile(filepath.Join(dir, modulesetFile), Encode(meta, treeStyle), 0o644)
}

func decompileRuleset(r Value, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	used := map[string]bool{rulesetFile: true}
	vars, _ := r.Get("variables")
	for i, v := range vars.Items {
		raw, ok := v.Get("var_value")
		if !ok || raw.Kind != String {
			continue
		}
		name, _ := v.Get("var_name")
		split, file, content, ok := splitFileValue(raw.Text, name.Text, used)
		if !ok {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
			return err
		}
		used[file] = true
		vars.Items[i].Set("var_value", split)
	}
	r.Set("variables", vars)
	for i, file := range inlineFiles(vars) {
		raw, _ := vars.Items[i].Get("var_value")
		if err := os.WriteFile(filepath.Join(dir, file), []byte(inlineContent(raw.Text)), 0o644); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, rulesetFile), Encode(r, treeStyle), 0o644)
}

// splitFileValue cuts a file variable's value (a JSON object with its content in fmt) into the
// object without the content and the content, when it writes back exactly; the content's file
// is the variable's name, with the extension of the file's path.
func splitFileValue(raw string, name string, used map[string]bool) (Value, string, string, bool) {
	inner, err := Parse([]byte(raw))
	if err != nil || inner.Kind != Object {
		return Value{}, "", "", false
	}
	content, ok := inner.Get("fmt")
	if !ok || content.Kind != String || strings.Contains(content.Text, "\r") || !utf8.ValidString(content.Text) {
		return Value{}, "", "", false
	}
	style, ok := StyleOf([]byte(raw), inner)
	if !ok || !safeName.MatchString(name) {
		return Value{}, "", "", false
	}
	file := name
	if p, ok := inner.Get("path"); ok && p.Kind == String {
		if ext := path.Ext(p.Text); ext != "" && safeName.MatchString(strings.TrimPrefix(ext, ".")) {
			file += ext
		}
	}
	if used[file] {
		return Value{}, "", "", false
	}
	inner.Set("fmt", Str(filePrefix+file))
	return Value{Kind: Object, Fields: []Field{{styleKey, styleValue(style)}, {valueKey, inner}}}, file, content.Text, true
}

// Build writes the export of the tree at dir.
func Build(dir string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(dir, modulesetFile))
	if err != nil {
		return nil, err
	}
	meta, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", modulesetFile, err)
	}
	sv, _ := meta.Get(styleKey)
	style, err := styleOfValue(sv)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", modulesetFile, err)
	}
	top := Value{Kind: Object, Fields: []Field{}}
	for _, f := range meta.Fields {
		switch f.Key {
		case styleKey:
			continue
		case "rulesets":
			var built []Value
			for _, n := range f.Value.Items {
				r, err := buildRuleset(filepath.Join(dir, rulesetsDir, n.Text))
				if err != nil {
					return nil, fmt.Errorf("ruleset %s: %w", n.Text, err)
				}
				built = append(built, r)
			}
			f.Value = Value{Kind: Array, Items: built}
			if built == nil {
				f.Value.Items = []Value{}
			}
		}
		top.Fields = append(top.Fields, f)
	}
	return Encode(top, style), nil
}

func buildRuleset(dir string) (Value, error) {
	data, err := os.ReadFile(filepath.Join(dir, rulesetFile))
	if err != nil {
		return Value{}, err
	}
	r, err := Parse(data)
	if err != nil {
		return Value{}, err
	}
	vars, _ := r.Get("variables")
	for i, v := range vars.Items {
		val, _ := v.Get("var_value")
		if val.Kind != Object {
			continue
		}
		sv, _ := val.Get(styleKey)
		style, err := styleOfValue(sv)
		if err != nil {
			return Value{}, err
		}
		inner, _ := val.Get(valueKey)
		if c, ok := inner.Get("fmt"); ok && strings.HasPrefix(c.Text, filePrefix) {
			content, err := os.ReadFile(filepath.Join(dir, strings.TrimPrefix(c.Text, filePrefix)))
			if err != nil {
				return Value{}, err
			}
			inner.Set("fmt", Str(string(content)))
		}
		vars.Items[i].Set("var_value", Str(string(Encode(inner, style))))
	}
	r.Set("variables", vars)
	return r, nil
}

func styleValue(s Style) Value {
	data, _ := json.Marshal(s)
	v, _ := Parse(data)
	return v
}

func styleOfValue(v Value) (Style, error) {
	if v.Kind != Object {
		return Style{}, fmt.Errorf("no %s", styleKey)
	}
	var s Style
	err := json.Unmarshal(Encode(v, Style{ItemSep: ",", KeySep: ":"}), &s)
	return s, err
}

// Names are the modulesets of the source tree at tree: its directories holding a moduleset.json.
func Names(tree string) ([]string, error) {
	entries, err := os.ReadDir(tree)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(tree, e.Name(), modulesetFile)); e.IsDir() && err == nil {
			names = append(names, e.Name())
		}
	}
	return names, nil
}
