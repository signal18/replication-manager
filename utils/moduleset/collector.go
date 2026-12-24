// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package moduleset

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// The feed of an OpenSVC collector from the tree: what is missing is created and attached, a
// variable whose value differs is set back to the tree's, a ruleset's type and public flag are set
// back; nothing is ever deleted or detached. The connection comes from the environment only
// (CollectorFromEnv); a dry run reads and logs the writes it would do.

// Collector is the connection to a collector's REST API.
type Collector struct {
	Base     string // COLLECTOR_API, the API root (…/init/rest/api)
	User     string
	Password string
	Dry      bool
	HTTP     *http.Client
	Log      func(string)
}

// ErrNoCollector: the environment does not name the collector.
var ErrNoCollector = errors.New("COLLECTOR_API, COLLECTOR_USER and COLLECTOR_PASSWORD must be set")

// CollectorFromEnv is the collector the environment names: COLLECTOR_API (no default),
// COLLECTOR_USER, COLLECTOR_PASSWORD; COLLECTOR_DRY_RUN=1 (or BO_DRY_RUN=1) for a dry run.
func CollectorFromEnv(log func(string)) (*Collector, error) {
	c := &Collector{
		Base:     strings.TrimRight(os.Getenv("COLLECTOR_API"), "/"),
		User:     os.Getenv("COLLECTOR_USER"),
		Password: os.Getenv("COLLECTOR_PASSWORD"),
		Dry:      os.Getenv("COLLECTOR_DRY_RUN") == "1" || os.Getenv("BO_DRY_RUN") == "1",
		HTTP:     &http.Client{Timeout: 60 * time.Second},
		Log:      log,
	}
	if c.Base == "" || c.User == "" || c.Password == "" {
		return nil, ErrNoCollector
	}
	return c, nil
}

func (c *Collector) log(format string, args ...any) {
	if c.Log != nil {
		c.Log(fmt.Sprintf(format, args...))
	}
}

// api calls the collector; an error names the method, the path and the status, never the
// credentials (F10).
func (c *Collector) api(method, path string, body any, query url.Values) (map[string]any, error) {
	u := c.Base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, rd)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	req.SetBasicAuth(c.User, c.Password)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// the url.Error names the URL only: no credential is in it
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: HTTP %d %.200s", method, path, resp.StatusCode, data)
	}
	out := map[string]any{}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	return out, nil
}

func rows(answer map[string]any) []map[string]any {
	d, ok := answer["data"]
	if !ok {
		return []map[string]any{answer}
	}
	switch t := d.(type) {
	case []any:
		var out []map[string]any
		for _, x := range t {
			if m, ok := x.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	case map[string]any:
		return []map[string]any{t}
	}
	return nil
}

func idOf(m map[string]any) string {
	switch v := m["id"].(type) {
	case float64:
		return fmt.Sprintf("%d", int64(v))
	case string:
		return v
	}
	return ""
}

func (c *Collector) find(path, field, value string) (map[string]any, error) {
	a, err := c.api("GET", path, nil, url.Values{"filters": {field + " " + value}, "limit": {"0"}})
	if err != nil {
		return nil, err
	}
	for _, r := range rows(a) {
		if r[field] == value {
			return r, nil
		}
	}
	return nil, nil
}

// dryID is the id a dry run gives what it would create.
const dryID = "?"

func (c *Collector) write(method, path string, body any, what string) (string, error) {
	if c.Dry {
		c.log("dry run: %s %s %s", method, path, what)
		return dryID, nil
	}
	a, err := c.api(method, path, body, nil)
	if err != nil {
		return "", err
	}
	if r := rows(a); len(r) > 0 {
		return idOf(r[0]), nil
	}
	return "", nil
}

func (c *Collector) findOrCreate(base, field, name string, body map[string]any) (string, bool, error) {
	cur, err := c.find(base, field, name)
	if err != nil {
		return "", false, err
	}
	if cur != nil {
		return idOf(cur), false, nil
	}
	id, err := c.write("POST", base, body, name)
	if err == nil && id == "" {
		err = fmt.Errorf("%s: no id in the answer", name)
	}
	return id, true, err
}

var groupKinds = []string{"publications", "responsibles"}

func (c *Collector) groupIDs(path string) (map[string]bool, error) {
	a, err := c.api("GET", path, nil, url.Values{"limit": {"0"}})
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, r := range rows(a) {
		if id := idOf(r); id != "" {
			ids[id] = true
		}
	}
	return ids, nil
}

// ensureGroups attaches groups to base/id; another group is reported, never detached.
func (c *Collector) ensureGroups(base, id string, groups map[string]map[string]bool, name string) error {
	if id == dryID {
		return nil
	}
	for _, kind := range groupKinds {
		have, err := c.groupIDs(base + "/" + id + "/" + kind)
		if err != nil {
			return err
		}
		for _, g := range sortedKeys(groups[kind]) {
			if !have[g] {
				if _, err := c.write("POST", base+"/"+id+"/"+kind+"/"+g, nil, kind+" "+g+" on "+name); err != nil {
					return err
				}
			}
		}
		var other []string
		for g := range have {
			if !groups[kind][g] {
				other = append(other, g)
			}
		}
		if len(other) > 0 {
			sort.Strings(other)
			c.log("%s: %s also has groups %v (left as is)", name, kind, other)
		}
	}
	return nil
}

func sortedKeys(m map[string]bool) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

// export is the part of a moduleset export the feed writes.
type export struct {
	Modulesets []struct {
		Name       string   `json:"modset_name"`
		Rulesets   []string `json:"rulesets"`
		Modulesets []string `json:"modulesets"`
	} `json:"modulesets"`
	Rulesets []struct {
		Name      string   `json:"ruleset_name"`
		Type      string   `json:"ruleset_type"`
		Public    bool     `json:"ruleset_public"`
		Filterset *string  `json:"fset_name"`
		Rulesets  []string `json:"rulesets"`
		Variables []struct {
			Name  string `json:"var_name"`
			Class string `json:"var_class"`
			Value string `json:"var_value"`
		} `json:"variables"`
	} `json:"rulesets"`
}

// Feed writes the moduleset export data into the collector, every object given the publication
// and responsible groups of the existing moduleset groupsLike.
func (c *Collector) Feed(data []byte, groupsLike string) error {
	var e export
	if err := json.Unmarshal(data, &e); err != nil {
		return err
	}
	if groupsLike == "" {
		return errors.New("no moduleset to copy the groups from (-groups-like)")
	}
	model, err := c.find("/compliance/modulesets", "modset_name", groupsLike)
	if err != nil {
		return err
	}
	if model == nil {
		return fmt.Errorf("no moduleset %s on the collector to copy the groups from", groupsLike)
	}
	groups := map[string]map[string]bool{}
	for _, kind := range groupKinds {
		if groups[kind], err = c.groupIDs("/compliance/modulesets/" + idOf(model) + "/" + kind); err != nil {
			return err
		}
	}
	ids := map[string]string{}
	for _, r := range e.Rulesets {
		rid, created, err := c.findOrCreate("/compliance/rulesets", "ruleset_name", r.Name,
			map[string]any{"ruleset_name": r.Name, "ruleset_type": r.Type, "ruleset_public": r.Public})
		if err != nil {
			return err
		}
		ids[r.Name] = rid
		if rid == dryID {
			c.log("ruleset %s: would be created with %d variables, children %v", r.Name, len(r.Variables), r.Rulesets)
			continue
		}
		cur, err := c.api("GET", "/compliance/rulesets/"+rid, nil, nil)
		if err != nil {
			return err
		}
		if rs := rows(cur); len(rs) > 0 && (rs[0]["ruleset_type"] != r.Type || truthy(rs[0]["ruleset_public"]) != r.Public) {
			if _, err := c.write("POST", "/compliance/rulesets/"+rid, map[string]any{"ruleset_type": r.Type, "ruleset_public": r.Public}, "type/public of "+r.Name); err != nil {
				return err
			}
		}
		if err := c.ensureGroups("/compliance/rulesets", rid, groups, r.Name); err != nil {
			return err
		}
		var states []string
		for _, v := range r.Variables {
			st, err := c.ensureVariable(rid, v.Name, v.Class, v.Value)
			if err != nil {
				return err
			}
			states = append(states, v.Name+" "+st)
		}
		if r.Filterset != nil && *r.Filterset != "" {
			st, err := c.ensureRulesetFilterset(rid, r.Name, *r.Filterset)
			if err != nil {
				return err
			}
			states = append(states, st)
		}
		c.log("ruleset %s (%s)%s: %s", r.Name, rid, map[bool]string{true: " created"}[created], strings.Join(states, ", "))
	}
	for _, r := range e.Rulesets {
		have, err := c.children("/compliance/rulesets/", ids[r.Name], "ruleset_name", r.Name, "rulesets")
		if err != nil {
			return err
		}
		for _, child := range r.Rulesets {
			if !have[child] {
				if _, err := c.write("POST", "/compliance/rulesets/"+ids[r.Name]+"/rulesets/"+ids[child], nil, "attach ruleset "+child+" under "+r.Name); err != nil {
					return err
				}
			}
		}
	}
	mids := map[string]string{}
	for _, m := range e.Modulesets {
		mid, created, err := c.findOrCreate("/compliance/modulesets", "modset_name", m.Name, map[string]any{"modset_name": m.Name})
		if err != nil {
			return err
		}
		mids[m.Name] = mid
		if err := c.ensureGroups("/compliance/modulesets", mid, groups, m.Name); err != nil {
			return err
		}
		if created {
			c.log("moduleset %s (%s) created", m.Name, mid)
		}
	}
	for _, m := range e.Modulesets {
		haveRs, err := c.children("/compliance/modulesets/", mids[m.Name], "modset_name", m.Name, "rulesets")
		if err != nil {
			return err
		}
		haveMs, err := c.children("/compliance/modulesets/", mids[m.Name], "modset_name", m.Name, "modulesets")
		if err != nil {
			return err
		}
		for _, rs := range m.Rulesets {
			if !haveRs[rs] {
				if _, err := c.write("POST", "/compliance/modulesets/"+mids[m.Name]+"/rulesets/"+ids[rs], nil, "attach ruleset "+rs+" to moduleset "+m.Name); err != nil {
					return err
				}
			}
		}
		for _, ms := range m.Modulesets {
			if !haveMs[ms] {
				if _, err := c.write("POST", "/compliance/modulesets/"+mids[m.Name]+"/modulesets/"+mids[ms], nil, "attach moduleset "+ms+" under "+m.Name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		return t == "T" || t == "true" || t == "1"
	}
	return false
}

// children are the names listed under key by the export of base/id for the object named name.
func (c *Collector) children(base, id, field, name, key string) (map[string]bool, error) {
	have := map[string]bool{}
	if id == dryID {
		return have, nil
	}
	a, err := c.api("GET", base+id+"/export", nil, nil)
	if err != nil {
		return nil, err
	}
	list := "rulesets"
	if field == "modset_name" {
		list = "modulesets"
	}
	objs, _ := a[list].([]any)
	for _, o := range objs {
		m, _ := o.(map[string]any)
		if m[field] != name {
			continue
		}
		items, _ := m[key].([]any)
		for _, x := range items {
			if s, ok := x.(string); ok {
				have[s] = true
			}
		}
	}
	return have, nil
}

func (c *Collector) ensureVariable(rid, name, class, value string) (string, error) {
	if rid == dryID {
		return "would be created", nil
	}
	a, err := c.api("GET", "/compliance/rulesets/"+rid+"/variables", nil, url.Values{"limit": {"0"}})
	if err != nil {
		return "", err
	}
	for _, v := range rows(a) {
		if v["var_name"] != name {
			continue
		}
		if v["var_value"] == value && v["var_class"] == class {
			return "unchanged", nil
		}
		_, err := c.write("POST", "/compliance/rulesets/"+rid+"/variables/"+idOf(v), map[string]any{"var_class": class, "var_value": value}, name)
		return "updated", err
	}
	_, err = c.write("POST", "/compliance/rulesets/"+rid+"/variables", map[string]any{"var_name": name, "var_class": class, "var_value": value}, name)
	return "created", err
}

// ensureRulesetFilterset puts ruleset rid on filterset fset (<engine>.<category>.<tag>), made
// with its filter (v_tags.tag_name = <tag>) when missing.
func (c *Collector) ensureRulesetFilterset(rid, name, fset string) (string, error) {
	tag := fset[strings.LastIndex(fset, ".")+1:]
	cur, err := c.find("/filtersets", "fset_name", fset)
	if err != nil {
		return "", err
	}
	var fsetID string
	if cur != nil {
		fsetID = idOf(cur)
	} else {
		a, err := c.api("GET", "/filters", nil, url.Values{"filters": {"f_value " + tag}, "limit": {"0"}})
		if err != nil {
			return "", err
		}
		var fid string
		for _, f := range rows(a) {
			if f["f_table"] == "v_tags" && f["f_field"] == "tag_name" && f["f_op"] == "=" && f["f_value"] == tag {
				fid = idOf(f)
				break
			}
		}
		if fid == "" {
			if fid, err = c.write("POST", "/filters", map[string]any{"f_table": "v_tags", "f_field": "tag_name", "f_op": "=", "f_value": tag}, tag); err != nil {
				return "", err
			}
		}
		if fsetID, err = c.write("POST", "/filtersets", map[string]any{"fset_name": fset, "fset_stats": false}, fset); err != nil {
			return "", err
		}
		if _, err := c.write("POST", "/filtersets/"+fsetID+"/filters/"+fid, nil, "filter "+tag+" in "+fset); err != nil {
			return "", err
		}
	}
	a, err := c.api("GET", "/compliance/rulesets/"+rid+"/export", nil, nil)
	if err != nil {
		return "", err
	}
	objs, _ := a["rulesets"].([]any)
	for _, o := range objs {
		if m, _ := o.(map[string]any); m["ruleset_name"] == name && m["fset_name"] == fset {
			return "filterset " + fset, nil
		}
	}
	if _, err := c.write("POST", "/compliance/rulesets/"+rid+"/filtersets/"+fsetID, nil, name+" on "+fset); err != nil {
		return "", err
	}
	return "filterset " + fset + " set", nil
}
