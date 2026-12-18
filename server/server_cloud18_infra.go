// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"

	repmanmcp "github.com/signal18/replication-manager/mcp"
	"github.com/signal18/replication-manager/utils/releases"
)

// Consumer side of self-service clusters (issue #1838): from this instance, act
// on a Cloud18 infrastructure (a partner's replication-manager, one of the
// api-public-url of the marketplace) as this instance's Cloud18 identity, the
// same way the dashboard's peer proxy does: log into the partner's API with the
// GitLab credentials, then call it. The partner applies its self-service rules
// (cloud18-self-service-clusters, per-user limit) and its ACL; nothing here
// grants anything.

const peerCallTimeout = 45 * time.Second

// peerSession is an authenticated session on a partner infrastructure.
type peerSession struct {
	base     string // the infrastructure's public API URL, as shown in answers
	callBase string // where requests go: base, or the loopback API when the infrastructure is this instance
	token    string
}

// endpoint is where a request to the session goes.
func (s *peerSession) endpoint() string {
	if s.callBase != "" {
		return s.callBase
	}
	return s.base
}

// call performs one API call on the infrastructure.
func (s *peerSession) call(method, path string, payload any) (int, []byte, error) {
	return s.callWithTimeout(method, path, payload, peerCallTimeout)
}

func (s *peerSession) callWithTimeout(method, path string, payload any, timeout time.Duration) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, s.endpoint()+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, out, nil
}

func (s *peerSession) mustOK(method, path string, payload any) ([]byte, error) {
	status, body, err := s.call(method, path, payload)
	if err != nil {
		return nil, err
	}
	if status < 200 || status > 299 {
		return body, fmt.Errorf("%s %s answered HTTP %d: %s", method, path, status, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// Cloud18ClusterSpec is what an assistant asks for.
type Cloud18ClusterSpec = repmanmcp.Cloud18ClusterSpec

// plainClusterName lowercases and trims a requested cluster name and refuses one that is
// not a plain name: a cluster name is a directory, a config section and a DNS label.
func plainClusterName(name string) (string, error) {
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "" {
		return "", errors.New("cluster_name is required")
	}
	if strings.ContainsAny(name, " ./:") {
		return "", errors.New("cluster_name must be a plain name (letters, digits, dashes)")
	}
	return name, nil
}

func normalizeSpec(spec Cloud18ClusterSpec) (Cloud18ClusterSpec, error) {
	name, err := plainClusterName(spec.ClusterName)
	if err != nil {
		return spec, err
	}
	spec.ClusterName = name
	if spec.DBImage == "" {
		spec.DBImage = "mariadb:lts"
	}
	// only the flavors list-cloud18-cluster-options marks creatable are built (#1963)
	fl := releases.FlavorOfImage(spec.DBImage)
	for _, f := range cloud18Flavors {
		if f.name == fl && !f.creatable {
			return spec, fmt.Errorf("db_image %s: %s is %s (list-cloud18-cluster-options)", spec.DBImage, f.name, f.note)
		}
	}
	spec.Topology = strings.ToLower(strings.TrimSpace(spec.Topology))
	// multi-master needs a majority (quorum): an odd count, 3 by default, 5 or 7, which a partner
	// with 3 data centers spreads (1+1+1, 2+2+1, 3+2+2) so that losing one keeps a majority
	multiMaster := spec.Topology == config.TopoMultiMasterWsrep || spec.Topology == config.TopoMultiMasterGrouprep
	if spec.DBCount <= 0 {
		spec.DBCount = 2
		if multiMaster {
			spec.DBCount = cloud18MinMultiMasterDBCount
		}
	}
	switch {
	case multiMaster && (spec.DBCount < cloud18MinMultiMasterDBCount || spec.DBCount > cloud18MaxMultiMasterDBCount || spec.DBCount%2 == 0):
		return spec, fmt.Errorf("topology %s takes db_count 3, 5 or 7 (an odd count keeps a majority), got %d", spec.Topology, spec.DBCount)
	case !multiMaster && spec.DBCount > cloud18MaxDBCount:
		return spec, fmt.Errorf("db_count above %d is not a self-service size", cloud18MaxDBCount)
	}
	if spec.DBU < 0 || spec.DBU > cloud18MaxDBU {
		return spec, fmt.Errorf("dbu (per database node) must be between 1 and %d, 0 = the infrastructure's default", cloud18MaxDBU)
	}
	if spec.APU < 0 || spec.APU > cloud18MaxAPU {
		return spec, fmt.Errorf("apu must be between 1 and %d, 0 = the infrastructure's default", cloud18MaxAPU)
	}
	spec.Proxy = strings.ToLower(strings.TrimSpace(spec.Proxy))
	switch spec.Proxy {
	case "", "haproxy", "proxysql", "none":
	default:
		return spec, fmt.Errorf("proxy must be haproxy, proxysql or none, got %q", spec.Proxy)
	}
	if spec.Proxy == "" {
		spec.Proxy = "haproxy"
	}
	// PostgreSQL: members from the postgres app templates, WAL streaming by default,
	// active-passive alone; ProxySQL speaks the MySQL protocol only.
	if isPostgresSpec(spec) {
		if spec.Proxy == "proxysql" {
			return spec, errors.New("proxy proxysql speaks the MySQL protocol: use haproxy or none for PostgreSQL")
		}
		switch {
		case spec.DBCount == 1:
			spec.Topology = config.TopoActivePassive
		case spec.Topology == "":
			spec.Topology = config.TopoMasterSlavePgStream
		case spec.Topology != config.TopoMasterSlavePgStream && spec.Topology != config.TopoMasterSlavePgLog:
			return spec, fmt.Errorf("topology %q: PostgreSQL builds %s or %s", spec.Topology, config.TopoMasterSlavePgStream, config.TopoMasterSlavePgLog)
		}
	} else {
		// MariaDB, Percona, MySQL: one server is active-passive, on a failover volume
		// (#2004); more is a master and replicas; Galera is MariaDB's multi-master,
		// group replication MySQL's and Percona's
		flavor := releases.FlavorOfImage(spec.DBImage)
		switch {
		case spec.DBCount == 1 && (spec.Topology == "" || spec.Topology == config.TopoActivePassive):
			spec.Topology = config.TopoActivePassive
		case spec.Topology == config.TopoActivePassive:
			return spec, fmt.Errorf("topology %s is one server: db_count 1, got %d", config.TopoActivePassive, spec.DBCount)
		case spec.Topology == config.TopoMultiMasterWsrep && flavor != "mariadb":
			return spec, fmt.Errorf("topology %s (Galera) is built for MariaDB, not %s", config.TopoMultiMasterWsrep, flavor)
		case spec.Topology == config.TopoMultiMasterGrouprep && flavor != "mysql" && flavor != "percona":
			return spec, fmt.Errorf("topology %s (group replication) is built for MySQL and Percona, not %s", config.TopoMultiMasterGrouprep, flavor)
		case spec.Topology != "" && spec.Topology != config.TopoMasterSlave && !multiMaster:
			return spec, fmt.Errorf("topology %q: %s builds %s (a master and replicas), %s (db_count 1) or %s", spec.Topology, flavor, config.TopoMasterSlave, config.TopoActivePassive, multiMasterTopologyOf(flavor))
		}
	}
	switch {
	case spec.Proxy == "none":
		spec.ProxyCount = 0
	case spec.ProxyCount <= 0:
		spec.ProxyCount = 1
	case spec.ProxyCount > cloud18MaxProxyCount:
		return spec, fmt.Errorf("proxy_count above %d is not a self-service size", cloud18MaxProxyCount)
	}
	// phpMyAdmin is deployed by default; apps=none opts out.
	apps := []string{}
	optOut := false
	for _, a := range spec.Apps {
		a = strings.TrimSpace(a)
		if strings.EqualFold(a, "none") {
			optOut = true
			continue
		}
		if a != "" {
			apps = append(apps, a)
		}
	}
	if len(apps) == 0 && !optOut {
		// phpMyAdmin speaks MySQL only; Adminer administers PostgreSQL
		apps = []string{"phpmyadmin"}
		if isPostgresSpec(spec) {
			apps = []string{"adminer"}
		}
	}
	spec.Apps = apps
	// A requested APU is what applyRequestedPlan reserves, so the quote prices exactly that:
	// each app holds 1 APU, the proxies share the rest equally (whole units, at least 1 each).
	if spec.APU > 0 {
		if min := len(apps) + spec.ProxyCount; spec.APU < min {
			return spec, fmt.Errorf("apu %d cannot hold %d app(s) and %d proxy(ies): at least %d", spec.APU, len(apps), spec.ProxyCount, min)
		}
		spec.APU = appliedAPU(spec)
	}
	return spec, nil
}

// Self-service sizes: one source for the validation, the options and the tool texts.
const (
	cloud18MaxDBCount    = 5
	cloud18MaxDBU        = 64
	cloud18MaxAPU        = 256
	cloud18MaxProxyCount = 3
	// Galera and group replication: 3, 5 or 7 nodes, odd so that a majority always exists
	cloud18MinMultiMasterDBCount = 3
	cloud18MaxMultiMasterDBCount = 7
)

// multiMasterTopologyOf names the multi-master topology a flavor builds.
func multiMasterTopologyOf(flavor string) string {
	if flavor == "mariadb" {
		return config.TopoMultiMasterWsrep + " (Galera)"
	}
	return config.TopoMultiMasterGrouprep + " (group replication)"
}

// multiMasterDBTags are the configuration tags a multi-master topology needs on its
// database nodes: the infrastructure renders the Galera or group replication settings
// from them. semisync is dropped: it is master/replica replication.
func multiMasterDBTags(topology string) (add []string, drop []string) {
	switch topology {
	case config.TopoMultiMasterWsrep:
		return []string{"wsrep"}, []string{"semisync"}
	case config.TopoMultiMasterGrouprep:
		return []string{"grouprep"}, []string{"semisync"}
	}
	return nil, nil
}

// appliedAPU is the APU a request really reserves: 1 per app, plus prov-proxy-apu per proxy
// (the rest shared equally, rounded down, at least 1); without a proxy, the apps only.
func appliedAPU(spec Cloud18ClusterSpec) int {
	if spec.ProxyCount <= 0 {
		return len(spec.Apps)
	}
	return len(spec.Apps) + spec.ProxyCount*proxyAPUOf(spec)
}

// proxyAPUOf is the prov-proxy-apu of each proxy for a requested APU.
func proxyAPUOf(spec Cloud18ClusterSpec) int {
	per := (spec.APU - len(spec.Apps)) / spec.ProxyCount
	if per < 1 {
		per = 1
	}
	return per
}

// plannedHosts lists the services the tool will add, in order. Hosts are short
// names: the infrastructure appends its own service domain
// (.<cluster>.svc.<orchestrator cluster>) to every server, proxy and app.
func plannedHosts(spec Cloud18ClusterSpec) []map[string]string {
	out := []map[string]string{}
	port := "3306"
	if isPostgresSpec(spec) {
		port = "5432"
	}
	for i := 1; i <= spec.DBCount; i++ {
		h := map[string]string{"type": "database", "host": fmt.Sprintf("db%d", i), "port": port, "image": spec.DBImage}
		if isPostgresSpec(spec) {
			// PostgreSQL members are engine servers rendered from the app templates, the
			// way pg-stream / pg-logical were built: the first is the primary, the others
			// seed from it (WAL standby) or subscribe to it (logical peer)
			h["template"] = postgresMemberTemplate(spec, i)
			delete(h, "image")
		}
		out = append(out, h)
	}
	for i := 1; i <= spec.ProxyCount; i++ {
		out = append(out, map[string]string{"type": spec.Proxy, "host": fmt.Sprintf("%s%d", spec.Proxy, i), "port": port})
	}
	for i, app := range spec.Apps {
		short := app
		if k := strings.LastIndex(short, "/"); k >= 0 {
			short = short[k+1:]
		}
		out = append(out, map[string]string{"type": "app", "host": fmt.Sprintf("%s%d", short, i+1), "port": "80", "template": app})
	}
	return out
}

// plannedAppURLs renders, per planned app, the URL its template's primary route
// gives once provisioned: https://<app>.<cluster>.<subDomain>-<zone>.<domain>.cloud18.io/
// ("" when the infrastructure declares no identity).
func plannedAppURLs(spec Cloud18ClusterSpec, ss map[string]any) []map[string]string {
	domain, _ := ss["domain"].(string)
	sub, _ := ss["subDomain"].(string)
	zone, _ := ss["zone"].(string)
	out := []map[string]string{}
	for _, h := range plannedHosts(spec) {
		if h["type"] != "app" {
			continue
		}
		u := ""
		if domain != "" && sub != "" {
			u = "https://" + h["host"] + "." + spec.ClusterName + "." + sub + "-" + zone + "." + domain + ".cloud18.io/"
		}
		out = append(out, map[string]string{"name": h["host"], "template": h["template"], "url": u, "note": "answers once the app is provisioned (cloud18-get-cluster lists the apps with their url)"})
	}
	return out
}

// provisionTimeout bounds the infrastructure's synchronous provision call,
// which waits for the databases to come up and bootstraps replication.
const provisionTimeout = 20 * time.Minute

// Cloud18CreateCluster plans (confirm=false) or creates (confirm=true) a cluster
// on an infrastructure, as this instance's Cloud18 identity.
func (repman *ReplicationManager) Cloud18CreateCluster(p *repmanmcp.Principal, spec Cloud18ClusterSpec, confirm bool) (map[string]any, error) {
	spec, err := normalizeSpec(spec)
	if err != nil {
		return nil, err
	}
	// a setup whose latest regression test run did not pass is built with a warning (#2165)
	testedWarning := repman.cloud18TestedSetupWarning(spec)
	sess, _, err := repman.peerLoginAs(p, spec.Infrastructure)
	if err != nil {
		return nil, err
	}
	// Self-service status on the infrastructure, for this identity.
	statusBody, err := sess.mustOK(http.MethodGet, "/api/cloud18/self-service", nil)
	if err != nil {
		return nil, fmt.Errorf("the infrastructure does not expose self-service (older release?): %w", err)
	}
	var ss map[string]any
	_ = json.Unmarshal(statusBody, &ss)
	// The apps are resolved against the templates the infrastructure can deploy: a
	// name with no template is refused here, never silently turned into a docker image.
	templates := []string{}
	if raw, ok := ss["appTemplates"].([]any); ok {
		for _, t := range raw {
			if n, ok := t.(string); ok {
				templates = append(templates, n)
			}
		}
	}
	unresolved := []string{}
	for i, a := range spec.Apps {
		if t := ResolveAppTemplate(a, templates); t != "" {
			spec.Apps[i] = t
		} else {
			unresolved = append(unresolved, a)
		}
	}
	plan := map[string]any{
		"infrastructure": sess.base,
		"identity":       repman.Conf.Cloud18GitUser,
		"cluster":        spec.ClusterName,
		"services":       plannedHosts(spec),
		"apps":           plannedAppURLs(spec, ss),
		"selfService":    ss,
		"unitPlan":       "the infrastructure's default DBU / APU / BKU (no service plan)",
	}
	if testedWarning != "" {
		plan["testedSetupWarning"] = testedWarning
	}
	quote := cloud18QuoteOf(spec, ss)
	plan["quote"] = quote
	if spec.DBU > 0 || spec.APU > 0 {
		plan["unitPlan"] = "the requested plan, applied with change-plan-units (the infrastructure's ledger and plan-increase script decide)"
	}
	if len(unresolved) > 0 {
		plan["refused"] = fmt.Sprintf("app template not available on the infrastructure: %s (templates: %s)", strings.Join(unresolved, ", "), strings.Join(templates, ", "))
		if !confirm {
			return plan, nil
		}
		return plan, fmt.Errorf("%s", plan["refused"])
	}
	// The quote carries the infrastructure's verdict, its pool check re-taken for the
	// requested units (the infrastructure's own pool verdict is for its default cluster).
	if ok, _ := quote["canCreate"].(bool); !ok {
		plan["refused"] = quote["reason"]
		if !confirm {
			return plan, nil
		}
		return plan, fmt.Errorf("self-service refused by %s: %v", sess.base, quote["reason"])
	}
	// Templates for the apps must exist on the infrastructure; checked once the
	// cluster exists (the listing is per cluster), so only announced here.
	if !confirm {
		plan["next"] = "call again with confirm=true to create it; this is billable consumption on the infrastructure"
		return plan, nil
	}
	steps := []string{}
	fail := func(step string, err error) (map[string]any, error) {
		plan["steps"] = steps
		plan["failedStep"] = step
		return plan, err
	}
	// 1. Create the cluster (no plan: default units on the infrastructure).
	if _, err := sess.mustOK(http.MethodPost, "/api/clusters/actions/add/"+spec.ClusterName, map[string]string{"clusterName": spec.ClusterName}); err != nil {
		return fail("create cluster", err)
	}
	steps = append(steps, "cluster created")
	cpath := "/api/clusters/" + spec.ClusterName
	// 1b. The requested plan, through change-plan-units: the infrastructure's ledger and
	// plan-increase script authorise it, never a raw setting write.
	if note, err := applyRequestedPlan(sess, cpath, spec); err != nil {
		// never leave a cluster on a plan nobody asked for: the creation is undone
		if _, derr := sess.mustOK(http.MethodDelete, "/api/clusters/actions/delete/"+spec.ClusterName, nil); derr != nil {
			plan["leftover"] = fmt.Sprintf("cluster %s exists on the infrastructure's default plan: deleting it failed (%v)", spec.ClusterName, derr)
		} else {
			steps = append(steps, "cluster deleted: its plan was refused")
		}
		return fail("plan", err)
	} else if note != "" {
		steps = append(steps, note)
	}
	// 1c. Topology target: PostgreSQL members follow the cluster topology (stream,
	// logical, active-passive), set before they are added; an active-passive server is
	// provisioned on a failover volume (#2004); Galera and group replication turn on their
	// multi-master mode, and their nodes get the configuration tags of that replication.
	if isPostgresSpec(spec) || spec.Topology == config.TopoActivePassive || spec.Topology == config.TopoMultiMasterWsrep || spec.Topology == config.TopoMultiMasterGrouprep {
		if _, err := sess.mustOK(http.MethodGet, cpath+"/settings/actions/set/topology-target/"+spec.Topology, nil); err != nil {
			return fail("topology "+spec.Topology, err)
		}
		steps = append(steps, "topology "+spec.Topology)
	}
	add, drop := multiMasterDBTags(spec.Topology)
	for _, tag := range drop {
		if _, err := sess.mustOK(http.MethodGet, cpath+"/settings/actions/drop-tag/db/"+tag, nil); err != nil {
			return fail("drop db tag "+tag, err)
		}
		steps = append(steps, "db tag "+tag+" dropped")
	}
	for _, tag := range add {
		if _, err := sess.mustOK(http.MethodGet, cpath+"/settings/actions/add-tag/db/"+tag, nil); err != nil {
			return fail("add db tag "+tag, err)
		}
		steps = append(steps, "db tag "+tag)
	}
	// 2. Database image, best effort: the infrastructure may pin it (immutable
	// setting), in which case the cluster runs the infrastructure's image.
	// PostgreSQL members run their template's image.
	if isPostgresSpec(spec) {
		steps = append(steps, "database image from the postgres templates")
	} else if _, err := sess.mustOK(http.MethodGet, cpath+"/settings/actions/set/prov-db-image/"+url.PathEscape(spec.DBImage), nil); err != nil {
		plan["dbImageNote"] = fmt.Sprintf("the infrastructure kept its own database image (%v)", err)
		steps = append(steps, "database image left to the infrastructure")
	} else {
		steps = append(steps, "database image "+spec.DBImage)
	}
	// 3. Servers, proxy, apps.
	for _, h := range plannedHosts(spec) {
		var err error
		switch h["type"] {
		case "database":
			if h["template"] != "" {
				// an engine app registers itself as a server of the cluster
				_, err = sess.mustOK(http.MethodPost, cpath+"/actions/addserver/"+h["host"]+"/"+h["port"]+"/app", map[string]any{"template": h["template"]})
			} else {
				_, err = sess.mustOK(http.MethodGet, cpath+"/actions/addserver/"+h["host"]+"/"+h["port"], nil)
			}
		case "app":
			// the route takes a docker IMAGE in the path and the template in the body: sent in
			// the path, "phpmyadmin/phpmyadmin" became the image of a template-less app
			// (preprod 2026-10-07, #1907)
			_, err = sess.mustOK(http.MethodPost, cpath+"/actions/addserver/"+h["host"]+"/"+h["port"]+"/app", map[string]any{"template": h["template"]})
		default:
			_, err = sess.mustOK(http.MethodGet, cpath+"/actions/addserver/"+h["host"]+"/"+h["port"]+"/"+h["type"], nil)
		}
		if err != nil {
			return fail("add "+h["type"]+" "+h["host"], err)
		}
		steps = append(steps, "added "+h["type"]+" "+h["host"])
	}
	// 3b. HAProxy in front of PostgreSQL: writes on 5432, reads on 5433 (pg-stream).
	if isPostgresSpec(spec) && spec.Proxy == "haproxy" {
		for k, v := range map[string]string{"haproxy-write-port": "5432", "haproxy-read-port": "5433"} {
			if _, err := sess.mustOK(http.MethodGet, cpath+"/settings/actions/set/"+k+"/"+v, nil); err != nil {
				return fail(k, err)
			}
		}
		steps = append(steps, "haproxy write 5432 / read 5433")
	}
	// 4. Provision: databases and proxies through the cluster provision (the
	// infrastructure's call is synchronous: it waits for the databases and
	// bootstraps replication, minutes), then each app through its own route.
	// Runs in the background here, the outcome goes to the log.
	apps := []string{}
	for _, h := range plannedHosts(spec) {
		if h["type"] == "app" {
			apps = append(apps, h["host"])
		}
	}
	go func() {
		slow := *sess
		status, body, err := slow.callWithTimeout(http.MethodGet, cpath+"/services/actions/provision", nil, provisionTimeout)
		switch {
		case err != nil:
			repman.Logrus.Warnf("cloud18-create-cluster %s on %s: provision call failed: %v", spec.ClusterName, sess.base, err)
			return
		case status < 200 || status > 299:
			repman.Logrus.Warnf("cloud18-create-cluster %s on %s: provision answered HTTP %d: %s", spec.ClusterName, sess.base, status, strings.TrimSpace(string(body)))
			return
		default:
			repman.Logrus.Infof("cloud18-create-cluster %s on %s: databases and proxies provisioned", spec.ClusterName, sess.base)
		}
		// The app routes take the app id, not its name: resolve through the topology.
		ids := map[string]string{}
		if body, err := slow.mustOK(http.MethodGet, cpath+"/topology/apps", nil); err == nil {
			var list []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			if json.Unmarshal(body, &list) == nil {
				for _, a := range list {
					ids[a.Name] = a.ID
				}
			}
		}
		for _, app := range apps {
			id, ok := ids[app]
			if !ok {
				repman.Logrus.Warnf("cloud18-create-cluster %s on %s: app %s not found in the topology, not provisioned", spec.ClusterName, sess.base, app)
				continue
			}
			status, body, err := slow.callWithTimeout(http.MethodPost, cpath+"/apps/"+id+"/actions/provision", map[string]any{}, provisionTimeout)
			if err != nil || status < 200 || status > 299 {
				repman.Logrus.Warnf("cloud18-create-cluster %s on %s: app %s provision failed (HTTP %d, %v): %s", spec.ClusterName, sess.base, app, status, err, strings.TrimSpace(string(body)))
				continue
			}
			repman.Logrus.Infof("cloud18-create-cluster %s on %s: app %s provisioned", spec.ClusterName, sess.base, app)
		}
	}()
	steps = append(steps, "provisioning started")
	plan["steps"] = steps
	plan["next"] = "follow with get-cloud18-cluster; provisioning takes a few minutes"
	if topo, err := sess.mustOK(http.MethodGet, cpath+"/topology/servers", nil); err == nil {
		plan["servers"] = json.RawMessage(topo)
	}
	return plan, nil
}

// Cloud18CreateClusterToken mints, on the infrastructure and as this instance's
// Cloud18 identity (the sponsor), an API token scoped to one cluster there, so
// an assistant can be pointed at the infrastructure's own MCP endpoint for that
// cluster. The token is the sponsor's grants narrowed to what the form asks;
// it is returned once and never stored here.
func (repman *ReplicationManager) Cloud18CreateClusterToken(p *repmanmcp.Principal, infra, clusterName, label, grants string, expireDays int) (map[string]any, error) {
	clusterName = strings.TrimSpace(clusterName)
	if clusterName == "" {
		return nil, errors.New("cluster_name is required")
	}
	if strings.TrimSpace(label) == "" {
		label = "assistant-" + clusterName
	}
	sess, _, err := repman.peerLoginAs(p, infra)
	if err != nil {
		return nil, err
	}
	form := map[string]any{"label": label, "grants": strings.TrimSpace(grants), "clusters": []string{clusterName}, "expireDays": expireDays}
	body, err := sess.mustOK(http.MethodPost, "/api/tokens", form)
	if err != nil {
		return nil, fmt.Errorf("the infrastructure refused the token (the sponsor needs token-create there): %w", err)
	}
	var tok map[string]any
	if err := json.Unmarshal(body, &tok); err != nil || tok["token"] == nil {
		return nil, fmt.Errorf("the infrastructure returned no token: %s", strings.TrimSpace(string(body)))
	}
	return map[string]any{
		"infrastructure": sess.base,
		"cluster":        clusterName,
		"identity":       repman.Conf.Cloud18GitUser,
		"id":             tok["id"],
		"label":          tok["label"],
		"grants":         tok["grants"],
		"expiresAt":      tok["expiresAt"],
		"token":          tok["token"],
		"mcpUrl":         sess.base + "/api/mcp/sse",
		"mcpServerConfig": map[string]any{
			"type":    "sse",
			"url":     sess.base + "/api/mcp/sse",
			"headers": map[string]string{"Authorization": "Bearer " + fmt.Sprint(tok["token"])},
		},
		"note": "the token is shown once; add mcpServerConfig to the assistant's MCP servers under a name such as the infrastructure's host, then that server exposes the cluster's tools",
	}, nil
}

// peerIdentity is who an infrastructure is asked to act for.
type peerIdentity struct {
	user     string
	password string
	bearer   string // the caller's Cloud18 realm token (#2182), tried before the password
	mode     string // "caller" (the SSO user), "instance" (the registered identity), "refused"
	reason   string
	instance bool // the instance as itself (#2327): no password after a peer refused its token
}

// peerIdentityFor decides whose credentials reach an infrastructure, the same door as the
// dashboard's "Enter" on a peer (DynamicPeerHandler): a user logged in with the Cloud18
// (GitLab) account is themselves everywhere, so the infrastructure sees them and they
// sponsor what they create; a local admin without that identity acts as the instance's
// registered identity; anyone else (a local user, an API token: no Cloud18 identity to
// carry) is refused with the way in. A caller with a Cloud18 realm token (cloud18, #2182) is
// sent with it, the password (if the session has one) only for an infrastructure on an older
// release. Pure, for tests.
func peerIdentityFor(p *repmanmcp.Principal, decrypt func(string) string, cloud18 string, isAdmin bool, instanceUser, instancePassword string) peerIdentity {
	if p == nil {
		return peerIdentity{mode: "refused", reason: "unauthenticated"}
	}
	switch p.AuthMethod {
	case "oidc":
		pwd, _ := p.Auth.(string)
		if pwd != "" {
			pwd = decrypt(pwd)
		}
		if pwd == "" && cloud18 == "" {
			return peerIdentity{mode: "refused", reason: "your Cloud18 session carries no credential: log in again with your Cloud18 account"}
		}
		return peerIdentity{user: p.User, password: pwd, bearer: cloud18, mode: "caller"}
	case "token":
		return peerIdentity{mode: "refused", reason: "an API token carries no Cloud18 identity: log in with your Cloud18 (GitLab) account to act on an infrastructure"}
	}
	if isAdmin && instanceUser != "" {
		return peerIdentity{user: instanceUser, password: instancePassword, mode: "instance"}
	}
	return peerIdentity{mode: "refused", reason: "log in with your Cloud18 (GitLab) account to act on an infrastructure: a local user has no identity there"}
}

// peerSessionTTL bounds the reuse of a login on an infrastructure: one login per user and
// infrastructure per interval, not one per tool call.
const peerSessionTTL = 10 * time.Minute

type peerSessionEntry struct {
	sess *peerSession
	at   time.Time
}

// loopbackAPI is this instance's own API over the loopback: the plain-HTTP monitor port
// (http-port, 10001 by default), always served, whatever the TLS API port is bound to.
func (repman *ReplicationManager) loopbackAPI() string {
	port := strings.TrimSpace(repman.Conf.HttpPort)
	if port == "" {
		port = "10001"
	}
	return "http://127.0.0.1:" + port
}

// forgetPeerSession drops a cached login on an infrastructure (after a 401: password
// changed, session revoked), so the next call logs in again.
func (repman *ReplicationManager) forgetPeerSession(user, base string) {
	repman.peerSessionMu.Lock()
	defer repman.peerSessionMu.Unlock()
	delete(repman.peerSessions, user+"|"+base)
}

// peerLoginAs authenticates on the infrastructure as the principal (peerIdentityFor) and
// reuses the session within peerSessionTTL.
func (repman *ReplicationManager) peerLoginAs(p *repmanmcp.Principal, infra string) (*peerSession, string, error) {
	base := strings.TrimRight(strings.TrimSpace(infra), "/")
	self := strings.TrimRight(strings.TrimSpace(repman.Conf.APIPublicURL), "/")
	if base == "" || (self != "" && strings.EqualFold(base, self)) {
		// This instance, as the caller: the tool runs on the infrastructure's own MCP
		// (the assistant connected here with the caller's session or token) and its REST
		// is called over the loopback with that very credential, so every self-service
		// rule applies to the caller exactly as over REST.
		if p == nil || p.Bearer == "" {
			return nil, "", errors.New("no credential on this request to act as you on this instance")
		}
		return &peerSession{base: self, callBase: repman.loopbackAPI(), token: p.Bearer}, p.User, nil
	}
	// an infrastructure of a partner hidden on this instance (cloud18-hidden-partners) is not a choice here
	if repman.PeerManager == nil || !repman.PeerManager.HasPeerURL(base) || repman.PeerManager.IsHiddenURL(base) {
		return nil, "", fmt.Errorf("%s is not a known Cloud18 infrastructure: pick one from list-cloud18-infrastructures", base)
	}
	cloud18 := ""
	if p != nil && p.AuthMethod == "oidc" {
		cloud18 = repman.cloud18TokenFor(p.Cloud18Token, p.Cloud18Login)
	}
	id := peerIdentityFor(p, func(v string) string { return repman.Conf.GetDecryptedPassword("peer-login", v) }, cloud18,
		p != nil && repman.isAdminUser(p.User), repman.Conf.Cloud18GitUser,
		repman.instancePeerPassword())
	if id.mode == "refused" {
		return nil, "", errors.New(id.reason)
	}
	key := id.user + "|" + base
	repman.peerSessionMu.Lock()
	if e, ok := repman.peerSessions[key]; ok && time.Since(e.at) < peerSessionTTL {
		repman.peerSessionMu.Unlock()
		return e.sess, id.user, nil
	}
	repman.peerSessionMu.Unlock()
	loginURL, err := url.Parse(base + "/api/login")
	if err != nil {
		return nil, "", err
	}
	if id.mode == "instance" {
		// the instance's own realm token (#2327); the password only for a peer on an older
		// release, never when the realm refused the account
		var sendPassword bool
		id.bearer, sendPassword = repman.instancePeerLogin()
		id.instance = true
		if !sendPassword {
			id.password = ""
		}
		if id.bearer == "" && id.password == "" {
			return nil, "", fmt.Errorf("login on %s as %s not tried: no credential of this instance (Cloud18 refused its account, or it has no Cloud18 password: cloud18-gitlab-password)", base, id.user)
		}
	}
	status, body := repman.peerLoginAsIdentity(loginURL, id)
	if status != http.StatusOK {
		return nil, "", fmt.Errorf("login on %s as %s refused (HTTP %d): %s", base, id.user, status, strings.TrimSpace(string(body)))
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || resp.Token == "" {
		return nil, "", fmt.Errorf("login on %s returned no token", base)
	}
	sess := &peerSession{base: base, token: resp.Token}
	repman.peerSessionMu.Lock()
	if repman.peerSessions == nil {
		repman.peerSessions = map[string]peerSessionEntry{}
	}
	if len(repman.peerSessions) >= 1024 {
		repman.peerSessions = map[string]peerSessionEntry{}
	}
	repman.peerSessions[key] = peerSessionEntry{sess: sess, at: time.Now()}
	repman.peerSessionMu.Unlock()
	return sess, id.user, nil
}

// selfServiceStatusOf reads the caller's self-service status on the session's
// infrastructure (served there from its snapshot) and keeps the fields an assistant
// decides on.
func selfServiceStatusOf(sess *peerSession) (map[string]any, error) {
	ss, _, err := selfServiceStatusOfTimeout(sess, peerCallTimeout)
	return ss, err
}

// selfServiceStatusOfTimeout is selfServiceStatusOf with its own deadline, returning the
// HTTP status so a 401 can be told from the rest.
func selfServiceStatusOfTimeout(sess *peerSession, timeout time.Duration) (map[string]any, int, error) {
	status, body, err := sess.callWithTimeout(http.MethodGet, "/api/cloud18/self-service", nil, timeout)
	if err != nil {
		return nil, 0, err
	}
	if status < 200 || status > 299 {
		return nil, status, fmt.Errorf("the infrastructure does not expose self-service (older release?): GET /api/cloud18/self-service answered HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	var ss map[string]any
	if err := json.Unmarshal(body, &ss); err != nil {
		return nil, status, fmt.Errorf("self-service status of %s: %w", sess.base, err)
	}
	out := map[string]any{}
	for _, k := range []string{"enabled", "reason", "orchestrator", "maxClustersPerUser", "used", "remaining", "defaultDbu", "defaultApu", "defaultBku", "neededDbu", "neededApu", "pool", "poolOk", "poolNote", "borrowed", "appTemplates", "prices", "poolBlocked"} {
		if v, ok := ss[k]; ok {
			out[k] = v
		}
	}
	return out, status, nil
}

// accessStatusTimeout bounds the self-service status read of one infrastructure in
// Cloud18InfrastructuresAccess; accessParallel bounds how many infrastructures are asked
// at once: a few dead peers must not make the tool wait minutes.
const (
	accessStatusTimeout = 10 * time.Second
	accessParallel      = 4
)

// Cloud18InfrastructuresAccess logs the caller in, as themselves, on every infrastructure
// of the marketplace and returns one MCP server entry per infrastructure carrying that
// session, with the caller's self-service status there. No account and no token are
// written on the infrastructures: the session is the login the dashboard would get, it
// expires with api-token-timeout. An infrastructure that refuses the caller is listed
// with the reason. Infrastructures are asked accessParallel at a time; a cached session
// an infrastructure answers 401 to is dropped and the login done again, once.
func (repman *ReplicationManager) Cloud18InfrastructuresAccess(p *repmanmcp.Principal) ([]repmanmcp.Cloud18InfrastructureAccess, error) {
	list, err := repman.Cloud18Infrastructures()
	if err != nil {
		return nil, err
	}
	urls := make([]string, len(list))
	for i, infra := range list {
		urls[i] = infra.ApiPublicUrl
	}
	return repman.cloud18InfrastructuresAccessWithin(p, urls, accessAnswerTimeout), nil
}

// accessAnswerTimeout bounds how long a tool asking every infrastructure waits for them
// (Cloud18InfrastructuresAccess, Cloud18ClusterQuote). A login that gets no answer lasts
// 30 s, 60 s with the password fallback, then the status read 10 s: one infrastructure that
// is gone held the tool past the 30 s after which a proxy closes an idle MCP stream, and
// the answer of all the others was lost (#2386).
const accessAnswerTimeout = 5 * time.Second

// peerHealthTrust is how old a failed health poll of a peer may be and still keep it from
// being asked: the poll runs every few minutes for the peers it covers, so an older failure
// may describe a peer it no longer polls.
const peerHealthTrust = 10 * time.Minute

// peerHealthError is why the health poll found the peer not answering, "" when it answers
// or is not known to fail (PeerManager.HealthError).
func (repman *ReplicationManager) peerHealthError(url string) string {
	if repman.PeerManager == nil {
		return ""
	}
	return repman.PeerManager.HealthError(url, peerHealthTrust)
}

// cloud18InfrastructuresAccessWithin asks every infrastructure (cloud18InfrastructureAccessOne),
// accessParallel at a time, and returns once all answered or after within: an infrastructure
// that has not answered by then is listed with that reason. Its call goes on in the background
// under its own HTTP timeouts and ends there; a session it gets is cached for the next call.
func (repman *ReplicationManager) cloud18InfrastructuresAccessWithin(p *repmanmcp.Principal, urls []string, within time.Duration) []repmanmcp.Cloud18InfrastructureAccess {
	type answer struct {
		i int
		a repmanmcp.Cloud18InfrastructureAccess
	}
	// buffered for every infrastructure: a late answer never blocks its goroutine
	answers := make(chan answer, len(urls))
	sem := make(chan struct{}, accessParallel)
	for i, url := range urls {
		// a peer the health poll found not answering is not asked again: its entry is that
		// reason, at once (#2386)
		if reason := repman.peerHealthError(url); reason != "" {
			answers <- answer{i, repmanmcp.Cloud18InfrastructureAccess{ApiPublicUrl: url,
				Error: "the infrastructure does not answer this instance's health check: " + reason}}
			continue
		}
		go func(i int, url string) {
			sem <- struct{}{}
			defer func() { <-sem }()
			answers <- answer{i, repman.cloud18InfrastructureAccessOne(p, url)}
		}(i, url)
	}
	out := make([]repmanmcp.Cloud18InfrastructureAccess, len(urls))
	answered := make([]bool, len(urls))
	deadline := time.NewTimer(within)
	defer deadline.Stop()
wait:
	for n := 0; n < len(urls); n++ {
		select {
		case r := <-answers:
			out[r.i], answered[r.i] = r.a, true
		case <-deadline.C:
			break wait
		}
	}
	for i, url := range urls {
		if !answered[i] {
			out[i] = repmanmcp.Cloud18InfrastructureAccess{ApiPublicUrl: url,
				Error: fmt.Sprintf("the infrastructure did not answer within %s", within)}
		}
	}
	return out
}

// cloud18InfrastructureAccessOne is one infrastructure's entry of Cloud18InfrastructuresAccess.
func (repman *ReplicationManager) cloud18InfrastructureAccessOne(p *repmanmcp.Principal, url string) repmanmcp.Cloud18InfrastructureAccess {
	entry := repmanmcp.Cloud18InfrastructureAccess{ApiPublicUrl: url}
	sess, as, err := repman.peerLoginAs(p, url)
	if err != nil {
		entry.Error = err.Error()
		return entry
	}
	ss, status, err := selfServiceStatusOfTimeout(sess, accessStatusTimeout)
	if status == http.StatusUnauthorized {
		// a cached session the infrastructure no longer accepts: log in again, once
		repman.forgetPeerSession(as, sess.base)
		if sess, as, err = repman.peerLoginAs(p, url); err == nil {
			ss, _, err = selfServiceStatusOfTimeout(sess, accessStatusTimeout)
		}
	}
	if err != nil {
		entry.Error = err.Error()
		return entry
	}
	entry.Identity = as
	entry.MCPServerConfig = map[string]any{
		"type":    "sse",
		"url":     sess.base + "/api/mcp/sse",
		"headers": map[string]string{"Authorization": "Bearer " + sess.token},
		"note":    "your session on this infrastructure, as " + as + ": a secret like a token, it expires with the login; create your cluster there with cloud18-create-cluster, then mint a durable token with cloud18-create-cluster-token",
	}
	entry.SelfService = ss
	entry.DefaultRequest = defaultRequestOf(ss)
	return entry
}

// Cloud18GetCluster reads a cluster on an infrastructure: state, servers, proxies, apps.
func (repman *ReplicationManager) Cloud18GetCluster(p *repmanmcp.Principal, infra, clusterName string) (map[string]any, error) {
	clusterName = strings.TrimSpace(clusterName)
	if clusterName == "" {
		return nil, errors.New("cluster_name is required")
	}
	sess, _, err := repman.peerLoginAs(p, infra)
	if err != nil {
		return nil, err
	}
	cpath := "/api/clusters/" + clusterName
	out := map[string]any{"infrastructure": sess.base, "cluster": clusterName}
	if body, err := sess.mustOK(http.MethodGet, cpath, nil); err == nil {
		var cl map[string]any
		if json.Unmarshal(body, &cl) == nil {
			for _, k := range []string{"isProvisioned", "isDown", "isMasterDown", "isFailable", "isNeedDatabasesRestart", "isNeedProxiesRestart", "topology", "uptime"} {
				if v, ok := cl[k]; ok {
					out[k] = v
				}
			}
		}
	} else {
		return nil, err
	}
	for _, part := range []string{"servers", "proxies", "apps"} {
		if body, err := sess.mustOK(http.MethodGet, cpath+"/topology/"+part, nil); err == nil {
			out[part] = json.RawMessage(body)
		}
	}
	return out, nil
}

// ClusterPrice is the local cluster's rows of the running month statement (the MCP
// get-cluster-price tool; same answer as GET /api/clusters/{clusterName}/price).
func (repman *ReplicationManager) ClusterPrice(clusterName string) (map[string]any, error) {
	if repman.resourceManager == nil {
		return nil, errors.New("resource manager not ready")
	}
	cs, ok := repman.resourceManager.ClusterStatementOf(clusterName, time.Now())
	if !ok {
		return nil, fmt.Errorf("no statement yet for %s: the first monitoring tick has not pushed its usage", clusterName)
	}
	st, _ := repman.resourceManager.Statement("", time.Now())
	return map[string]any{"month": st.Month, "elapsedPct": st.ElapsedPct, "currency": st.Currency, "prices": st.Prices, "cluster": cs}, nil
}

// Cloud18GetClusterPrice reads a cluster's month statement on an infrastructure, as this
// instance's Cloud18 identity: what the infrastructure's resource manager integrated.
func (repman *ReplicationManager) Cloud18GetClusterPrice(p *repmanmcp.Principal, infra, clusterName string) (map[string]any, error) {
	clusterName = strings.TrimSpace(clusterName)
	if clusterName == "" {
		return nil, errors.New("cluster_name is required")
	}
	sess, _, err := repman.peerLoginAs(p, infra)
	if err != nil {
		return nil, err
	}
	body, err := sess.mustOK(http.MethodGet, "/api/clusters/"+clusterName+"/price", nil)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("price of %s on %s: %w", clusterName, sess.base, err)
	}
	out["infrastructure"] = sess.base
	return out, nil
}

// applyRequestedPlan moves the new cluster's reservations to the request (#1963): DBU per
// database node (prov-db-dbu) and the APU total shared by the proxies (prov-proxy-apu), each app
// keeping its own reservation (at least 1 APU, more when its template sizes it larger).
// Each move is a change-plan-units delta from the cluster's current value.
func applyRequestedPlan(sess *peerSession, cpath string, spec Cloud18ClusterSpec) (string, error) {
	if spec.DBU <= 0 && spec.APU <= 0 {
		return "", nil
	}
	body, err := sess.mustOK(http.MethodGet, cpath, nil)
	if err != nil {
		return "", err
	}
	var cl struct {
		Config struct {
			ProvDbDbu    int `json:"provDbDbu"`
			ProvProxyApu int `json:"provProxyApu"`
		} `json:"config"`
	}
	if err := json.Unmarshal(body, &cl); err != nil {
		return "", fmt.Errorf("cannot read the new cluster's plan: %w", err)
	}
	notes := []string{}
	move := func(unit string, cur, target int) error {
		if target <= 0 || target == cur {
			return nil
		}
		if _, err := sess.mustOK(http.MethodPost, fmt.Sprintf("%s/settings/actions/change-plan-units/%s/%d", cpath, unit, target-cur), nil); err != nil {
			return fmt.Errorf("plan %s %d -> %d refused: %w", unit, cur, target, err)
		}
		notes = append(notes, fmt.Sprintf("plan %s %d -> %d", unit, cur, target))
		return nil
	}
	if err := move("DBU", cl.Config.ProvDbDbu, spec.DBU); err != nil {
		return "", err
	}
	if spec.APU > 0 && spec.ProxyCount > 0 {
		// prov-proxy-apu is PER PROXY: the APU left once each app holds its 1-APU floor,
		// shared by the proxies (rounded down, at least 1 each)
		if err := move("APU", cl.Config.ProvProxyApu, proxyAPUOf(spec)); err != nil {
			return "", err
		}
	}
	return strings.Join(notes, ", "), nil
}

// isPostgresSpec: the request builds a PostgreSQL cluster.
func isPostgresSpec(spec Cloud18ClusterSpec) bool {
	return releases.FlavorOfImage(spec.DBImage) == "postgres"
}

// postgresMemberTemplate is the app template of the i-th PostgreSQL member (1-based).
func postgresMemberTemplate(spec Cloud18ClusterSpec, i int) string {
	switch {
	case i == 1:
		return "postgres/postgres"
	case spec.Topology == config.TopoMasterSlavePgLog:
		return "postgres/postgres-peer"
	default:
		return "postgres/postgres-standby"
	}
}

// instancePeerPassword is the instance's Cloud18 password a peer may get when it refuses the realm
// token (an older release): "" on an instance registered with project tokens, whose kept password
// goes to the realm only (config.Cloud18PasswordRealmOnly).
func (repman *ReplicationManager) instancePeerPassword() string {
	if repman.Conf.Cloud18PasswordRealmOnly() {
		return ""
	}
	return repman.Conf.GetDecryptedPassword("git-password", repman.Conf.Secrets.Get("cloud18-gitlab-password").Value)
}
