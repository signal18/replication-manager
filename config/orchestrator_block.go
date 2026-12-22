// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/viper"
)

// The named orchestrators (doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md, section 3):
// a top-level [orchestrator.<name>] table carrying a type and the keys the flat configuration
// gives the same backend, under the same names. A cluster's prov-orchestrator names a block or
// a type; a type alone is the flat form, synthesized as today (3.2).
//
// In memory a cluster using a block holds the block's TYPE in ProvOrchestrator (every
// comparison of the code is on the type) and the block's name in ProvOrchestratorName; the
// keys of the block's type are copied onto the cluster's config by key name, its secrets into
// the cluster's secret cache (RebuildSecrets). The cluster's save writes the block name back as
// prov-orchestrator and never a key of the block (OrchestratorBlockOwns).

// OrchestratorConfigTable is the top-level TOML table of the blocks: reserved, never a cluster.
const OrchestratorConfigTable = "orchestrator"

// OrchestratorConfig is one orchestrator: a [orchestrator.<name>] block, or the one a
// cluster's flat keys describe (SynthesizedOrchestratorConfig). Each setting is the field of
// Config of the same name with the same tags (its flat twin, TestOrchestratorConfigTwins), so a
// secret is declared once, by secret:"true", and the generic secret handling (secret_tags.go:
// encryption, masking, the secret cache) reads it from the tag. The orchestrator tag lists the
// types whose block carries the setting. A field without a twin belongs to a delivered
// executable (OpenStack): it exists in the block only and reaches the executable's environment;
// its default is its default tag.
type OrchestratorConfig struct {
	Name string `mapstructure:"-" toml:"-" json:"name"`
	Type string `mapstructure:"type" toml:"type" json:"type"`
	// Immutable: declared in a configuration file (/etc, an include): read-only through the
	// API, never written by repman (T16).
	Immutable bool `mapstructure:"-" toml:"-" json:"immutable"`

	// OpenSVC
	ProvHost                        string `orchestrator:"opensvc" mapstructure:"opensvc-host" toml:"opensvc-host" json:"opensvcHost"`
	ProvAdminUser                   string `orchestrator:"opensvc" mapstructure:"opensvc-admin-user" toml:"opensvc-admin-user" json:"opensvcAdminUser"`
	ProvUser                        string `orchestrator:"opensvc" mapstructure:"opensvc-user" toml:"opensvc-user" json:"opensvcUser"`
	ProvCodeApp                     string `orchestrator:"opensvc" mapstructure:"opensvc-codeapp" toml:"opensvc-codeapp" json:"opensvcCodeapp"`
	ProvOpensvcP12Certificate       string `orchestrator:"opensvc" mapstructure:"opensvc-p12-certificate" toml:"opensvc-p12-certificate" json:"opensvcP12Certificate"`
	ProvOpensvcP12Secret            string `orchestrator:"opensvc" secret:"true" mapstructure:"opensvc-p12-secret" toml:"opensvc-p12-secret" json:"opensvcP12Secret"`
	ProvOpensvcUseCollectorAPI      bool   `orchestrator:"opensvc" mapstructure:"opensvc-use-collector-api" toml:"opensvc-use-collector-api" json:"opensvcUseCollectorApi"`
	ProvOpensvcCollectorAccount     string `orchestrator:"opensvc" mapstructure:"opensvc-collector-account" toml:"opensvc-collector-account" json:"opensvcCollectorAccount"`
	ProvOpensvcV3ProvisionDelay     int    `orchestrator:"opensvc" mapstructure:"opensvc-v3-provision-delay" toml:"opensvc-v3-provision-delay" json:"opensvcV3ProvisionDelay"`
	ProvOpensvcImageForcePull       bool   `orchestrator:"opensvc" mapstructure:"opensvc-image-force-pull" toml:"opensvc-image-force-pull" json:"opensvcImageForcePull"`
	ProvOpensvcUseOrchestratedStart bool   `orchestrator:"opensvc" mapstructure:"opensvc-use-orchestrated-start" toml:"opensvc-use-orchestrated-start" json:"opensvcUseOrchestratedStart"`
	ProvRegister                    bool   `orchestrator:"opensvc" mapstructure:"opensvc-register" toml:"opensvc-register" json:"opensvcRegister"`
	ProvOrchestratorCluster         string `orchestrator:"opensvc,proxmox,script,openstack" orchestrator-fallback:"true" orchestrator-instance:"opensvc,kube" mapstructure:"prov-orchestrator-cluster" toml:"prov-orchestrator-cluster" json:"provOrchestratorCluster"`
	// Kubernetes
	KubeConfig                string `orchestrator:"kube" mapstructure:"kube-config" toml:"kube-config" json:"kubeConfig"`
	ProvKubeImageForcePull    bool   `orchestrator:"kube" mapstructure:"prov-kube-image-force-pull" toml:"prov-kube-image-force-pull" json:"provKubeImageForcePull"`
	ProvKubeStorageClass      string `orchestrator:"kube" mapstructure:"prov-kube-storage-class" toml:"prov-kube-storage-class" json:"provKubeStorageClass"`
	ProvKubeProxyStorageClass string `orchestrator:"kube" mapstructure:"prov-kube-proxy-storage-class" toml:"prov-kube-proxy-storage-class" json:"provKubeProxyStorageClass"`
	ProvNetCNICluster         string `orchestrator:"kube,proxmox,script,openstack" orchestrator-fallback:"true" orchestrator-instance:"opensvc,kube" mapstructure:"prov-net-cni-cluster" toml:"prov-net-cni-cluster" json:"provNetCniCluster"`
	// on-premise: the service operations over SSH, also the generic path of proxmox, script and openstack (exit 3).
	// The SSH identity (onpremise-ssh, the private key, the credential) is the cluster's, never a
	// block's (#2657): its own key file (GetOnPremiseSSHKeyFile) and its credential chain. Tagged
	// orchestrator-legacy: a block written before still holding one is read, and its value is only
	// the default of a cluster that has none of its own (ResolveOrchestrator); the API refuses a
	// new one. The port and the scripts describe the hosts of the infrastructure: the block's.
	OnPremiseSSH                 bool   `orchestrator-legacy:"onpremise,proxmox,script,openstack" mapstructure:"onpremise-ssh" toml:"onpremise-ssh" json:"onpremiseSsh"`
	OnPremiseSSHPort             int    `orchestrator:"onpremise,proxmox,script,openstack" mapstructure:"onpremise-ssh-port" toml:"onpremise-ssh-port" json:"onpremiseSshPort"`
	OnPremiseSSHPrivateKey       string `orchestrator-legacy:"onpremise,proxmox,script,openstack" mapstructure:"onpremise-ssh-private-key" toml:"onpremise-ssh-private-key" json:"onpremiseSshPrivateKey"`
	OnPremiseSSHCredential       string `orchestrator-legacy:"onpremise,proxmox,script,openstack" secret:"true" mapstructure:"onpremise-ssh-credential" toml:"onpremise-ssh-credential" json:"onpremiseSshCredential"`
	OnPremiseSSHStartDbScript    string `orchestrator:"onpremise,proxmox,script,openstack" mapstructure:"onpremise-ssh-start-db-script" toml:"onpremise-ssh-start-db-script" json:"onpremiseSshStartDbScript"`
	OnPremiseSSHStartProxyScript string `orchestrator:"onpremise,proxmox,script,openstack" mapstructure:"onpremise-ssh-start-proxy-script" toml:"onpremise-ssh-start-proxy-script" json:"onpremiseSshStartProxyScript"`
	OnPremiseSSHStopProxyScript  string `orchestrator:"onpremise,proxmox,script,openstack" mapstructure:"onpremise-ssh-stop-proxy-script" toml:"onpremise-ssh-stop-proxy-script" json:"onpremiseSshStopProxyScript"`
	OnPremiseSSHDbJobScript      string `orchestrator:"onpremise,proxmox,script,openstack" mapstructure:"onpremise-ssh-db-job-script" toml:"onpremise-ssh-db-job-script" json:"onpremiseSshDbJobScript"`
	OnPremiseSSHUpgradeDbScript  string `orchestrator:"onpremise,proxmox,script,openstack" mapstructure:"onpremise-ssh-upgrade-db-script" toml:"onpremise-ssh-upgrade-db-script" json:"onpremiseSshUpgradeDbScript"`
	// SlapOS
	SlapOSConfig               string `orchestrator:"slapos" mapstructure:"slapos-config" toml:"slapos-config" json:"slaposConfig"`
	SlapOSDBPartitions         string `orchestrator:"slapos" mapstructure:"slapos-db-partitions" toml:"slapos-db-partitions" json:"slaposDbPartitions"`
	SlapOSProxySQLPartitions   string `orchestrator:"slapos" mapstructure:"slapos-proxysql-partitions" toml:"slapos-proxysql-partitions" json:"slaposProxysqlPartitions"`
	SlapOSHaProxyPartitions    string `orchestrator:"slapos" mapstructure:"slapos-haproxy-partitions" toml:"slapos-haproxy-partitions" json:"slaposHaproxyPartitions"`
	SlapOSMaxscalePartitions   string `orchestrator:"slapos" mapstructure:"slapos-maxscale-partitions" toml:"slapos-maxscale-partitions" json:"slaposMaxscalePartitions"`
	SlapOSShardProxyPartitions string `orchestrator:"slapos" mapstructure:"slapos-shardproxy-partitions" toml:"slapos-shardproxy-partitions" json:"slaposShardproxyPartitions"`
	SlapOSSphinxPartitions     string `orchestrator:"slapos" mapstructure:"slapos-sphinx-partitions" toml:"slapos-sphinx-partitions" json:"slaposSphinxPartitions"`
	SlapOSAppPartitions        string `orchestrator:"slapos" mapstructure:"slapos-app-partitions" toml:"slapos-app-partitions" json:"slaposAppPartitions"`
	// Proxmox VE API (the host facet)
	ProxmoxAPIURL      string `orchestrator:"proxmox" mapstructure:"proxmox-api-url" toml:"proxmox-api-url" json:"proxmoxApiUrl"`
	ProxmoxAPIToken    string `orchestrator:"proxmox" secret:"true" mapstructure:"proxmox-api-token" toml:"proxmox-api-token" json:"proxmoxApiToken"`
	ProxmoxAPIInsecure bool   `orchestrator:"proxmox" mapstructure:"proxmox-api-insecure" toml:"proxmox-api-insecure" json:"proxmoxApiInsecure"`
	// The infrastructure under the servers of the backends that drive the hosts (the HasHost
	// trait: proxmox, script, openstack): the machines are created from it, the same for every
	// cluster on the block (#2657). The network and the DNS zone are prov-net-cni-cluster and
	// prov-orchestrator-cluster above. Tagged orchestrator-fallback: only a value the block sets
	// (neither empty nor the setting's default) overrides the cluster's and is refused per cluster;
	// a key the block leaves unset keeps the cluster's own value (a cluster that set it on itself
	// before #2657 keeps working at the upgrade, F8). Per cluster stay prov-db-host-vmids (which VM is under
	// which of the cluster's servers) and prov-db-rolling-upgrade-host (the cluster's upgrade).
	ProvDbHostTemplate      string `orchestrator:"proxmox,script,openstack" orchestrator-fallback:"true" mapstructure:"prov-db-host-template" toml:"prov-db-host-template" json:"provDbHostTemplate"`
	ProvProxyHostTemplate   string `orchestrator:"proxmox,script,openstack" orchestrator-fallback:"true" mapstructure:"prov-proxy-host-template" toml:"prov-proxy-host-template" json:"provProxyHostTemplate"`
	ProvDbHostImageURL      string `orchestrator:"proxmox,script,openstack" orchestrator-fallback:"true" mapstructure:"prov-db-host-image-url" toml:"prov-db-host-image-url" json:"provDbHostImageUrl"`
	ProvDbHostImageChecksum string `orchestrator:"proxmox,script,openstack" orchestrator-fallback:"true" mapstructure:"prov-db-host-image-checksum" toml:"prov-db-host-image-checksum" json:"provDbHostImageChecksum"`
	ProvDbHostUpgradeScript string `orchestrator:"proxmox,script,openstack" orchestrator-fallback:"true" mapstructure:"prov-db-host-upgrade-script" toml:"prov-db-host-upgrade-script" json:"provDbHostUpgradeScript"`
	ProvDbHostRebootTimeout int    `orchestrator:"proxmox,script,openstack" orchestrator-fallback:"true" mapstructure:"prov-db-host-reboot-timeout" toml:"prov-db-host-reboot-timeout" json:"provDbHostRebootTimeout"`
	// the script contract (ORCHESTRATOR_INTERFACE.md 4.1): the client's executable
	ProvOrchestratorScript string `orchestrator:"script" mapstructure:"prov-orchestrator-script" toml:"prov-orchestrator-script" json:"provOrchestratorScript"`
	// the script contract's budget and environment, also for a delivered executable
	ProvOrchestratorScriptTimeout int    `orchestrator:"script,proxmox,openstack" mapstructure:"prov-orchestrator-script-timeout" toml:"prov-orchestrator-script-timeout" json:"provOrchestratorScriptTimeout"`
	ProvOrchestratorScriptEnv     string `orchestrator:"script,proxmox,openstack" mapstructure:"prov-orchestrator-script-env" toml:"prov-orchestrator-script-env" json:"provOrchestratorScriptEnv"`
	// OpenStack, through the delivered orchestrator-openstack executable: block only
	OpenStackAuthURL               string `orchestrator:"openstack" mapstructure:"openstack-auth-url" toml:"openstack-auth-url" json:"openstackAuthUrl"`
	OpenStackApplicationCredential string `orchestrator:"openstack" secret:"true" mapstructure:"openstack-application-credential" toml:"openstack-application-credential" json:"openstackApplicationCredential"`
	OpenStackCredential            string `orchestrator:"openstack" secret:"true" mapstructure:"openstack-credential" toml:"openstack-credential" json:"openstackCredential"`
	OpenStackProject               string `orchestrator:"openstack" mapstructure:"openstack-project" toml:"openstack-project" json:"openstackProject"`
	OpenStackRegion                string `orchestrator:"openstack" mapstructure:"openstack-region" toml:"openstack-region" json:"openstackRegion"`
	OpenStackAPIInsecure           bool   `orchestrator:"openstack" mapstructure:"openstack-api-insecure" toml:"openstack-api-insecure" json:"openstackApiInsecure"`
	OpenStackSecurityGroups        string `orchestrator:"openstack" default:"none" mapstructure:"openstack-security-groups" toml:"openstack-security-groups" json:"openstackSecurityGroups"`
}

// orchestratorField is a setting of OrchestratorConfig: its index there, its key, the types
// carrying it, and its flat twin's index in Config (-1: a block-only setting).
type orchestratorField struct {
	index  int
	key    string
	types  []string
	twin   int
	secret bool
	kind   reflect.Kind
	def    string
	// legacy: a key a block no longer carries (orchestrator-legacy tag): read from a block written
	// before, never listed, never owned, only a default for a cluster without its own
	legacy bool
	// fallback: a key the block overrides only when it sets it (orchestrator-fallback tag); left
	// unset, the cluster's own value stays and the cluster may change it
	fallback bool
	// instanceTypes: a key whose value names one infrastructure of a container orchestrator (the
	// orchestrator-instance tag lists them: the OpenSVC or Kubernetes cluster, its network). On an
	// instance of one of these types, the instance's value (its configuration file, command line,
	// environment or global settings) is its own type's: a cluster or a type entry of another
	// type never inherits it (#2681). On an instance of another type (onpremise, local) the key
	// means nothing for the instance itself: its value stays the default of every cluster (F8)
	instanceTypes []string
}

func (f orchestratorField) of(typ string) bool {
	for _, t := range f.types {
		if t == typ {
			return true
		}
	}
	return false
}

// orchestratorFields are the settings of OrchestratorConfig, in field order, read from its tags.
var orchestratorFields = func() []orchestratorField {
	twins := map[string]int{}
	ct := reflect.TypeOf(Config{})
	for i := 0; i < ct.NumField(); i++ {
		if k := ct.Field(i).Tag.Get("mapstructure"); k != "" && k != "-" {
			twins[k] = i
		}
	}
	var out []orchestratorField
	ot := reflect.TypeOf(OrchestratorConfig{})
	for i := 0; i < ot.NumField(); i++ {
		f := ot.Field(i)
		types := f.Tag.Get("orchestrator")
		legacy := false
		if types == "" {
			types, legacy = f.Tag.Get("orchestrator-legacy"), true
		}
		if types == "" {
			continue
		}
		of := orchestratorField{index: i, key: f.Tag.Get("mapstructure"), types: strings.Split(types, ","),
			twin: -1, secret: f.Tag.Get("secret") == "true", kind: f.Type.Kind(), def: f.Tag.Get("default"), legacy: legacy,
			fallback: f.Tag.Get("orchestrator-fallback") == "true", instanceTypes: splitTag(f.Tag.Get("orchestrator-instance"))}
		if j, ok := twins[of.key]; ok {
			of.twin = j
		}
		out = append(out, of)
	}
	return out
}()

// splitTag is a comma-separated tag value as a list, nil when empty.
func splitTag(v string) []string {
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

func orchestratorFieldOf(key string) (orchestratorField, bool) {
	for _, f := range orchestratorFields {
		if f.key == key {
			return f, true
		}
	}
	return orchestratorField{}, false
}

// OrchestratorTypes are the types a block or prov-orchestrator may name.
func OrchestratorTypes() []string {
	return []string{ConstOrchestratorOpenSVC, ConstOrchestratorKubernetes, ConstOrchestratorSlapOS,
		ConstOrchestratorLocalhost, ConstOrchestratorOnPremise, ConstOrchestratorProxmox,
		ConstOrchestratorScript, ConstOrchestratorOpenStack}
}

// IsOrchestratorType: s is one of the types.
func IsOrchestratorType(s string) bool {
	for _, t := range OrchestratorTypes() {
		if s == t {
			return true
		}
	}
	return false
}

// OrchestratorBlockKeys are the keys a block of type typ carries, in field order.
func OrchestratorBlockKeys(typ string) []string {
	var keys []string
	for _, f := range orchestratorFields {
		if f.of(typ) && !f.legacy {
			keys = append(keys, f.key)
		}
	}
	return keys
}

// IsOrchestratorLegacyKey: key is a setting a block no longer carries (the SSH identity, the
// cluster's, #2657), read from a block written before as a default of the clusters without one.
func IsOrchestratorLegacyKey(key string) bool {
	f, ok := orchestratorFieldOf(key)
	return ok && f.legacy
}

// OrchestratorOwnKeys are the settings only the type typ carries (its API and credentials: the
// proxmox-api-* keys, the openstack-* keys), in field order: what the script contract exports
// to the type's executable.
func OrchestratorOwnKeys(typ string) []string {
	var keys []string
	for _, f := range orchestratorFields {
		if len(f.types) == 1 && f.types[0] == typ && !f.legacy {
			keys = append(keys, f.key)
		}
	}
	return keys
}

// IsOrchestratorBlockSecret: key is tagged secret:"true" on OrchestratorConfig.
func IsOrchestratorBlockSecret(key string) bool {
	f, ok := orchestratorFieldOf(key)
	return ok && f.secret
}

// OrchestratorBlockKeyType is the form type of key: secret, bool, int or string.
func OrchestratorBlockKeyType(key string) string {
	f, _ := orchestratorFieldOf(key)
	switch {
	case f.secret:
		return "secret"
	case f.kind == reflect.Bool:
		return "bool"
	case f.kind == reflect.Int:
		return "int"
	}
	return "string"
}

// OrchestratorBlockKeyDefault is the value a key of a new block starts with: its flag's default
// for a key with a flat twin, its default tag for a block-only key.
func (conf *Config) OrchestratorBlockKeyDefault(key string) string {
	f, ok := orchestratorFieldOf(key)
	if !ok {
		return ""
	}
	if f.twin < 0 {
		return f.def
	}
	if v, ok := conf.DefaultFlagMap[key]; ok && v != nil {
		return fmt.Sprintf("%v", v)
	}
	return ""
}

// NewOrchestratorConfig is a block of type typ, every key at its default.
func (conf *Config) NewOrchestratorConfig(name, typ string) *OrchestratorConfig {
	b := &OrchestratorConfig{Name: name, Type: typ}
	for _, f := range orchestratorFields {
		if f.of(typ) && !f.legacy {
			b.Set(f.key, conf.OrchestratorBlockKeyDefault(f.key))
		}
	}
	return b
}

// Clone is a copy: a block is shared by the configs of the clusters using it, never changed in
// place.
func (b *OrchestratorConfig) Clone() *OrchestratorConfig {
	if b == nil {
		return nil
	}
	c := *b
	return &c
}

// Get is the value of key as stored (a secret encrypted), as text.
func (b *OrchestratorConfig) Get(key string) string {
	f, ok := orchestratorFieldOf(key)
	if !ok || b == nil {
		return ""
	}
	return fmt.Sprintf("%v", reflect.ValueOf(b).Elem().Field(f.index).Interface())
}

// Set sets key from its text, checked against the field's kind.
func (b *OrchestratorConfig) Set(key, value string) error {
	f, ok := orchestratorFieldOf(key)
	if !ok {
		return fmt.Errorf("%s is not an orchestrator setting", key)
	}
	return setFieldText(reflect.ValueOf(b).Elem().Field(f.index), key, value)
}

// Values are the keys of the block's type and their values as stored, by key.
func (b *OrchestratorConfig) Values() map[string]string {
	out := map[string]string{}
	for _, k := range OrchestratorBlockKeys(b.Type) {
		out[k] = b.Get(k)
	}
	return out
}

// setFieldText sets field from its text, checked against its kind.
func setFieldText(field reflect.Value, key, value string) error {
	switch field.Kind() {
	case reflect.String:
		field.SetString(value)
	case reflect.Bool:
		v, err := strconv.ParseBool(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("%s: %q is not a boolean", key, value)
		}
		field.SetBool(v)
	case reflect.Int, reflect.Int64, reflect.Int32:
		v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			return fmt.Errorf("%s: %q is not an integer", key, value)
		}
		field.SetInt(v)
	default:
		return fmt.Errorf("%s: unsupported kind %s", key, field.Kind())
	}
	return nil
}

// ValidateOrchestratorBlock checks a block: its name and type (ValidateOrchestratorIdentity),
// and that a script block names its executable.
func ValidateOrchestratorBlock(b *OrchestratorConfig) error {
	if err := ValidateOrchestratorIdentity(b); err != nil {
		return err
	}
	if b.Type == ConstOrchestratorScript && strings.TrimSpace(b.ProvOrchestratorScript) == "" {
		return fmt.Errorf("orchestrator %s: type script needs prov-orchestrator-script", b.Name)
	}
	return nil
}

// ValidateOrchestratorIdentity checks a block's name (lowercase, not a type, not a reserved
// table) and its type.
func ValidateOrchestratorIdentity(b *OrchestratorConfig) error {
	if b == nil {
		return fmt.Errorf("no orchestrator")
	}
	if err := validateEntryName("orchestrator", b.Name); err != nil {
		return err
	}
	// a type's own entry is named after the type (#2657): opensvc of type opensvc. Another
	// type's name stays ambiguous
	if IsOrchestratorType(b.Name) && b.Name != b.Type {
		return fmt.Errorf("orchestrator name %q is another type: ambiguous, choose another name", b.Name)
	}
	switch b.Name {
	case "default", "saved-default", "overwrite-default", OrchestratorConfigTable:
		return fmt.Errorf("orchestrator name %q is reserved", b.Name)
	}
	if !IsOrchestratorType(b.Type) {
		return fmt.Errorf("orchestrator %s: unknown type %q (one of %s)", b.Name, b.Type, strings.Join(OrchestratorTypes(), ", "))
	}
	return nil
}

// ApplyOrchestratorSettings sets the keys of values on b, each one a key of b's type; an
// empty or masked secret keeps the one held (a form leaves it empty, a view masks it).
func ApplyOrchestratorSettings(b *OrchestratorConfig, values map[string]string) error {
	for k, v := range values {
		f, ok := orchestratorFieldOf(k)
		if !ok || !f.of(b.Type) {
			return fmt.Errorf("orchestrator %s: key %s is not a setting of type %s", b.Name, k, b.Type)
		}
		if f.secret && (v == "" || v == secretMask) {
			continue
		}
		if err := b.Set(k, v); err != nil {
			return fmt.Errorf("orchestrator %s: %w", b.Name, err)
		}
	}
	return nil
}

// ReadOrchestratorBlocks reads the blocks of the [orchestrator] table of v (nil: none), each
// key the table does not set at its default. An invalid block is left out and reported.
func (conf *Config) ReadOrchestratorBlocks(v *viper.Viper, immutable bool) (map[string]*OrchestratorConfig, []error) {
	blocks := make(map[string]*OrchestratorConfig)
	if v == nil {
		return blocks, nil
	}
	raw, ok := v.Get(OrchestratorConfigTable).(map[string]interface{})
	if !ok {
		return blocks, nil
	}
	var errs []error
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		table, ok := raw[name].(map[string]interface{})
		if !ok {
			errs = append(errs, fmt.Errorf("orchestrator %s: not a table", name))
			continue
		}
		typ := fmt.Sprintf("%v", table["type"])
		b := conf.NewOrchestratorConfig(strings.ToLower(name), typ)
		b.Immutable = immutable
		values := map[string]string{}
		for k, val := range table {
			if k != "type" {
				values[k] = fmt.Sprintf("%v", val)
			}
		}
		err := ValidateOrchestratorIdentity(b)
		if err == nil {
			err = ApplyOrchestratorSettings(b, values)
		}
		if err == nil {
			err = ValidateOrchestratorBlock(b)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		blocks[b.Name] = b
	}
	return blocks, errs
}

// ErrOrchestratorSecretNoKey: no local key to encrypt a block's secret with; a block's secret is
// never stored in clear (F9: default.toml and the event log go to the config repo).
var ErrOrchestratorSecretNoKey = errors.New("no replication-manager encryption key (monitoring-key-path): an orchestrator secret is never stored in clear (F9)")

// EncryptOrchestratorBlockSecrets encrypts, with the local key, every secret of b held in clear
// (a block typed in /etc, a value from the API), through the tag (secretFields) and the flat
// form's helper (EncryptSecretValue: a user name stays readable, its password is encrypted): a
// block never reaches a file, an answer or a log with a secret in clear (F9, F10). A value
// already holding a ciphertext is kept. Without a key a secret cannot be encrypted: it is left
// as it is (in memory only) and ErrOrchestratorSecretNoKey names it; the callers never write it.
func (conf *Config) EncryptOrchestratorBlockSecrets(b *OrchestratorConfig) error {
	var clear []string
	secretFields(b, func(key string, field reflect.Value) {
		v := field.String()
		if IsEncryptedSecretValue(v) || !field.CanSet() {
			return
		}
		enc := conf.EncryptSecretValue(v)
		if !IsEncryptedSecretValue(enc) {
			clear = append(clear, key)
			return
		}
		field.SetString(enc)
	})
	if len(clear) > 0 {
		return fmt.Errorf("orchestrator %s: %s: %w", b.Name, strings.Join(clear, ", "), ErrOrchestratorSecretNoKey)
	}
	return nil
}

// withholdClearSecrets empties, on b (a copy for the file), every secret still in clear, and
// names them: what EncryptOrchestratorBlockSecrets could not encrypt is never written.
func withholdClearSecrets(b *OrchestratorConfig) []string {
	var withheld []string
	secretFields(b, func(key string, field reflect.Value) {
		if !IsEncryptedSecretValue(field.String()) && field.CanSet() {
			field.SetString("")
			withheld = append(withheld, b.Name+"."+key)
		}
	})
	return withheld
}

// OrchestratorBlockValue is the clear value of key in b: a secret decrypted with the local key.
// For the backend only (an executable's environment), never for an answer or a log.
func (conf *Config) OrchestratorBlockValue(b *OrchestratorConfig, key string) string {
	v := b.Get(key)
	if IsOrchestratorBlockSecret(key) {
		return conf.DecryptSecretValue(key, v)
	}
	return v
}

// RedactedOrchestratorBlock is b as the API shows it: every secret masked (MaskSecretFields),
// the names of those set in the second value (F10).
func RedactedOrchestratorBlock(b *OrchestratorConfig) (*OrchestratorConfig, []string) {
	var set []string
	secretFields(b, func(key string, field reflect.Value) {
		// a legacy key (the SSH identity, the cluster's) is not shown: neither is its secret
		if field.String() != "" && !IsOrchestratorLegacyKey(key) {
			set = append(set, key)
		}
	})
	r := b.Clone()
	MaskSecretFields(r)
	return r, set
}

// OrchestratorBlocksToml renders the blocks set at runtime (not Immutable) as the top-level
// [orchestrator.<name>] tables of the global saved file: each key of the block's type typed,
// each secret encrypted (F9). A secret that cannot be encrypted (no key) is never written: it is
// left out and named in withheld ("<block>.<key>"), for the caller's error line. Written by the
// global save only (T25).
func (conf *Config) OrchestratorBlocksToml() (text string, withheld []string, err error) {
	blocks := conf.OrchestratorBlocks()
	names := make([]string, 0, len(blocks))
	for name, b := range blocks {
		if !b.Immutable {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var sb strings.Builder
	for _, name := range names {
		b := blocks[name].Clone()
		if conf.EncryptOrchestratorBlockSecrets(b) != nil {
			withheld = append(withheld, withholdClearSecrets(b)...)
		}
		sb.WriteString("\n[" + OrchestratorConfigTable + "." + name + "]\n")
		values := map[string]interface{}{}
		rv := reflect.ValueOf(b).Elem()
		for _, f := range orchestratorFields {
			if f.of(b.Type) && (!f.legacy || conf.orchestratorBlockHolds(b, f)) {
				values[f.key] = rv.Field(f.index).Interface()
			}
		}
		if err := writeTomlKeys(&sb, map[string]interface{}{"type": b.Type}, values); err != nil {
			return "", nil, err
		}
	}
	return sb.String(), withheld, nil
}

// orchestratorBlocksMu guards Config.Orchestrators: the API replaces the map while clusters
// resolve their orchestrator. The map itself is never changed in place (copy on write).
var orchestratorBlocksMu sync.RWMutex

// OrchestratorBlocks is the current set of blocks, never nil. Do not change it in place.
func (conf *Config) OrchestratorBlocks() map[string]*OrchestratorConfig {
	orchestratorBlocksMu.RLock()
	defer orchestratorBlocksMu.RUnlock()
	if conf.Orchestrators == nil {
		return map[string]*OrchestratorConfig{}
	}
	return conf.Orchestrators
}

// SetOrchestratorBlocks replaces the set of blocks with m (a new map, never changed after).
func (conf *Config) SetOrchestratorBlocks(m map[string]*OrchestratorConfig) {
	orchestratorBlocksMu.Lock()
	conf.Orchestrators = m
	orchestratorBlocksMu.Unlock()
}

// OrchestratorBlock is the block this config uses, nil for the flat form.
func (conf *Config) OrchestratorBlock() *OrchestratorConfig {
	if conf.ProvOrchestratorName == "" {
		return nil
	}
	return conf.OrchestratorBlocks()[conf.ProvOrchestratorName]
}

// OrchestratorTypeOf is the type a prov-orchestrator value resolves to: the type of the block
// it names, else the value itself (a type, or unknown). Every comparison on a configured value
// goes through it, never on the raw string: a block of type opensvc is OpenSVC.
func (conf *Config) OrchestratorTypeOf(value string) string {
	value = strings.TrimSpace(value)
	if b := conf.OrchestratorBlocks()[strings.ToLower(value)]; b != nil {
		return b.Type
	}
	return value
}

// ConfiguredOrchestrator is prov-orchestrator as configured: the block name, else the type.
func (conf *Config) ConfiguredOrchestrator() string {
	if conf.ProvOrchestratorName != "" {
		return conf.ProvOrchestratorName
	}
	return conf.ProvOrchestrator
}

// OrchestratorBlockOwns: key belongs to the block this config uses. The cluster's save never
// writes it and the cluster settings API refuses it: it is changed in the block.
func (conf *Config) OrchestratorBlockOwns(key string) bool {
	for _, k := range conf.orchestratorKeys {
		if k == key {
			return true
		}
	}
	return false
}

// OrchestratorBlockKeys are the keys the block this config uses sets (OrchestratorBlockOwns), a
// copy; none for the flat form. The cluster API lists them (orchestratorBlockSettings) so the GUI
// shows each as the block's, changed there.
func (conf *Config) OrchestratorBlockKeys() []string {
	return append([]string{}, conf.orchestratorKeys...)
}

// SynthesizedOrchestratorConfig is the orchestrator this config describes: named after its
// block, or its type for the flat form (design 3.2), each key of the type read from the
// config's field of the same name.
func (conf *Config) SynthesizedOrchestratorConfig() OrchestratorConfig {
	oc := OrchestratorConfig{Name: conf.ConfiguredOrchestrator(), Type: conf.ProvOrchestrator}
	ov := reflect.ValueOf(&oc).Elem()
	cv := reflect.ValueOf(conf).Elem()
	for _, f := range orchestratorFields {
		if f.twin >= 0 && f.of(oc.Type) {
			ov.Field(f.index).Set(cv.Field(f.twin))
		}
	}
	return oc
}

// ResolveOrchestrator points the config at value, a block name or a type: a block's type goes
// to ProvOrchestrator, its name to ProvOrchestratorName, each key of its type with a flat twin
// onto the config and its secrets (by the tag) into the secret cache; the keys a block set
// before are given back their own value (dynamic, immutable, else default). An unknown value is
// refused and changes nothing. The caller refreshes the secret cache from its credential chain
// after a change.
func (conf *Config) ResolveOrchestrator(value string) error {
	value = strings.TrimSpace(value)
	b := conf.OrchestratorBlocks()[strings.ToLower(value)]
	if b == nil && !IsOrchestratorType(value) {
		return fmt.Errorf("prov-orchestrator %q is neither an orchestrator block nor a type (%s)", value, strings.Join(OrchestratorTypes(), ", "))
	}
	cv := reflect.ValueOf(conf).Elem()
	// give back the keys of the block used before, and the defaults it gave
	for _, k := range append(append([]string{}, conf.orchestratorKeys...), conf.orchestratorDefaultKeys...) {
		own, ok := conf.GetDynamicFlag(k)
		if !ok {
			own, ok = conf.GetImmuableFlag(k)
		}
		if !ok {
			own = conf.DefaultFlagMap[k]
		}
		if own == nil {
			own = ""
		}
		if f, ok := orchestratorFieldOf(k); ok && f.twin >= 0 {
			if err := setFieldText(cv.Field(f.twin), k, fmt.Sprintf("%v", own)); err != nil {
				cv.Field(f.twin).Set(reflect.Zero(cv.Field(f.twin).Type()))
			}
		}
	}
	conf.orchestratorKeys = nil
	conf.orchestratorSecrets = nil
	conf.orchestratorDefaultKeys = nil
	conf.orchestratorDefaultSecrets = nil
	conf.ProvOrchestratorName = ""
	if b == nil {
		conf.ProvOrchestrator = value
		return nil
	}
	bv := reflect.ValueOf(b).Elem()
	var keys []string
	var defaultKeys []string
	defaultSecrets := map[string]string{}
	for _, f := range orchestratorFields {
		if f.twin < 0 || !f.of(b.Type) {
			continue // a block-only key: the delivered executable's (OrchestratorBlockValue)
		}
		if f.legacy {
			// the cluster's own (the SSH identity): the block's value, from a block written
			// before, is only the default of a cluster without one; never owned, never locked
			if !conf.orchestratorBlockHolds(b, f) {
				continue
			}
			if f.secret {
				defaultSecrets[f.key] = bv.Field(f.index).String() // RebuildSecrets: when the chain has none
				continue
			}
			if !conf.orchestratorOwnIsDefault(f.key, cv.Field(f.twin)) {
				continue
			}
			defaultKeys = append(defaultKeys, f.key)
			cv.Field(f.twin).Set(bv.Field(f.index))
			continue
		}
		if f.fallback && !conf.orchestratorBlockHolds(b, f) {
			continue // the block leaves it unset: the cluster's own value, the cluster's to change
		}
		keys = append(keys, f.key)
		cv.Field(f.twin).Set(bv.Field(f.index))
	}
	secrets := map[string]string{}
	secretFields(b, func(key string, field reflect.Value) {
		if f, ok := orchestratorFieldOf(key); ok && f.twin >= 0 && f.of(b.Type) && !f.legacy && field.String() != "" {
			secrets[key] = field.String()
		}
	})
	conf.orchestratorKeys = keys
	conf.orchestratorSecrets = secrets
	conf.orchestratorDefaultKeys = defaultKeys
	conf.orchestratorDefaultSecrets = defaultSecrets
	conf.ProvOrchestratorName = b.Name
	conf.ProvOrchestrator = b.Type
	if conf.Secrets != nil {
		for k, raw := range secrets {
			if _, ok := conf.Secrets.Lookup(k); ok {
				conf.Secrets.Set(k, orchestratorSecret(conf, k, raw))
			}
		}
		for k, raw := range defaultSecrets {
			if s, ok := conf.Secrets.Lookup(k); ok && s.Value == "" {
				conf.Secrets.Set(k, orchestratorSecret(conf, k, raw))
			}
		}
	}
	return nil
}

// orchestratorBlockHolds: b sets a value of its own for the key f, neither empty nor the setting's
// default. A legacy key at its default (a block created before #2657 took every key at its
// default) is no identity of its own, never written again nor used; a fallback key at its
// default leaves the cluster's own value.
func (conf *Config) orchestratorBlockHolds(b *OrchestratorConfig, f orchestratorField) bool {
	v := reflect.ValueOf(b).Elem().Field(f.index)
	if v.IsZero() {
		return false
	}
	def, ok := conf.DefaultFlagMap[f.key]
	return !ok || def == nil || fmt.Sprintf("%v", def) != b.Get(f.key)
}

// orchestratorOwnIsDefault: the cluster holds no value of its own for key (field is the
// setting's default: nothing set in /etc, by the API or by the cluster's file), so a block's
// legacy value may stand in for it.
func (conf *Config) orchestratorOwnIsDefault(key string, field reflect.Value) bool {
	if _, ok := conf.GetDynamicFlag(key); ok {
		return false
	}
	if _, ok := conf.GetImmuableFlag(key); ok {
		return false
	}
	def := reflect.New(field.Type()).Elem()
	if v, ok := conf.DefaultFlagMap[key]; ok && v != nil {
		if err := setFieldText(def, key, fmt.Sprintf("%v", v)); err != nil {
			return false
		}
	}
	return reflect.DeepEqual(field.Interface(), def.Interface())
}

// orchestratorSecret is the cache entry of a block's secret: decrypted, its ciphertext kept.
func orchestratorSecret(conf *Config, key, raw string) Secret {
	s := Secret{Value: raw}
	if strings.Contains(raw, "hash_") {
		s.Crypted = raw
	}
	s.Value = conf.DecryptSecretValue(key, raw)
	return s
}

// IsInstanceDefaultKey: key, set in the [Default] section of a configuration file, is the
// instance's default for its clusters, never a pin of each cluster's own value (#2657): a
// cluster's prov-orchestrator is the cluster's choice (its creation, its Configs page), saved
// with the cluster and kept over the [Default] value at load. The [Default] value stays
// immutable for the instance (T16: the default of new clusters); a cluster's own section in a
// configuration file, the command line or the environment of the cluster still pin it.
func IsInstanceDefaultKey(key string) bool {
	return key == "prov-orchestrator"
}

// ClusterImmutableFromDefault is a copy of the instance's immutable map for a cluster: the
// instance-default keys (IsInstanceDefaultKey) are left out, so the cluster's own value wins.
func ClusterImmutableFromDefault(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		if !IsInstanceDefaultKey(k) {
			out[k] = v
		}
	}
	return out
}

// IsOrchestratorTypeEntry: b is a type's own entry, named after its type (#2657): the instance's
// settings for that type, which every cluster of the type inherits. Another block is an extra
// instance of its type (opensvc-bis, a remote site).
func IsOrchestratorTypeEntry(b *OrchestratorConfig) bool {
	return b != nil && b.Name == b.Type && IsOrchestratorType(b.Name)
}

// OrchestratorKeyText is the value of the orchestrator key on conf as text, a secret
// decrypted: for a comparison or a block built from conf, never for an answer or a log (F10).
func (conf *Config) OrchestratorKeyText(key string) string {
	f, ok := orchestratorFieldOf(key)
	if !ok || f.twin < 0 {
		return ""
	}
	if f.secret {
		return conf.GetDecryptedValue(key)
	}
	return fmt.Sprintf("%v", reflect.ValueOf(conf).Elem().Field(f.twin).Interface())
}
