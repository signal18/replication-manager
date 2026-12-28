// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//
//	Stephane Varoqui  <svaroqui@gmail.com>
//
// This source code is licensed under the GNU General Public License, version 3.
package opensvc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/md5"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/opensvc/om3/v3/util/httpclientcache"
	"github.com/signal18/replication-manager/config"
	sharedlog "github.com/signal18/replication-manager/utils/s18log/shared"
	log "github.com/sirupsen/logrus"
	pkcs12 "software.sslmate.com/src/go-pkcs12"
	//"golang.org/x/crypto/pkcs12"
)

type Addr struct {
	Addr          string `json:"addr"`
	Addr_type     string `json:"addr_type"`
	Mask          string `json:"mask"`
	Net_broadcast string `json:"net_broadcast"`
	Net_gateway   string `json:"net_gateway"`
	Net_name      string `json:"net_name"`
	Net_network   string `json:"net_network"`
	Net_intf      string `json:"intf"`
}

type Group struct {
	Id int `json:"id"`
}

type Action struct {
	Id     int    `json:"id"`
	Status string `json:"status"`
	Stderr string `json:"stderr"`
}

type Ruleset struct {
	Id int `json:"id"`
}

type RulesetVariable struct {
	Id int `json:"id"`
}

type Host struct {
	Id        int64  `json:"id"`
	Node_id   string `json:"node_id"`
	Node_name string `json:"nodename"`
	Cpu_cores int64  `json:"cpu_cores"`
	// Cpu_threads is the node's logical CPU count; above Cpu_cores the node runs SMT
	// (hyperthreading). 0 when the agent does not report it.
	Cpu_threads int64  `json:"cpu_threads"`
	Cpu_freq    int64  `json:"cpu_freq"`
	Mem_bytes   int64  `json:"mem_bytes"`
	Os_kernel   string `json:"os_kernel"`
	Os_name     string `json:"os_name"`
	Ips         []Addr
	Svc         []Service
}
type Service struct {
	Id         int    `json:"id"`
	Svc_name   string `json:"svcname"`
	Svc_status string `json:"svc_status"`
	Updated    string `json:"updated"`
	Svc_id     string `json:"svc_id"`
}

type Tag struct {
	Tag_name string `json:"tag_name"`
	Tag_id   string `json:"tag_id"`
}

type HostList []*Host

type Collector struct {
	// Loggable says whether a line of module at level is printed (the cluster's verbosity); nil
	// prints nothing. The client takes no configuration: only this predicate of it.
	Loggable                    func(module int, level string) bool
	PemDir                      string // the om3 client's key and certificate files (GeneratePemFromP12)
	Logrus                      *log.Logger
	Host                        string
	Port                        string
	User                        string
	Pass                        string
	UseCollectorAPI             bool
	ClusterApiVersion           string
	CertsDER                    []byte
	CertsDERSecret              string
	RplMgrUser                  string
	RplMgrPassword              string
	RplMgrCodeApp               string
	ProvAgents                  string
	ProvMem                     string
	ProvIops                    string
	ProvTags                    string
	ProvDisk                    string
	ProvPwd                     string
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
	ProvAppAgents               string
	ProvAppDisk                 string
	ProvAppNetMask              string
	ProvAppNetGateway           string
	ProvAppNetIface             string
	ProvAppMicroSrv             string
	ProvAppFSType               string
	ProvAppFSPool               string
	ProvAppFSMode               string
	ProvAppFSPath               string
	ProvAppDockerImg            string
	ProvAppTags                 string
	ProvProxTags                string
	ProvCores                   string
	Verbose                     int
	ContextTimeoutSecond        int
	EventTimeoutSecond          int
	MessageChan                 chan sharedlog.Message
}

// isLoggable returns false without a Loggable predicate, as a Collector instantiated without a
// configuration (in tests or arbitration) printed nothing.
func (c *Collector) isLoggable(module int, level string) bool {
	return c.Loggable != nil && c.Loggable(module, level)
}

func (c *Collector) logToCluster(module int, level, text string) {
	if c.MessageChan == nil {
		return
	}

	msg := sharedlog.Message{
		Group:     "none",
		Level:     level,
		Timestamp: time.Now().Format("2006/01/02 15:04:05"),
		Text:      text,
		Module:    module,
	}

	select {
	case c.MessageChan <- msg:
	default:
		// Drop when channel is full to avoid blocking OpenSVC workers.
	}
}

func (c *Collector) LogModulePrintf(module int, level string, format string, args ...interface{}) {
	if !c.isLoggable(module, level) {
		return
	}

	text := fmt.Sprintf(format, args...)

	if c.Logrus != nil {
		entry := c.Logrus.WithField("FROM", "OpenSVC")
		switch level {
		case config.LvlErr:
			entry.Errorln(text)
		case config.LvlWarn:
			entry.Warnln(text)
		case config.LvlInfo:
			entry.Infoln(text)
		default:
			entry.Debugln(text)
		}
	}

	c.logToCluster(module, level, text)
}

//Imput template URI [system|docker].[zfs|xfs|ext4|btrfs].[none|zpool|lvm].[loopback|physical].[path-to-file|/dev/xx]

var (
	ErrFailedToDecryptKey       = errors.New("failed to decrypt private key")
	ErrFailedToParsePrivateKey  = errors.New("failed to parse private key")
	ErrFailedToParseCertificate = errors.New("failed to parse certificate PEM data")
	ErrNoPrivateKey             = errors.New("no private key")
	ErrNoCertificate            = errors.New("no certificate")
)

func (collector *Collector) LoadCert(certsFile string) error {
	var err error
	collector.CertsDER, err = os.ReadFile(certsFile)
	if err != nil {
		return err
	}

	return nil
}

func (collector *Collector) FromP12Bytes(bytes []byte, password string) (tls.Certificate, error) {
	key, cert, err := pkcs12.Decode(bytes, password)
	if err != nil {
		blocks, err := pkcs12.ToPEM(bytes, password)
		if err != nil {
			var c tls.Certificate
			return c, err
		}
		var pemData []byte
		for _, b := range blocks {
			pemData = append(pemData, pem.EncodeToMemory(b)...)
		}

		// then use PEM data for tls to construct tls certificate:
		cert, err := tls.X509KeyPair(pemData, pemData)
		if err != nil {
			if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlErr) {
				collector.Logrus.WithField("FROM", "OpenSVC").Error(err)
			}
			return cert, err
		}
		return cert, nil

	}
	return tls.Certificate{
		Certificate: [][]byte{cert.Raw},
		PrivateKey:  key,
		Leaf:        cert,
	}, nil
}

// P12Fingerprint identifies a p12 and its password: the PEM files GeneratePemFromP12 writes are
// named after it, so om3 serves one cached HTTP client per fingerprint. A caller that sees the
// fingerprint change knows the certificate rotated (see PurgeV3Clients).
func P12Fingerprint(p12Data []byte, password string) string {
	sum := sha256.Sum256(append(append([]byte{}, p12Data...), password...))
	return hex.EncodeToString(sum[:8])
}

// PurgeV3Clients drops every HTTP client om3 caches for the life of the process
// (httpclientcache), closing their idle connections. om3 never evicts an entry by itself, so a
// rotated certificate would leave its old client and connections cached forever (F4): call it
// when a certificate changes. The cache is process-wide, so the other clusters' clients go too
// and are rebuilt at their next call.
func PurgeV3Clients() {
	httpclientcache.PurgeClients()
}

// GeneratePemFromP12 returns the key, certificate and CA chain files of the p12 for the om3
// client, which only takes file paths. They are written once, in PemDir (shared by the
// clusters, outside their directories), under a name from the p12's content: om3 caches
// its HTTP client per path for the life of the process (httpclientcache), so a rewrite at
// every call served nothing, raced the readers, and recreated the files in a cluster's
// directory while DeleteCluster removed it. A new p12 gets new files, so a new client.
func (collector *Collector) GeneratePemFromP12(p12Data []byte, password string) (string, string, string, error) {
	base := filepath.Join(collector.PemDir, P12Fingerprint(p12Data, password))
	keyPath, certPath, chainPath := base+"-key.pem", base+"-cert.pem", base+"-chain.pem"

	pemFileMu.Lock()
	defer pemFileMu.Unlock()
	if fileExists(keyPath) && fileExists(certPath) {
		if !fileExists(chainPath) {
			chainPath = ""
		}
		return keyPath, certPath, chainPath, nil
	}

	privateKey, cert, caCerts, err := pkcs12.DecodeChain(p12Data, password)
	if err != nil {
		return "", "", "", err
	}
	keyBytes, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return "", "", "", err
	}
	if err := os.MkdirAll(collector.PemDir, 0700); err != nil {
		return "", "", "", err
	}
	var chain []byte
	for _, ca := range caCerts {
		chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})...)
	}
	if len(chain) > 0 {
		if err := writeFileAtomic(chainPath, chain, 0644); err != nil {
			return "", "", "", err
		}
	} else {
		chainPath = ""
	}
	// the key last: its presence (with the certificate) says the set is complete
	if err := writeFileAtomic(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0644); err != nil {
		return "", "", "", err
	}
	if err := writeFileAtomic(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes}), 0600); err != nil {
		return "", "", "", err
	}
	return keyPath, certPath, chainPath, nil
}

// pemFileMu: one writer at a time, the om3 calls of every cluster share PemDir
var pemFileMu sync.Mutex

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// writeFileAtomic: a reader sees the whole file or none (temp file, then rename)
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// RemoveLegacyP12Pem removes the key, certificate and chain files that GeneratePemFromP12
// wrote into a cluster's directory before they moved to PemDir (".<p12>-key.pem" ...).
func RemoveLegacyP12Pem(clusterDir string) {
	for _, suffix := range []string{"-key.pem", "-cert.pem", "-chain.pem"} {
		files, _ := filepath.Glob(filepath.Join(clusterDir, ".*.p12"+suffix))
		for _, f := range files {
			os.Remove(f)
		}
	}
}

func (collector *Collector) FromPemBytes(bytes []byte, password string) (tls.Certificate, error) {
	var cert tls.Certificate
	var block *pem.Block
	for {
		block, bytes = pem.Decode(bytes)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			cert.Certificate = append(cert.Certificate, block.Bytes)
		}
		if block.Type == "PRIVATE KEY" || strings.HasSuffix(block.Type, "PRIVATE KEY") {
			key, err := collector.unencryptPrivateKey(block, password)
			if err != nil {
				return tls.Certificate{}, err
			}
			cert.PrivateKey = key
		}
	}
	if len(cert.Certificate) == 0 {
		return tls.Certificate{}, ErrNoCertificate
	}
	if cert.PrivateKey == nil {
		return tls.Certificate{}, ErrNoPrivateKey
	}
	if c, e := x509.ParseCertificate(cert.Certificate[0]); e == nil {
		cert.Leaf = c
	}
	return cert, nil
}

func (collector *Collector) unencryptPrivateKey(block *pem.Block, password string) (crypto.PrivateKey, error) {
	if x509.IsEncryptedPEMBlock(block) {
		bytes, err := x509.DecryptPEMBlock(block, []byte(password))
		if err != nil {
			return nil, ErrFailedToDecryptKey
		}
		return collector.parsePrivateKey(bytes)
	}
	return collector.parsePrivateKey(block.Bytes)
}

func (collector *Collector) parsePrivateKey(bytes []byte) (crypto.PrivateKey, error) {
	var key crypto.PrivateKey
	key, err := x509.ParsePKCS1PrivateKey(bytes)
	if err == nil {
		return key, nil
	}
	key, err = x509.ParsePKCS8PrivateKey(bytes)
	if err == nil {
		return key, nil
	}
	return nil, ErrFailedToParsePrivateKey
}

func (collector *Collector) Bootstrap(path string) error {
	userid, err := collector.CreateMRMUser(collector.RplMgrUser, collector.RplMgrPassword)
	if err != nil {
		return err
	}
	groupid, err := collector.CreateMRMGroup()
	if err != nil {
		return err
	}
	// notion de groups de privileges = notion roles
	groups, err := collector.GetGroups()
	if err != nil {
		return err
	}
	for _, grp := range groups {
		collector.SetGroupUser(grp.Id, userid)
	}

	appid, err := collector.CreateAppCode(collector.RplMgrCodeApp)
	if err != nil {
		return err
	}
	// group organization
	_, err = collector.SetGroupUser(groupid, userid)
	if err != nil {
		return err
	}
	_, err = collector.SetPrimaryGroup(groupid, userid)
	if err != nil {
		return err
	}

	_, err = collector.SetAppCodeResponsible(appid, groupid)
	if err != nil {
		return err
	}
	_, err = collector.SetAppCodePublication(appid, groupid)
	if err != nil {
		return err
	}
	collector.ImportCompliance(path + "moduleset_mariadb.node.kernel.json")
	collector.ImportCompliance(path + "moduleset_mariadb.node.network.json")
	collector.ImportCompliance(path + "moduleset_mariadb.node.opensvc.json")
	collector.ImportCompliance(path + "moduleset_mariadb.node.packages.json")
	collector.ImportCompliance(path + "moduleset_mariadb.svc.mrm.db.json")
	collector.ImportCompliance(path + "moduleset_mariadb.svc.mrm.proxy.json")

	return nil
}

func (collector *Collector) CreateMRMGroup() (int, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/groups"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	data.Add("role", "replication-manager")
	data.Add("privilege", "F")
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err != nil {
		return 0, err
	}
	req.SetBasicAuth(collector.User, collector.Pass)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	type Priv struct {
		Privilege   bool   `json:"privilege"`
		Role        string `json:"role"`
		Id          int    `json:"id"`
		Description string `json:"description"`
	}
	type Message struct {
		Info string `json:"info"`
		Data []Priv `json:"data"`
	}
	var m Message
	err = json.Unmarshal(body, &m)
	if err != nil {
		return 0, err
	}

	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	groupid := m.Data[0].Id

	return groupid, nil

}

// CreateTemplate post a template to the collector
func (collector *Collector) CreateTemplate(name string, template string) (int, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/provisioning_templates"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	data.Add("tpl_definition", template)
	data.Add("tpl_name", name)

	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err != nil {

		return 0, err
	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	type Template struct {
		Id int `json:"id"`
	}
	type Message struct {
		Info string     `json:"info"`
		Data []Template `json:"data"`
	}
	var m Message
	err = json.Unmarshal(body, &m)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
		return 0, err

	}
	var tempid int
	if len(m.Data) > 0 {
		tempid = m.Data[0].Id
	} else {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
	}

	return tempid, nil

}

func (collector *Collector) ProvisionTemplate(id int, nodeid string, name string) (int, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/provisioning_templates/" + strconv.Itoa(id)
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}

	var jsonStr = []byte(`{"svcname":"` + name + `","node_id":"` + nodeid + `"}`)

	req, err := http.NewRequest("PUT", urlpost, bytes.NewBuffer(jsonStr))
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Custom-Header", "myvalue")
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	type Message struct {
		Data []Action `json:"data"`
	}
	var m Message
	err = json.Unmarshal(body, &m)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
		return 0, err

	}
	var actionid int
	if len(m.Data) > 0 {
		actionid = m.Data[0].Id
	} else {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
	}

	return actionid, nil
}

func (collector *Collector) CreateMRMUser(user string, password string) (int, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/users"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	data.Add("email", user)
	data.Add("first_name", "replication-manager")
	data.Add("last_name", user)
	data.Add("password", password)
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err != nil {
		return 0, err
	}
	req.SetBasicAuth(collector.User, collector.Pass)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	type User struct {
		Id int `json:"id"`
	}
	type Message struct {
		Info string `json:"info"`
		Data []User `json:"data"`
	}
	var m Message
	err = json.Unmarshal(body, &m)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
		return 0, err

	}
	var userid int
	if len(m.Data) > 0 {
		userid = m.Data[0].Id
	} else {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
	}

	return userid, nil

}

func (collector *Collector) SetAppCodeResponsible(appid int, groupid int) (string, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/apps/" + strconv.Itoa(appid) + "/responsibles/" + strconv.Itoa(groupid)
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	req.SetBasicAuth(collector.User, collector.Pass)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	type response struct {
		Info string `json:"info"`
	}
	var r response
	err = json.Unmarshal(body, &r)
	if err != nil {
		return "", err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	return string(body), nil

}

func (collector *Collector) SetServiceTag(tag_id string, service_id string) (string, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/tags/" + tag_id + "/services/" + service_id
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	type response struct {
		Info string `json:"info"`
	}
	var r response
	err = json.Unmarshal(body, &r)
	if err != nil {
		return "", err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	return string(body), nil

}

func (collector *Collector) SetAppCodePublication(appid int, groupid int) (string, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/apps/" + strconv.Itoa(appid) + "/publications/" + strconv.Itoa(groupid)
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	req.SetBasicAuth(collector.User, collector.Pass)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	type response struct {
		Info string `json:"info"`
	}
	var r response
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
		return "", err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	return string(body), nil

}

func (collector *Collector) CreateAppCode(code string) (int, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/apps"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	data.Add("app", code)
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err != nil {
		return 0, err
	}
	req.SetBasicAuth(collector.User, collector.Pass)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	type App struct {
		Id int `json:"id"`
	}
	type Message struct {
		Data []App `json:"data"`
	}
	var m Message

	err = json.Unmarshal(body, &m)
	if err != nil {
		return 0, err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	return m.Data[0].Id, nil

}

func (collector *Collector) CreateTag(tag string) (string, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/tags"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	data.Add("tag_name", tag)
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	type Message struct {
		Data []Tag `json:"data"`
	}
	var m Message

	err = json.Unmarshal(body, &m)
	if err != nil {
		return "", err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	return m.Data[0].Tag_id, nil
}

func (collector *Collector) CreateService(service string, app string) (string, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/services"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	data.Add("svcname", service)
	data.Add("svc_app", app)
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	type Message struct {
		Data []Service `json:"data"`
	}
	var m Message

	err = json.Unmarshal(body, &m)
	if err != nil {
		return "", err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	if len(m.Data) == 0 {
		return "", errors.New("OpenSVC can't create service")
	}
	return m.Data[0].Svc_id, nil
}

func (collector *Collector) SetPrimaryGroup(groupid int, userid int) (string, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/users/" + strconv.Itoa(userid) + "/primary_group/" + strconv.Itoa(groupid)
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	data.Add("primary_group", "T")
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	req.SetBasicAuth(collector.User, collector.Pass)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	type response struct {
		Info string `json:"info"`
	}
	var r response
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
		return "", err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	return string(body), nil

}

func (collector *Collector) SetGroupUser(groupid int, userid int) (string, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/users/" + strconv.Itoa(userid) + "/groups/" + strconv.Itoa(groupid)
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	data.Add("primary_group", "F")
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	req.SetBasicAuth(collector.User, collector.Pass)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	type response struct {
		Info string `json:"info"`
	}
	var r response
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
		return "", err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	return string(body), nil

}

func (collector *Collector) ImportCompliance(path string) (string, error) {
	file, err := os.ReadFile(path)
	if err != nil {
		fmt.Printf("File error: %v\n", err)
		return "", err
	}
	fmt.Printf("%s\n", string(file))
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/compliance/import"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
	}
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(file))
	req.Header.Set("X-Custom-Header", "myvalue")
	req.Header.Set("Content-Type", "application/json")
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	return string(body), nil
}

func (collector *Collector) PublishSafe(safeUUID string, group string) error {
	groupid, err := collector.GetGroupIdFromName(group)
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/safe/" + safeUUID + "/publications/" + groupid
	//url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/services/" + idSrv + "/tags/" + tag.Tag_id
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
	}

	req, err := http.NewRequest("POST", url, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return err
	}
	defer resp.Body.Close()
	_, err = io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return err
	}
	return nil
}

func (collector *Collector) PostSafe(filename string) (string, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	targetUrl := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/safe/upload"
	bodyBuf := &bytes.Buffer{}
	bodyWriter := multipart.NewWriter(bodyBuf)

	// this step is very important
	fileWriter, err := bodyWriter.CreateFormFile("file", filename)
	if err != nil {
		fmt.Println("error writing to buffer")
		return "", err
	}

	// open file handle
	fh, err := os.Open(filename)
	if err != nil {
		fmt.Println("error opening file")
		return "", err
	}
	defer fh.Close()

	//iocopy
	_, err = io.Copy(fileWriter, fh)
	if err != nil {
		return "", err
	}
	bodyWriter.WriteField("name", filename)
	bodyWriter.Close()

	hasher := md5.New()
	if _, err = io.Copy(hasher, fh); err != nil {
		return "", err
	}

	//md5 := hex.EncodeToString(hasher.Sum(nil))

	req, err := http.NewRequest("POST", targetUrl, bodyBuf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", bodyWriter.FormDataContentType())
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	type Ret struct {
		Name     string `json:"name"`
		From     string `json:"uploaded_from"`
		Date     string `json:"uploaded_date"`
		Uploader int    `json:"uploader"`
		MD5      string `json:"md5"`
		Size     int    `json:"size"`
		Id       int    `json:"id"`
		UUID     string `json:"uuid"`
	}
	type Message struct {
		Data []Ret `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	return r.Data[0].UUID, nil
}

// Dead code
func (collector *Collector) ImportForms(path string) (string, error) {
	file, err := os.ReadFile(path)
	if err != nil {
		fmt.Printf("File error: %v\n", err)
		return "", err
	}
	fmt.Printf("%s\n", string(file))
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/forms"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}
	data := url.Values{}
	data.Add("role", "replication-manager")
	data.Add("privilege", "F")
	b := bytes.NewBuffer([]byte(data.Encode()))
	req, err := http.NewRequest("POST", urlpost, b)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	return string(body), nil
}

func (collector *Collector) GetRuleset(RulesetName string) ([]Ruleset, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/compliance/rulesets?filters[]=ruleset_name " + RulesetName
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}

	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}

	type Message struct {
		Rulesets []Ruleset `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	return r.Rulesets, nil
}

func (collector *Collector) GetRulesetVariable(RulesetId int, VariableName string) ([]RulesetVariable, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/compliance/rulesets/" + strconv.Itoa(RulesetId) + "/variables?filters[]=var_name " + VariableName
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}

	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}

	type Message struct {
		RulesetVariables []RulesetVariable `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	return r.RulesetVariables, nil
}

func (collector *Collector) SetRulesetVariableValue(RulesetName string, VariableName string, Content string) (string, error) {

	rls, err := collector.GetRuleset(RulesetName)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(err.Error()))
		}
		return "", err
	}
	rlsv, err := collector.GetRulesetVariable(rls[0].Id, VariableName)
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}

	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/compliance/rulesets/" + strconv.Itoa(rls[0].Id) + "/variables/" + strconv.Itoa(rlsv[0].Id)
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO SetRulesetVariableValue: ", urlpost)
	}
	var jsonStr = []byte(`{"var_value":"{"path":"/%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%/conf/haproxy.cfg","mode":"%%ENV:BINDED_DIR_PERMS%%","uid":"%%ENV:MYSQL_UID%%","gid":"%%ENV:MYSQL_UID%%","fmt":"` + Content + `"}"}`)
	req, err := http.NewRequest("POST", urlpost, bytes.NewBuffer(jsonStr))
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(err.Error()))
		}
		return "", err
	}
	req.Header.Set("X-Custom-Header", "myvalue")
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	//	"{"path":"/%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%/conf/haproxy.cfg","mode":"%%ENV:BINDED_DIR_PERMS%%","uid":"%%ENV:MYSQL_UID%%","gid":"%%ENV:MYSQL_UID%%","fmt":"global\n pidfile /var/lib/replication-manager/ux_dck_zpool_loop-haproxy-private.pid\n\n daemon\n maxconn 4096\n stats socket /var/lib/replication-manager/ux_dck_zpool_loop-haproxy.stats.sock level admin\n\n\n ###\n #\n # Experimental: Logging Setup\n #\n # We log to a unix socket and read that socket from the Go program\n #\n #\n log /var/run/vamp.log.sock local0\n\n defaults\n   log global\n   mode http\n   option dontlognull\n   option redispatch\n   option clitcpka\n   option srvtcpka\n\n   retries 3\n   maxconn 500000\n\n   # slowloris protection: clients should send their full http request in the configured time\n   timeout http-request 5s\n\n   timeout connect 5000ms\n   timeout client 50000s\n   timeout server 50000s\n\nlisten stats\n   bind :1988\n   mode http\n   stats enable\n   stats uri /\n   stats refresh 2s\n   stats realm Haproxy\\ Stats\n   \n### BEGIN GENERATED SECTION ###\n\nfrontend my_write_frontend\n    \n    bind 0.0.0.0:3303\n    \n\n    \n     option tcplog \n\n\n    ###\n    #\n    # Set logging and set the headers to capture\n\n    # capture request header X-Vamp-Server-CurrentTime len 50\n    # capture response header X-Vamp-Server-ResponseTime len 50\n    # capture response header X-Vamp-Server-Name len 50\n\n\n    #log-format {\\ \"timestamp\"\\ :\\ %t,\\ \"frontend\"\\ :\\ \"%f\",\\ \"method\"\\ :\\ \"%r\",\\ \"captured_request_headers\"\\ :\\ \"%hrl\",\\ \"captures_response_headers\"\\ :\\ \"%hsl\"\\ }\n\n    #\n    ###\n\n    \n\n    mode tcp\n    \n\n    ###\n    #\n    # Spike/Rate Limiting & Quota Management\n    #\n    # We use a stick table to keep track of TCP connections rates and bytes send out.\n    # On these metrics we set rules to designate upper limits. When limits are hit\n    # we reroute the traffic to a specific abusers backend\n\n     # end HTTP spike limit generation\n\n     # end spike limit generation\n\n    ###\n    # Filter Management\n    #\n    # set filters with optional negation\n    #\n\n    \n\n    default_backend service_write\n\n\nfrontend my_read_frontend\n    \n    bind 0.0.0.0:3302\n    \n\n    \n     option tcplog \n\n\n    ###\n    #\n    # Set logging and set the headers to capture\n\n    # capture request header X-Vamp-Server-CurrentTime len 50\n    # capture response header X-Vamp-Server-ResponseTime len 50\n    # capture response header X-Vamp-Server-Name len 50\n\n\n    #log-format {\\ \"timestamp\"\\ :\\ %t,\\ \"frontend\"\\ :\\ \"%f\",\\ \"method\"\\ :\\ \"%r\",\\ \"captured_request_headers\"\\ :\\ \"%hrl\",\\ \"captures_response_headers\"\\ :\\ \"%hsl\"\\ }\n\n    #\n    ###\n\n    \n\n    mode tcp\n    \n\n    ###\n    #\n    # Spike/Rate Limiting & Quota Management\n    #\n    # We use a stick table to keep track of TCP connections rates and bytes send out.\n    # On these metrics we set rules to designate upper limits. When limits are hit\n    # we reroute the traffic to a specific abusers backend\n\n     # end HTTP spike limit generation\n\n     # end spike limit generation\n\n    ###\n    # Filter Management\n    #\n    # set filters with optional negation\n    #\n\n    \n\n    default_backend service_read\n\n\n\n\n\n\nbackend service_write\n    mode tcp\n#\n# Regular HTTP/TCP backends\n#\n\n   \n    balance leastconn \n\n\n\n   \n\n   \n    \n        server leader 192.168.100.71:3306  weight 100 maxconn 2000 check inter 1000 \n    \n    \n    \n    \n    \n    \n    \n    \n    \n    \n    \n\n\n\n\n\nbackend service_read\n    mode tcp\n#\n# Regular HTTP/TCP backends\n#\n\n   \n    balance leastconn \n\n\n\n   \n\n   \n    \n        server 8194047115532167437 192.168.100.70:3306  weight 100 maxconn 2000 check inter 1000 \n        server 1167504531203395275 192.168.100.71:3306  weight 100 maxconn 2000 check inter 1000 \n    \n    \n    \n    \n    \n    \n    \n    \n    \n    \n    \n\n\n\n\n\n\n### END GENERATED SECTION ###\n"}"
	/*
		data := url.Values{}
		data.Add("var_class", "file")
		data.Add("var_value", "{\"path\":\"/%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%/conf/haproxy.cfg\",\"mode\":\"%%ENV:BINDED_DIR_PERMS%%\",\"uid\":\"%%ENV:MYSQL_UID%%\",\"gid\":\"%%ENV:MYSQL_GID%%\",\"fmt\":\""+Value+"\"}")

		b := bytes.NewBuffer([]byte(data.Encode()))
		req, err := http.NewRequest("POST", urlpost, b)
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	*/

	req.SetBasicAuth(collector.User, collector.Pass)
	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(err.Error()))
		}
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	type response struct {
		Info string `json:"info"`
	}
	var r response
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
		return "", err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	return string(body), nil

}

func (collector *Collector) GetGroups() ([]Group, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/groups?props=role,id&filters[]=privilege T&filters[]=role !manager&limit=0"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
	}
	req.SetBasicAuth(collector.User, collector.Pass)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}

	type Message struct {
		Groups []Group `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	return r.Groups, nil
}

func (collector *Collector) GetGroupIdFromName(group string) (string, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/groups/" + group + "?props=id"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "0", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "0", err
	}

	type Message struct {
		Groups []Group `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "0", err
	}
	return strconv.Itoa(r.Groups[0].Id), nil
}

func (collector *Collector) GetTagIdFromTags(tags []Tag, name string) (string, error) {
	for _, tag := range tags {
		if tag.Tag_name == name {
			return tag.Tag_id, nil
		}
	}
	return "", errors.New("No tag found")
}

func (collector *Collector) GetServiceTags(idSrv string) ([]Tag, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/services/" + idSrv + "/tags?limit=0"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}

	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	count, err := collector.getMetaCount(body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("ERROR get Meta Data count", err)
		}
		return nil, err
	}
	if count == 0 {
		return nil, nil
	}
	type Message struct {
		Tags []Tag `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	return r.Tags, nil
}

func (collector *Collector) getMetaCount(body []byte) (int, error) {
	type ResMeta struct {
		Count int `json:"count"`
	}
	type Metadata struct {
		Meta ResMeta `json:"meta"`
	}
	var m Metadata
	err := json.Unmarshal(body, &m)
	if err != nil {
		collector.Logrus.WithField("FROM", "OpenSVC").Print(string(body))
		return 0, err
	}
	return m.Meta.Count, nil
}

func (collector *Collector) deleteServiceTag(idSrv string, tag Tag) error {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/tags/" + tag.Tag_id + "/services/" + idSrv
	//url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/services/" + idSrv + "/tags/" + tag.Tag_id
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
	}

	req, err := http.NewRequest("DELETE", url, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return err
	}
	defer resp.Body.Close()
	_, err = io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return err
	}
	return nil
}

func (collector *Collector) DeleteServiceTags(idSrv string) error {
	tags, err := collector.GetServiceTags(idSrv)
	if err != nil {
		return err
	}
	if tags == nil {
		return nil
	}
	for _, tag := range tags {
		err := collector.deleteServiceTag(idSrv, tag)
		if err != nil {
			return err
		}
	}
	return nil
}

func (collector *Collector) GetTags() ([]Tag, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/tags?limit=0"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}

	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}

	type Message struct {
		Tags []Tag `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	return r.Tags, nil
}

func (collector *Collector) getNetwork(nodeid string) ([]Addr, error) {
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/nodes/" + nodeid + "/ips?props=addr,addr_type,mask,net_broadcast,net_gateway,net_name,net_netmask,net_network,net_id,intf"
	if collector.Verbose == 1 {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
		}
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}

	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
	}
	type Message struct {
		Data []Addr `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	return r.Data, nil
}

// cycle W -> R -> T
func (collector *Collector) GetActionStatus(actionid string) string {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/actions/" + actionid + "?props=id,status"
	if collector.Verbose == 1 {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
		}
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}

	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "W"
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "W"
	}

	type Message struct {
		Data []Action `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "W"
	}
	if r.Data == nil {
		return "W"
	}
	if len(r.Data) == 0 {
		return "W"
	}
	return r.Data[0].Status
}

func (collector *Collector) GetAction(actionid string) *Action {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/actions/" + actionid
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
	}
	if collector.Verbose == 1 {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
		}
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}

	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil
	}

	type Message struct {
		Data []Action `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("JSON ERROR unmarchaling action", err)
		}
		return nil
	}
	if len(r.Data) == 0 {
		return nil
	}
	return &r.Data[0]
}

func (collector *Collector) GetServices() ([]Service, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/services?limit=0"
	if collector.Verbose == 1 {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
		}
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}

	}
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}

	type Message struct {
		Services []Service `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	return r.Services, nil
}

func (collector *Collector) getNodeServices(nodeid string) ([]Service, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/nodes/" + nodeid + "/services?limit=0&props=services.svcname,services.svc_id"
	if collector.Verbose == 1 {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", url)
		}
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}

	}

	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}

	type Message struct {
		Services []Service `json:"data"`
	}
	var r Message
	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return nil, err
	}
	return r.Services, nil
}

// GetServiceStatus 0 not provision, 1 prov and up , 2 prov & not up
func (collector *Collector) GetServiceStatus(name string) (int, error) {
	services, err := collector.GetServices()
	if err != nil {
		return 0, err
	}
	for _, srv := range services {
		if srv.Svc_name == name {
			if srv.Svc_status == "up" {
				return 1, nil
			}
			return 2, nil
		}
	}
	return 0, nil
}

func (collector *Collector) GetServiceFromName(name string) (Service, error) {
	services, err := collector.GetServices()
	var emptysrv Service
	if err != nil {
		return emptysrv, err
	}
	for _, srv := range services {
		if srv.Svc_name == name {
			return srv, nil
		}
	}
	return emptysrv, errors.New("Can't found service")
}

func (collector *Collector) StopService(nodeid string, serviceid string) (string, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/actions"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}

	var jsonStr = []byte(`[{"node_id":"` + nodeid + `", "svc_id":"` + serviceid + `", "action": "stop"}]`)
	req, err := http.NewRequest("PUT", urlpost, bytes.NewBuffer(jsonStr))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	return string(body), nil

}

func (collector *Collector) StartService(nodeid string, serviceid string) (string, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/actions"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}

	var jsonStr = []byte(`[{"node_id":"` + nodeid + `", "svc_id":"` + serviceid + `", "action": "start"}]`)
	req, err := http.NewRequest("PUT", urlpost, bytes.NewBuffer(jsonStr))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Response: ", string(body))
	}
	return string(body), nil

}

func (collector *Collector) UnprovisionService(nodeid string, serviceid string) (int, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/actions"
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlInfo) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO ", urlpost)
	}

	var jsonStr = []byte(`[{"svc_id":"` + serviceid + `", "action": "delete", "options": [{"option": "unprovision"}]}]`)
	//	1.8 syntax
	//	var jsonStr = []byte(`[{"node_id":"` + nodeid + `", "svc_id":"` + serviceid + `", "action": "unprovision"}]`)

	//	1.9 syntax
	//	delete --unprovision --foo=bar
	//{"action": "delete", "options": [{"option": "unprovision"}, {"option": "foo", "value": "bar"}]}
	req, err := http.NewRequest("PUT", urlpost, bytes.NewBuffer(jsonStr))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return 0, err
	}
	type Message struct {
		Data []Action `json:"data"`
	}
	var m Message
	err = json.Unmarshal(body, &m)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
		return 0, err

	}
	var actionid int
	if len(m.Data) > 0 {
		actionid = m.Data[0].Id
	} else {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println(string(body))
		}
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Response: ", string(body))
	}
	return actionid, nil
}

func (collector *Collector) DeleteService(serviceid string) (string, error) {

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	urlpost := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/services/" + serviceid
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("INFO Delete service: ", urlpost)
	}

	req, err := http.NewRequest("DELETE", urlpost, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)
	resp, err := client.Do(req)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlWarn) {
			collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Error: ", err)
		}
		return "", err
	}
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Response: ", string(body))
	}
	return string(body), nil

}

func (collector *Collector) GetNodesV1() ([]Host, error) {

	url := "https://" + collector.Host + ":" + collector.Port + "/init/rest/api/nodes?props=id,node_id,nodename,status,cpu_cores,cpu_freq,mem_bytes,os_kernel,os_name,tz"

	client := collector.GetHttpClient()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	req.SetBasicAuth(collector.RplMgrUser, collector.RplMgrPassword)

	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)

	defer cancel()
	req = req.WithContext(ctx)

	startConnect := time.Now()
	resp, err := client.Do(req)

	stopConnect := time.Now()
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Printf("OpenSVC Connect took: %s\n", stopConnect.Sub(startConnect))
	}
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlErr) {
			collector.Logrus.WithField("FROM", "OpenSVC").Errorln("OpenSVC API Error: ", err)
		}
		return nil, err
	}

	defer client.CloseIdleConnections()
	defer resp.Body.Close()
	startRead := time.Now()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	endRead := time.Now()
	if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlDbg) {
		collector.Logrus.WithField("FROM", "OpenSVC").Printf("OpenSVC Read response took: %s\n", endRead.Sub(startRead))
		collector.Logrus.WithField("FROM", "OpenSVC").Println("OpenSVC API Response: ", string(body))
	}

	type Message struct {
		Data []Host `json:"data"`
	}
	var r Message

	err = json.Unmarshal(body, &r)
	if err != nil {
		if collector.isLoggable(config.ConstLogModOrchestrator, config.LvlErr) {
			collector.Logrus.WithField("FROM", "OpenSVC").Errorln("OpenSVC API Error: ", err)
		}
		return nil, err
	}

	for i, agent := range r.Data {
		r.Data[i].Ips, _ = collector.getNetwork(agent.Node_id)
		r.Data[i].Svc, _ = collector.getNodeServices(agent.Node_id)
	}

	return r.Data, nil
}
