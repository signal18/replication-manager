// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package kubernetes is the Kubernetes backend of the orchestrator interface: it translates the
// service description (plugins/orchestrators) into Deployments, PVCs, Services and Secrets and
// runs their lifecycle with client-go. It never reads the cluster: it gets its settings, a logger
// and a handle (doc/implementation/cluster/SERVICE_DESCRIPTION.md, section 3).
package kubernetes

import (
	"time"

	kclient "k8s.io/client-go/kubernetes"
)

// Settings are the cluster's settings the Kubernetes backend reads, copied at each call, and the
// few cluster-wide values computed from them (the DNS domain, the DR URLs, whether an API auth
// header or a jobs key is in use). Never the whole configuration, never a credential value.
type Settings struct {
	// Namespace is the cluster's namespace (the cluster's name).
	Namespace string
	// KubeConfig is the kubeconfig path (kube-config).
	KubeConfig string
	// ClusterDomain is the Kubernetes cluster DNS domain (prov-orchestrator-cluster, cluster.local
	// when unset or "local").
	ClusterDomain string
	// Domain is the per-pod domain the servers are known by (GetDomain), "" without prov-net-cni.
	Domain string
	// ImageForcePull: pull the images at each start (prov-kube-image-force-pull).
	ImageForcePull bool
	// PVCLayout is the layout a database PVC created now gets (prov-kube-pvc-layout).
	PVCLayout string
	// StorageClass and ProxyStorageClass are the PVCs' storage classes (prov-kube-storage-class,
	// prov-kube-proxy-storage-class), "" for the cluster default.
	StorageClass      string
	ProxyStorageClass string
	// DiskSize and ProxyDiskSize are the volume sizes as configured (prov-db-disk-size,
	// prov-proxy-disk-size): a repman size or a Kubernetes quantity.
	DiskSize      string
	ProxyDiskSize string
	// NetCNI: the pods get per-pod DNS through the headless Service (prov-net-cni).
	NetCNI bool
	// MonitorAddress, APIPort, HTTPPort and APIServer are how the init containers reach
	// replication-manager (monitoring-address, api-port, http-port, api-server).
	MonitorAddress string
	APIPort        string
	HTTPPort       string
	APIServer      bool
	// DRURLs are the active/standby pair's URLs, space-separated (bootstrapDRURLs), "" without.
	DRURLs string
	// APISecureConfig: the configuration routes require a login (api-credentials-secure-config);
	// AuthHeader: an API auth header is in use (APISecureConfig on); AdminConfigGrant: the admin
	// user holds the db-config-flag grant.
	APISecureConfig  bool
	AuthHeader       bool
	AdminConfigGrant bool
	// ContainerLimits: the database container carries its caps (prov-db-docker-run-args-limit).
	ContainerLimits bool
	// SystemResources: the DBU resource sensor runs (monitoring-system-resources).
	SystemResources bool
	// Memory is prov-db-memory as configured, validated by the live resize.
	Memory string
	// HaproxyMode and HaproxyStatPort (haproxy-mode, haproxy-api-stat-port... the stat port).
	HaproxyMode     string
	HaproxyStatPort int
	// The MaxScale settings: REST API on and its port, the binlog and maxinfo ports, the info
	// method, the mode, and whether the config is the pinloki one (MaxscaleUsesPinloki).
	MaxscaleRestAPI       bool
	MaxscaleRestPort      int
	MaxscaleBinlogPort    int
	MaxscaleMaxinfoPort   int
	MaxscaleGetInfoMethod string
	MaxscaleMode          string
	MaxscalePinloki       bool
	// The proxies' images: ProxySQL's resolved image, HAProxy's and MaxScale's
	// (prov-proxy-*-img). Section 6 item 6: the proxies' container capabilities are OpenSVC
	// shaped (an env key name for the image), so Kubernetes keeps its own image per type.
	ProxysqlImage string
	HaproxyImage  string
	MaxscaleImage string
}

// Backend is the Kubernetes backend for one call: its settings, the orchestrator module's
// logger, and the client seam.
type Backend struct {
	Settings Settings
	// Log is the orchestrator module's logger (keys, never values: F10).
	Log func(level string, format string, args ...interface{})
	// Client, when set, is the clientset every call uses instead of the one built from
	// KubeConfig: the seam a test injects k8s.io/client-go/kubernetes/fake through.
	Client kclient.Interface
}

// New is the backend for one call.
func New(s Settings, log func(level string, format string, args ...interface{})) *Backend {
	return &Backend{Settings: s, Log: log}
}

// APICallTimeout bounds every Kubernetes API call reachable from the monitor loop (F2: the
// perpetual-monitoring invariant outranks everything else -- a stalled API server/network
// connection must never stall ServerMonitor.Refresh() indefinitely). Generous for a
// normally-responsive in-cluster API server, far below any realistic monitoring-ticker interval.
const APICallTimeout = 5 * time.Second

func int32Ptr(i int32) *int32 { return &i }
