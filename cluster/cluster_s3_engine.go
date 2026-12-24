// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"net"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/version"
)

// The placeholders of the collector's db_cnf_engine_s3 file (db tag s3), filled from the S3
// provider named by prov-db-s3-provider. Each connection line of the template is written
// "#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_...=<value>": S3EngineEnvBackend is a line break when
// a backend is set (the "#" becomes an empty comment line, the setting a line of its own) and
// empty otherwise, so with no backend, and with a replication-manager that does not know the
// placeholder (it renders it empty), the line stays commented and MariaDB starts as before
// (see doc/implementation/cluster/S3_ENGINE_BACKEND.md).
const (
	S3EngineEnvBackend   = "%%ENV:SVC_CONF_ENV_S3_BACKEND%%"
	S3EngineEnvHostName  = "%%ENV:SVC_CONF_ENV_S3_HOST_NAME%%"
	S3EngineEnvPort      = "%%ENV:SVC_CONF_ENV_S3_PORT%%"
	S3EngineEnvUseHTTP   = "%%ENV:SVC_CONF_ENV_S3_USE_HTTP%%"
	S3EngineEnvBucket    = "%%ENV:SVC_CONF_ENV_S3_BUCKET%%"
	S3EngineEnvRegion    = "%%ENV:SVC_CONF_ENV_S3_REGION%%"
	S3EngineEnvAccessKey = "%%ENV:SVC_CONF_ENV_S3_ACCESS_KEY%%"
	S3EngineEnvSecretKey = "%%ENV:SVC_CONF_ENV_S3_SECRET_KEY%%"
	// S3EngineEnvPathStyle uncomments "loose_s3_protocol_version=Path" (the template line is
	// "#%%ENV:SVC_CONF_ENV_S3_PATH_STYLE%%loose_s3_protocol_version=Path"): a line break when the
	// backend needs path-style URLs and the server knows the value, empty otherwise.
	S3EngineEnvPathStyle = "%%ENV:SVC_CONF_ENV_S3_PATH_STYLE%%"
)

// s3PathStyleMariaDB lists the first release of each MariaDB series whose s3_protocol_version
// accepts "Path" (MDEV-32884). Before it the variable has no "Path" value (and was ignored), so
// the line stays commented there. Every series from 11.4 on has it.
var s3PathStyleMariaDB = []string{"10.6.17", "10.11.7", "11.0.5", "11.1.4", "11.2.3", "11.3.2"}

// s3PathStyleSupported says whether the server's s3_protocol_version accepts "Path": MariaDB only
// (MySQL, Percona and PostgreSQL have no S3 engine), from the releases above. Unknown version
// (not yet monitored): false, the line stays commented until the next config render.
func s3PathStyleSupported(v *version.Version) bool {
	if v == nil || !v.IsMariaDB() {
		return false
	}
	return v.GreaterEqualReleaseList(s3PathStyleMariaDB...) || v.GreaterEqual("11.4")
}

// configVersion is the version a server's rendered configuration is written for (the S3 engine
// lines, the optimizer_switch flags its release refuses): the monitored version, or,
// while the server has never answered (a first provision, a start after a replication-manager
// restart with the server down: the config is rendered before the server runs), the version of
// the MariaDB image it is deployed from (mariadb:12.3.4, a tag without a version such as latest
// meaning a current MariaDB). nil when neither says.
func (server *ServerMonitor) configVersion() *version.Version {
	if server.hasMonitoredVersion() {
		return server.DBVersion
	}
	return mariaDBImageVersion(server.deployImage())
}

// hasMonitoredVersion: the server answered with its version (the placeholder's major is 0).
func (server *ServerMonitor) hasMonitoredVersion() bool {
	return server.DBVersion != nil && server.DBVersion.Major > 0
}

// configVersionGuessed says whether configVersion is a guess: the server never answered and its
// image tag names no version (latest). The release-series filter does not judge by a guess
// (#2696, srv_cnf_series.go).
func (server *ServerMonitor) configVersionGuessed() bool {
	if server.hasMonitoredVersion() {
		return false
	}
	_, guessed := mariaDBImageTagVersion(server.deployImage())
	return guessed
}

// mariaDBImageVersion reads a MariaDB version from an image reference: the repository must name
// MariaDB; a numeric tag (12.3.4, 11.8, 10.11.7-ubi) gives that version, a tag without a number
// (latest, lts, none) a current MariaDB. nil for any other image.
func mariaDBImageVersion(image string) *version.Version {
	v, _ := mariaDBImageTagVersion(image)
	return v
}

// mariaDBImageTagVersion is mariaDBImageVersion, and whether the version is a guess: a MariaDB
// image whose tag names no version (latest, lts, none) gives a current MariaDB, guessed.
func mariaDBImageTagVersion(image string) (*version.Version, bool) {
	ref := strings.ToLower(strings.TrimSpace(image))
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	repo, tag := ref, ""
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		repo, tag = ref[:i], ref[i+1:]
	}
	if !strings.Contains(repo, "mariadb") {
		return nil, false
	}
	if tag == "" || tag[0] < '0' || tag[0] > '9' {
		v, _ := version.NewVersionFromString("MariaDB", "99.0.0")
		return v, true
	}
	v, _ := version.NewVersionFromString("MariaDB", tag)
	if v.Major == 0 {
		return nil, false
	}
	return v, false
}

// s3HostIsAWS says whether an S3 host is Amazon's (s3.amazonaws.com, s3.<region>.amazonaws.com,
// the .cn partition): there MariaDB's default addressing (Auto) applies. Any other S3 (MinIO,
// the Cloud18 storage, OVH, an app provider) is reached with path-style URLs: virtual-host style
// would ask DNS and the certificate for <bucket>.<host>, which they do not serve.
func s3HostIsAWS(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	for _, d := range []string{"amazonaws.com", "amazonaws.com.cn"} {
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}

// s3EngineBackend is what engine_s3.cnf says of the S3 backend. Its keys are in clear: it
// exists only to fill the cnf; a JSON leaves them out and String hides them if it is ever
// printed (F10).
type s3EngineBackend struct {
	Set                             bool
	HostName, Port, UseHTTP, Bucket string
	Region                          string
	// PathStyle: the backend needs path-style URLs (any S3 that is not Amazon's)
	PathStyle bool
	AccessKey string `json:"-"`
	SecretKey string `json:"-"`
	Problem   string
}

// String never prints the keys (F10).
func (b s3EngineBackend) String() string {
	if !b.Set {
		return "no S3 engine backend: " + b.Problem
	}
	return fmt.Sprintf("S3 engine backend %s:%s bucket %s (http %s, region %q, path-style %t, keys %t)",
		b.HostName, b.Port, b.Bucket, b.UseHTTP, b.Region, b.PathStyle, b.AccessKey != "")
}

// env is the backend as the placeholders of engine_s3.cnf for a server of version v: the lines
// left commented and their values empty when no backend is set. The path-style line is
// uncommented when the backend needs it and v accepts it.
func (b s3EngineBackend) env(v *version.Version) map[string]string {
	if !b.Set {
		return map[string]string{S3EngineEnvBackend: "", S3EngineEnvHostName: "", S3EngineEnvPort: "",
			S3EngineEnvUseHTTP: "", S3EngineEnvBucket: "", S3EngineEnvRegion: "", S3EngineEnvAccessKey: "", S3EngineEnvSecretKey: "",
			S3EngineEnvPathStyle: ""}
	}
	pathStyle := ""
	if b.PathStyle && s3PathStyleSupported(v) {
		pathStyle = "\n"
	}
	return map[string]string{S3EngineEnvBackend: "\n", S3EngineEnvHostName: b.HostName, S3EngineEnvPort: b.Port,
		S3EngineEnvUseHTTP: b.UseHTTP, S3EngineEnvBucket: b.Bucket, S3EngineEnvRegion: b.Region,
		S3EngineEnvAccessKey: b.AccessKey, S3EngineEnvSecretKey: b.SecretKey, S3EngineEnvPathStyle: pathStyle}
}

// s3EngineEndpoint splits an S3 endpoint into MariaDB's s3_host_name, s3_port and s3_use_http:
// "http://h:9000" gives h, 9000, ON; "https://h" gives h, 0 (the default port), OFF; without a
// scheme, plainHTTP decides (an app's host:port is plain http, as its S3 mounts use it).
func s3EngineEndpoint(endpoint string, plainHTTP bool) (host, port, useHTTP string) {
	e := strings.TrimSpace(endpoint)
	if i := strings.Index(e, "://"); i >= 0 {
		plainHTTP = strings.EqualFold(e[:i], "http")
		e = e[i+3:]
	}
	if i := strings.IndexAny(e, "/?#"); i >= 0 {
		e = e[:i]
	}
	host, port = e, "0"
	if h, p, err := net.SplitHostPort(e); err == nil {
		host, port = h, p
	}
	useHTTP = "OFF"
	if plainHTTP {
		useHTTP = "ON"
	}
	return host, port, useHTTP
}

// S3EngineBackend resolves prov-db-s3-provider into the backend of engine_s3.cnf. A custom
// provider gives its endpoint, region, bucket and keys; an app provider (a sibling S3 app of
// the cluster) gives its host:port in plain http, its bucket, and no keys (an app provider
// carries none). Not set when the setting is empty, the provider is missing, has no bucket, is
// reached with the Cloud18 SSO (short-lived keys cannot live in a cnf read at start), or a value
// would break the cnf line (a line break): Problem says which, without any key.
//
// It takes no cluster lock: it runs inside the config rendering (GetEnv), whose callers may hold
// it. An app provider's ProviderApp is its host:port, the address its S3 mounts resolve.
func (cluster *Cluster) S3EngineBackend() s3EngineBackend {
	name := cluster.Conf.ProvDbS3Provider
	if name == "" {
		return s3EngineBackend{Problem: "prov-db-s3-provider is empty"}
	}
	p := findProviderByName(cluster.GetS3ProvidersSnapshot(), name)
	if p == nil {
		return s3EngineBackend{Problem: fmt.Sprintf("no S3 provider %q", name)}
	}
	return s3EngineBackendOf(*p)
}

// s3EngineBackendOf is S3EngineBackend for one provider.
func s3EngineBackendOf(p config.S3Provider) s3EngineBackend {
	if p.Cloud18SSO {
		return s3EngineBackend{Problem: fmt.Sprintf("S3 provider %q is reached with the Cloud18 SSO: its keys are short-lived, the S3 engine reads its keys at start", p.Name)}
	}
	if strings.TrimSpace(p.Bucket) == "" {
		return s3EngineBackend{Problem: fmt.Sprintf("S3 provider %q has no bucket", p.Name)}
	}
	b := s3EngineBackend{Set: true, Bucket: p.Bucket}
	switch p.ProviderSource {
	case config.S3ProviderSourceApp:
		b.HostName, b.Port, b.UseHTTP = s3EngineEndpoint(p.ProviderApp, true)
		b.Region = p.Region
	default:
		b.HostName, b.Port, b.UseHTTP = s3EngineEndpoint(p.Endpoint, false)
		b.Region, b.AccessKey, b.SecretKey = p.Region, p.AccessKey, p.SecretKey
	}
	if b.HostName == "" {
		return s3EngineBackend{Problem: fmt.Sprintf("S3 provider %q has no host", p.Name)}
	}
	b.PathStyle = !s3HostIsAWS(b.HostName)
	for _, v := range []string{b.HostName, b.Port, b.Bucket, b.Region, b.AccessKey, b.SecretKey} {
		if strings.ContainsAny(v, "\r\n") {
			return s3EngineBackend{Problem: fmt.Sprintf("S3 provider %q has a value with a line break", p.Name)}
		}
	}
	return b
}

// s3EngineProviderUsable says why provider p cannot back the S3 engine, nil when it can.
func s3EngineProviderUsable(p config.S3Provider) error {
	if b := s3EngineBackendOf(p); !b.Set {
		return fmt.Errorf("%s", b.Problem)
	}
	return nil
}

// SetProvDbS3Provider sets the S3 provider of the database S3 engine (prov-db-s3-provider),
// "" for none. A change asks for a config refresh and a restart of the databases.
func (cluster *Cluster) SetProvDbS3Provider(value string) error {
	value = strings.TrimSpace(value)
	if value != "" {
		p := findProviderByName(cluster.GetS3ProvidersSnapshot(), value)
		if p == nil {
			return fmt.Errorf("no S3 provider %q", value)
		}
		if err := s3EngineProviderUsable(*p); err != nil {
			return err
		}
	}
	if value == cluster.Conf.ProvDbS3Provider {
		return nil
	}
	cluster.Conf.ProvDbS3Provider = value
	cluster.s3EngineBackendChanged("prov-db-s3-provider changed")
	return nil
}

// s3EngineProviderChanged is told of a change of the S3 provider name (updated or removed):
// when it is the S3 engine's, the databases need their config and a restart.
func (cluster *Cluster) s3EngineProviderChanged(name string) {
	if name != "" && name == cluster.Conf.ProvDbS3Provider {
		cluster.s3EngineBackendChanged(fmt.Sprintf("S3 provider %q of the S3 engine changed", name))
	}
}

// s3EngineBackendChanged: the S3 variables are read at start only. With the s3 db tag on, every
// database gets the config cookies (new config to deploy, variables to refresh) and the restart
// cookie (the "restart needed" state): nothing is restarted here.
func (cluster *Cluster) s3EngineBackendChanged(why string) {
	if cluster.Configurator.HaveTag(configurator.TypeDB, "s3") {
		cluster.SetConfigChangeCookie()
		cluster.SetDBRestartCookie()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"%s: the databases need a restart to read the S3 engine backend", why)
	}
}

// S3ProviderNames lists the names of the cluster's S3 providers.
func (cluster *Cluster) S3ProviderNames() []string {
	names := []string{}
	for _, p := range cluster.GetS3ProvidersSnapshot() {
		names = append(names, p.Name)
	}
	return names
}

// S3EngineProvider returns the provider name of the cluster's library that can back the S3 engine
// (a create-child's s3Provider), or why not: unknown (with the names there), no bucket, Cloud18 SSO.
func (cluster *Cluster) S3EngineProvider(name string) (config.S3Provider, error) {
	p := findProviderByName(cluster.GetS3ProvidersSnapshot(), name)
	if p == nil {
		return config.S3Provider{}, fmt.Errorf("no S3 provider %q on %s (its S3 providers: %s)", name, cluster.Name, strings.Join(cluster.S3ProviderNames(), ", "))
	}
	if err := s3EngineProviderUsable(*p); err != nil {
		return config.S3Provider{}, err
	}
	return *p, nil
}

// UseS3EngineProviderOf gives a new cluster (no server provisioned yet) the S3 engine backend
// of a provider of another cluster (a child, its parent's): the provider copied into its library
// by the save path of every provider (keys encrypted at rest, never through a JSON), the s3 db tag
// added and prov-db-s3-provider set to it. A provider of that name already there is replaced.
func (cluster *Cluster) UseS3EngineProviderOf(from *Cluster, name string) error {
	p, err := from.S3EngineProvider(name)
	if err != nil {
		return err
	}
	if err := cluster.WithS3ProviderCRUDLock(func() error {
		if findProviderByName(cluster.GetS3ProvidersSnapshot(), p.Name) != nil {
			if err := cluster.UpdateS3Provider(p); err != nil {
				return err
			}
		} else if err := cluster.AddS3Provider(p); err != nil {
			return err
		}
		return cluster.SaveS3Providers()
	}); err != nil {
		return fmt.Errorf("copy of the S3 provider %q: %w", name, err)
	}
	cluster.AddDBTagConfig("s3")
	return cluster.SetProvDbS3Provider(p.Name)
}
