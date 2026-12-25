// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/moduleset"
)

// The rendering of an app type's files (CONFIGURATOR_TYPES.md section 5): the rulesets of the
// type's moduleset that apply (the unfiltered ones, and those whose filter matches a tag in force of
// the type), their file variables under the app path prefix, with the env of the app (its plan) or
// of its server (a database engine server). The cluster writes them as the app's configurator script
// (APP_CONFIGURATOR_SCRIPT), the start command of its template running it before the engine.

// AppPathPrefix is the path prefix of an app's files in a moduleset: the app's own root.
const AppPathPrefix = moduleset.AppPathPrefix

// AppTokenRe matches a token of a moduleset variable.
var AppTokenRe = regexp.MustCompile(`%%ENV:[A-Z0-9_]+%%`)

// AppFile is one file a type's configurator renders: its path in the container and its content.
type AppFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// appRuleApplies tells whether a ruleset of type t's moduleset renders for an app: one of the type's
// configuration rulesets (<moduleset>.cnf...), unfiltered or filtered by a tag in force.
func (configurator *Configurator) appRuleApplies(t, name, filter string) bool {
	if !strings.HasPrefix(name, ModulesetOf(t)+".cnf") {
		return false
	}
	return filter == "" || configurator.IsFilterInTags(t, filter)
}

// RenderAppFiles renders the files of type t for an app with env. A token the env does not
// resolve refuses the render: an empty value in a configuration file is worse than no file. It
// returns the files sorted by path and the tags of the type that selected a ruleset.
func (configurator *Configurator) RenderAppFiles(t string, env map[string]string) ([]AppFile, []string, error) {
	m := configurator.Module(t)
	if m == nil || len(m.Compliance.Rulesets) == 0 {
		return nil, nil, fmt.Errorf("configurator type %s: no moduleset loaded", t)
	}
	type fileVar struct {
		Path    string `json:"path"`
		Content string `json:"fmt"`
	}
	files := []AppFile{}
	at := map[string]int{} // a path's place in files
	missing := map[string]bool{}
	applied := map[string]bool{}
	// the unfiltered rulesets first, then the tags' in name order: a tag's settings merged over the
	// base file of the same path (single-file rendering, #1495), never written over it
	rules := make([]config.ComplianceRuleset, 0, len(m.Compliance.Rulesets))
	for _, rule := range m.Compliance.Rulesets {
		if configurator.appRuleApplies(t, rule.Name, rule.Filter) {
			rules = append(rules, rule)
		}
	}
	sort.SliceStable(rules, func(i, j int) bool {
		if (rules[i].Filter == "") != (rules[j].Filter == "") {
			return rules[i].Filter == ""
		}
		return rules[i].Filter != "" && rules[i].Name < rules[j].Name
	})
	for _, rule := range rules {
		for _, variable := range rule.Variables {
			if variable.Class != "file" {
				continue
			}
			var f fileVar
			if err := json.Unmarshal([]byte(variable.Value), &f); err != nil {
				return nil, nil, fmt.Errorf("moduleset %s variable %s does not parse: %w", m.Moduleset, variable.Name, err)
			}
			if !strings.HasPrefix(f.Path, AppPathPrefix+"/") || strings.HasSuffix(f.Path, "/") {
				continue
			}
			fpath := path.Clean(strings.TrimPrefix(f.Path, AppPathPrefix))
			for _, token := range AppTokenRe.FindAllString(fpath+f.Content, -1) {
				if _, ok := env[token]; !ok {
					missing[token] = true
				}
			}
			file := AppFile{Path: misc.ExtractKey(fpath, env), Content: misc.ExtractKey(f.Content, env)}
			if i, ok := at[file.Path]; ok {
				files[i].Content = mergeConfigText(files[i].Content, file.Content, genericRules)
			} else {
				at[file.Path] = len(files)
				files = append(files, file)
			}
			if rule.Filter != "" {
				for _, tag := range configurator.Tags(t) {
					if filterMatchesTag(rule.Filter, tag) {
						applied[tag] = true
					}
				}
			}
		}
	}
	if len(missing) > 0 {
		tokens := make([]string, 0, len(missing))
		for tok := range missing {
			tokens = append(tokens, tok)
		}
		sort.Strings(tokens)
		return nil, nil, fmt.Errorf("moduleset %s uses tokens an app does not provide: %s", m.Moduleset, strings.Join(tokens, ", "))
	}
	// the overlay's files (overlay.go): a file of the same path replaced, else added; an app has no
	// link and no host bootstrap
	overlay, err := configurator.overlayEntries(t, env, "", "")
	if err != nil {
		return nil, nil, err
	}
	for _, e := range overlay {
		if e.target != "" {
			continue
		}
		file := AppFile{Path: "/" + e.archive, Content: e.content}
		if i, ok := at[file.Path]; ok {
			files[i] = file
		} else {
			at[file.Path] = len(files)
			files = append(files, file)
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	tags := make([]string, 0, len(applied))
	for tag := range applied {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return files, tags, nil
}

// AppTokens are the tokens type t's moduleset uses (the path tokens excepted) with their value in
// env, by name without the %%ENV: %% wrapping.
func (configurator *Configurator) AppTokens(t string, env map[string]string) map[string]string {
	out := map[string]string{}
	for _, rule := range configurator.Rulesets(t) {
		for _, variable := range rule.Variables {
			for _, token := range AppTokenRe.FindAllString(variable.Value, -1) {
				if val, ok := env[token]; ok && token != "%%ENV:POD%%" && token != "%%ENV:SVC_CONF_ENV_BASE_DIR%%" {
					out[strings.TrimSuffix(strings.TrimPrefix(token, "%%ENV:"), "%%")] = val
				}
			}
		}
	}
	return out
}

// TagRendersFiles tells whether a tag of type t selects a ruleset of its moduleset (a file of its
// apps changes with it), false for a DDL tag (a destination's tables only) or a tag the moduleset
// does not filter on.
func (configurator *Configurator) TagRendersFiles(t, tag string) bool {
	for _, rule := range configurator.Rulesets(t) {
		if rule.Filter == "" || !filterMatchesTag(rule.Filter, tag) || !strings.HasPrefix(rule.Name, ModulesetOf(t)+".cnf") {
			continue
		}
		for _, v := range rule.Variables {
			if v.Class == "file" {
				return true
			}
		}
	}
	return false
}

// TypeTagContent is what a tag of app type t writes: each file of the rulesets of the type's moduleset
// the tag selects, under a "# <path>" line, unrendered (its tokens as the moduleset writes them), ""
// for a tag that writes no file (a DDL tag: the CDC destination's tables). Configs > Apps shows it.
func (configurator *Configurator) TypeTagContent(t, tag string) string {
	type fileVar struct {
		Path    string `json:"path"`
		Content string `json:"fmt"`
	}
	var b strings.Builder
	for _, rule := range configurator.Rulesets(t) {
		if rule.Filter == "" || !filterMatchesTag(rule.Filter, tag) || !strings.HasPrefix(rule.Name, ModulesetOf(t)+".cnf") {
			continue
		}
		for _, v := range rule.Variables {
			var f fileVar
			if v.Class != "file" || json.Unmarshal([]byte(v.Value), &f) != nil {
				continue
			}
			b.WriteString("# " + strings.TrimPrefix(f.Path, AppPathPrefix) + "\n" + f.Content)
			if !strings.HasSuffix(f.Content, "\n") {
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}
