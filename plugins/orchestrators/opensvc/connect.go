// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	sharedlog "github.com/signal18/replication-manager/utils/s18log/shared"
	log "github.com/sirupsen/logrus"
)

// ConnSettings are the keys the agent client is built from, copied at each connection: the
// agent's address and logins, the p12 certificate, the API in use, and the values the collector
// API's templates read. Never the whole configuration.
type ConnSettings struct {
	// Host and Port are the agent's address (prov-orchestrator-url); User and Pass its admin
	// login (prov-admin-user).
	Host string
	Port string
	User string
	Pass string
	// UseCollectorAPI: the collector API (opensvc-use-collector-api), no certificate.
	UseCollectorAPI bool
	// P12Path is the cluster's client certificate (opensvc-p12-certificate), P12Secret its
	// password (opensvc-p12-secret, decrypted); PemDir where the om3 client writes its key and
	// certificate files.
	P12Path   string
	P12Secret string
	PemDir    string
	// EventTimeoutSecond is the wait on an agent event (prov-event-timeout).
	EventTimeoutSecond int
	// Verbose is the cluster's log level.
	Verbose int

	// The values the collector API's service templates read (prov-*).
	RplMgrUser                  string
	RplMgrPassword              string
	RplMgrCodeApp               string
	ProvAgents                  string
	ProvMem                     string
	ProvPwd                     string
	ProvIops                    string
	ProvCores                   string
	ProvTags                    string
	ProvDisk                    string
	ProvNetMask                 string
	ProvNetGateway              string
	ProvNetIface                string
	ProvNetCNI                  bool
	ProvMicroSrv                string
	ProvFSType                  string
	ProvFSPool                  string
	ProvFSMode                  string
	ProvFSPath                  string
	ProvDockerImg               string
	ProvProxAgents              string
	ProvProxDisk                string
	ProvProxNetMask             string
	ProvProxNetGateway          string
	ProvProxNetIface            string
	ProvProxMicroSrv            string
	ProvProxFSType              string
	ProvProxFSPool              string
	ProvProxFSMode              string
	ProvProxFSPath              string
	ProvProxDockerMaxscaleImg   string
	ProvProxDockerHaproxyImg    string
	ProvProxDockerProxysqlImg   string
	ProvProxDockerShardproxyImg string
	ProvProxTags                string
}

// ConnHooks are what the connection reads from and tells the cluster: its verbosity, its log, its
// message channel, the API version it detected, and a certificate that could not be loaded.
type ConnHooks struct {
	// Loggable is the cluster's verbosity of a module at a level; Logrus and MessageChan where the
	// client's own lines go.
	Loggable    func(module int, level string) bool
	Logrus      *log.Logger
	MessageChan chan sharedlog.Message
	// Log is the orchestrator module's logger.
	Log func(level string, format string, args ...interface{})
	// Cert is the cluster's certificate state, shared by every connection of the cluster.
	Cert *CertState
	// CertFailed opens the state of a certificate that could not be loaded (WARN0099).
	CertFailed func(loadErr error)
	// Version is the API version detected before ("v3", "v2", "" not yet); ShouldProbe says
	// whether to probe it now (throttled); SetVersion records the probe's answer.
	Version     func() string
	ShouldProbe func(interval time.Duration) bool
	SetVersion  func(v string)
}

// Connect builds the agent client: its settings, the certificate (unless the collector API is in
// use), and the API version, the one detected before, else probed (at most every 30 s).
func Connect(s ConnSettings, h ConnHooks) opensvc.Collector {
	var svc opensvc.Collector
	svc.Loggable = h.Loggable
	svc.PemDir = s.PemDir
	svc.Logrus = h.Logrus
	svc.UseCollectorAPI = s.UseCollectorAPI
	if !s.UseCollectorAPI {
		svc.CertsDERSecret = s.P12Secret
		err := svc.LoadCert(s.P12Path)
		h.Cert.record(svc.CertsDER, svc.CertsDERSecret, err, s.P12Path, h)
	}
	svc.Host, svc.Port = s.Host, s.Port
	svc.User, svc.Pass = s.User, s.Pass
	svc.RplMgrUser, svc.RplMgrPassword = s.RplMgrUser, s.RplMgrPassword
	svc.RplMgrCodeApp = s.RplMgrCodeApp
	svc.ProvAgents = s.ProvAgents
	svc.ProvMem = s.ProvMem
	svc.ProvPwd = s.ProvPwd
	svc.ProvIops = s.ProvIops
	svc.ProvCores = s.ProvCores
	svc.ProvTags = s.ProvTags
	svc.ProvDisk = s.ProvDisk
	svc.ProvNetMask = s.ProvNetMask
	svc.ProvNetGateway = s.ProvNetGateway
	svc.ProvNetIface = s.ProvNetIface
	svc.ProvMicroSrv = s.ProvMicroSrv
	svc.ProvFSType = s.ProvFSType
	svc.ProvFSPool = s.ProvFSPool
	svc.ProvFSMode = s.ProvFSMode
	svc.ProvFSPath = s.ProvFSPath
	svc.ProvDockerImg = s.ProvDockerImg
	svc.ProvProxAgents = s.ProvProxAgents
	svc.ProvProxDisk = s.ProvProxDisk
	svc.ProvProxNetMask = s.ProvProxNetMask
	svc.ProvProxNetGateway = s.ProvProxNetGateway
	svc.ProvProxNetIface = s.ProvProxNetIface
	svc.ProvProxMicroSrv = s.ProvProxMicroSrv
	svc.ProvProxFSType = s.ProvProxFSType
	svc.ProvProxFSPool = s.ProvProxFSPool
	svc.ProvProxFSMode = s.ProvProxFSMode
	svc.ProvProxFSPath = s.ProvProxFSPath
	svc.ProvProxDockerMaxscaleImg = s.ProvProxDockerMaxscaleImg
	svc.ProvProxDockerHaproxyImg = s.ProvProxDockerHaproxyImg
	svc.ProvProxDockerProxysqlImg = s.ProvProxDockerProxysqlImg
	svc.ProvProxDockerShardproxyImg = s.ProvProxDockerShardproxyImg
	svc.ProvNetCNI = s.ProvNetCNI
	svc.ProvProxTags = s.ProvProxTags
	svc.Verbose = s.Verbose
	svc.ContextTimeoutSecond = 10
	svc.EventTimeoutSecond = s.EventTimeoutSecond
	svc.MessageChan = h.MessageChan

	if !s.UseCollectorAPI {
		switch h.Version() {
		case "v3":
			// Set collector to v3 if already detected.
			svc.SetV3()
		case "v2":
			// v2 already selected, do not probe again.
		default:
			// Try to detect v3, throttled to avoid probing every call.
			if h.ShouldProbe(30 * time.Second) {
				err := svc.GetAuthInfoV3()
				if err != nil {
					h.Log(config.LvlDbg, "Can not connect to OpenSVC v3 API, using v2 API: %s ", err)
				}

				if svc.IsV3() {
					h.SetVersion("v3")
					h.Log(config.LvlDbg, "OpenSVC API version selected: v3")
				} else {
					h.SetVersion("v2")
					h.Log(config.LvlDbg, "OpenSVC API version selected: v2")
				}
			}
		}
	}

	return svc
}

// CertState is the cluster's view of its OpenSVC client certificate, shared by every connection
// (API handlers, jobs, the monitor tick, the secret worker) under one mutex. It replaces a bare
// bool that those goroutines read and wrote unlocked.
//
// It also tracks the p12 fingerprint: om3 caches one HTTP client per certificate for the life of
// the process and never evicts it, so when the fingerprint changes (a rotated p12 or password)
// the cache is purged and the old client and its connections are released (F4).
type CertState struct {
	mu          sync.Mutex
	failed      bool
	fingerprint string
}

// PurgeClients drops om3's cached agent clients; a variable so a test can count the purges
// without emptying the process-wide cache.
var PurgeClients = opensvc.PurgeV3Clients

// Observe records one load under the mutex and reports whether it is the first failure after a
// success (or at start) and whether a successful load carries a new fingerprint. The first
// successful load sets the fingerprint without counting as a rotation.
func (c *CertState) Observe(p12 []byte, password string, loadErr error) (firstFailure, rotated bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if loadErr != nil {
		firstFailure = !c.failed
		c.failed = true
		return firstFailure, false
	}
	c.failed = false
	fp := opensvc.P12Fingerprint(p12, password)
	rotated = c.fingerprint != "" && c.fingerprint != fp
	c.fingerprint = fp
	return false, rotated
}

// Failed reports whether the last p12 load failed.
func (c *CertState) Failed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed
}

// record records the result of one p12 load. On a failure it opens WARN0099 (CertFailed) and logs
// at ERR only on the OK->failed transition (a missing p12 on a hot loop once produced ~8K Slack
// messages a day, 2026-09); the state carries the persistent condition. On a success whose
// fingerprint differs from the last loaded one, it purges om3's client cache. The purge and the
// logs run after the mutex is released.
func (c *CertState) record(p12 []byte, password string, loadErr error, path string, h ConnHooks) {
	firstFailure, rotated := c.Observe(p12, password, loadErr)

	if loadErr != nil {
		h.CertFailed(loadErr)
		level := config.LvlDbg
		if firstFailure {
			level = config.LvlErr
		}
		h.Log(level, "Cannot load OpenSVC cluster certificate %s ", loadErr)
		return
	}
	if rotated {
		PurgeClients()
		h.Log(config.LvlInfo, "OpenSVC cluster certificate %s changed, cached agent clients purged", path)
		return
	}
	h.Log(config.LvlDbg, "Load OpenSVC cluster certificate %s ", path)
}
