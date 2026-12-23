// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"fmt"
	"strconv"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	kclient "k8s.io/client-go/kubernetes"
)

// The proxy services: ProxySQL, HAProxy and MaxScale Deployments, PVCs and Services, translated
// from the proxy's description.
//
// Section 6 item 3: a Kubernetes proxy gets no resources and no placement (the description's
// Resources and Placement are not rendered) and no start or stop timeout. Section 6 item 4: the
// sharding proxy and Sphinx are not supported (UnsupportedProxyTypeErr), as there is no
// Kubernetes app backend. Section 6 item 6: the proxies' container capabilities
// (Proxy.Container) are OpenSVC shaped, so their images, commands and ports are rendered here per
// type, from the settings and the description's ports.

// DockerParityUlimitShellPrefix caps RLIMIT_NOFILE to plain "docker run"'s own default (soft
// 1024 / hard 1048576), which OpenSVC's containers get for free. Some runtimes (observed on
// kind/containerd) instead hand pods an inflated default (~1 billion), which hangs HAProxy's
// external-check fork path until timeout.
func DockerParityUlimitShellPrefix() string {
	return "ulimit -Sn 1024; ulimit -Hn 1048576; "
}

func ProxyDeploymentName(clusterName, proxyName string) string {
	return clusterName + "-" + proxyName + "-deployment"
}

// LegacyProxyDeploymentName is the pre-per-proxy-naming shared Deployment; never auto-deleted
// since no single proxy can prove it owns it.
func LegacyProxyDeploymentName(clusterName string) string {
	return clusterName + "-deployment"
}

// ProxyServiceName must equal the proxy's name: proxy constructors build the prov-net-cni DNS
// host as "<proxy-name>.<namespace>.svc.<cluster-domain>".
func ProxyServiceName(d orchestrators.ServiceDescription) string {
	return d.Name
}

// ProxyServiceNameErrs validates the proxy's name against Kubernetes' actual Service name
// constraint (RFC 1035 label: lowercase alphanumeric or '-', starting with a letter, no dots) --
// stricter than the RFC 1123 subdomain Deployment/PVC names accept, which does allow dots.
// ProxyServiceName must equal the name unchanged for prov-net-cni's DNS host derivation to
// resolve, so an invalid name can only be reported here, not silently sanitized to a different
// value that would then disagree with that DNS host. Checked up front in ProvisionProxy, before
// any Create() call, so a literal IP address or dotted hostname in haproxy-servers/proxysql-servers
// (a normal, pre-existing config on non-Kubernetes orchestrators) fails clearly instead of leaving
// a Deployment/PVC provisioned with no Service after an opaque Kubernetes API validation error.
func ProxyServiceNameErrs(d orchestrators.ServiceDescription) []string {
	return validation.IsDNS1035Label(d.Name)
}

// ProxyTypeLabel records which proxy type owns a Deployment/Service/PVC, since their names are
// keyed on proxy name alone -- two different-type proxies may share a name (a normal setup
// outside Kubernetes, e.g. same host / different write ports), so ProxyNameOwnedByDifferentType
// below needs this label to detect the case here, where it actually does collide.
const ProxyTypeLabel = "proxy-type"

// ProxyNameCollision is ProxyNameOwnedByDifferentType's result: which object the colliding name
// was found on, and which proxy type owns it.
type ProxyNameCollision struct {
	OwnerType  string
	ObjectKind string // "Deployment", "Service", or "PVC"
	ObjectName string
}

// RecoveryHint explains, in terms specific to ObjectKind, what an operator needs to do before
// this name can be reused for a different proxy type.
func (c *ProxyNameCollision) RecoveryHint(namespace string) string {
	if c.ObjectKind == "PVC" {
		return fmt.Sprintf("this looks like a retained PVC left behind by an unprovisioned %s proxy -- if you intend to reuse this name for a different proxy type, delete it first: kubectl delete pvc %s -n %s",
			c.OwnerType, c.ObjectName, namespace)
	}
	return fmt.Sprintf("unprovision the existing %s proxy first, or use a distinct name for this one", c.OwnerType)
}

// ProxyNameOwnedByDifferentType reports whether the proxy's own Deployment, Service, and/or PVC
// names already belong to a different proxy type in this namespace. Without this check,
// ProvisionProxy would hit AlreadyExists on the Create() calls below and -- correctly, in the
// ordinary same-type reprovision case -- treat that as an idempotent success, so a second,
// different-type proxy sharing a name would silently never get a running Pod. The PVC check
// specifically covers a sequence Deployment/Service alone can't: provision type A, unprovision it
// (PVC deliberately retained), then provision type B under the same name -- Deployment/Service
// are gone, so only the PVC's own label still proves the name was already used.
//
// Known limitation: detection is label-only (ProxyTypeLabel), which this function can only see
// on objects created by this same code. Per-proxy object naming has no earlier history that
// shipped without the label, so there is no real upgrade path with pre-existing unlabeled objects
// today -- but an operator-created Deployment/Service with a colliding name and no label would
// still pass through undetected. Deliberately not inferring ownership from anything else (e.g.
// container image) instead: an image is expected to legitimately change across a same-type
// reprovision (a version bump), so comparing it would produce false-positive collisions on an
// ordinary upgrade -- worse than the gap it would close.
//
// A Get() failure other than NotFound (RBAC, a transient API error, ...) is returned as a real
// error rather than silently treated as "no collision": letting provisioning proceed past an
// unreadable object reopens the same AlreadyExists-treated-as-idempotent-success gap this
// function exists to close. A nil *ProxyNameCollision means no collision.
func (b *Backend) ProxyNameOwnedByDifferentType(client kclient.Interface, d orchestrators.ServiceDescription) (*ProxyNameCollision, error) {
	ns := b.Settings.Namespace
	proxyType := d.Proxy.Type
	depName := ProxyDeploymentName(ns, d.Name)
	dep, depErr := client.AppsV1().Deployments(ns).Get(context.TODO(), depName, metav1.GetOptions{})
	switch {
	case depErr == nil:
		if t := dep.Labels[ProxyTypeLabel]; t != "" && t != proxyType {
			return &ProxyNameCollision{OwnerType: t, ObjectKind: "Deployment", ObjectName: depName}, nil
		}
	case !apierrors.IsNotFound(depErr):
		return nil, fmt.Errorf("cannot check Deployment %q for a proxy-type collision: %s", depName, depErr)
	}

	svcName := ProxyServiceName(d)
	svc, svcErr := client.CoreV1().Services(ns).Get(context.TODO(), svcName, metav1.GetOptions{})
	switch {
	case svcErr == nil:
		if t := svc.Labels[ProxyTypeLabel]; t != "" && t != proxyType {
			return &ProxyNameCollision{OwnerType: t, ObjectKind: "Service", ObjectName: svcName}, nil
		}
	case !apierrors.IsNotFound(svcErr):
		return nil, fmt.Errorf("cannot check Service %q for a proxy-type collision: %s", svcName, svcErr)
	}

	pvcName := ProxyPVCName(ns, d.Name)
	pvc, pvcErr := client.CoreV1().PersistentVolumeClaims(ns).Get(context.TODO(), pvcName, metav1.GetOptions{})
	switch {
	case pvcErr == nil:
		if t := pvc.Labels[ProxyTypeLabel]; t != "" && t != proxyType {
			return &ProxyNameCollision{OwnerType: t, ObjectKind: "PVC", ObjectName: pvcName}, nil
		}
	case !apierrors.IsNotFound(pvcErr):
		return nil, fmt.Errorf("cannot check PVC %q for a proxy-type collision: %s", pvcName, pvcErr)
	}

	return nil, nil
}

// SupportedProxyTypes are the proxies Kubernetes provisions (section 6 item 4: not the sharding
// proxy nor Sphinx).
var SupportedProxyTypes = []string{config.ConstProxySqlproxy, config.ConstProxyHaproxy, config.ConstProxyMaxscale}

func UnsupportedProxyTypeErr(proxyType string) error {
	return fmt.Errorf("Kubernetes proxy provisioning does not support proxy type %q yet (only %q are implemented)", proxyType, SupportedProxyTypes)
}

// ProxyImage is the proxy type's image from the settings (section 6 item 6).
func (b *Backend) ProxyImage(d orchestrators.ServiceDescription) (string, error) {
	switch d.Proxy.Type {
	case config.ConstProxySqlproxy:
		return b.Settings.ProxysqlImage, nil
	case config.ConstProxyHaproxy:
		return b.Settings.HaproxyImage, nil
	case config.ConstProxyMaxscale:
		return b.Settings.MaxscaleImage, nil
	default:
		return "", UnsupportedProxyTypeErr(d.Proxy.Type)
	}
}

// ProxyPortSpec is orchestrator-agnostic (name/protocol/port number); ProxyContainerPorts and
// ProxyServicePorts each map it onto their own k8s API type so the per-type port list
// (admin/sql/write/read/stat) is defined exactly once instead of hand-duplicated in two switches
// that could silently drift apart.
type ProxyPortSpec struct {
	Name     string
	Protocol apiv1.Protocol
	Port     int32
}

// ProxyPortSpecs is the per-type port list of the proxy described by d.
func (b *Backend) ProxyPortSpecs(d orchestrators.ServiceDescription) ([]ProxyPortSpec, error) {
	px := d.Proxy
	s := b.Settings
	switch px.Type {
	case config.ConstProxySqlproxy:
		adminPort, err := strconv.Atoi(px.Port)
		if err != nil {
			return nil, fmt.Errorf("invalid ProxySQL admin port %q: %s", px.Port, err)
		}
		return []ProxyPortSpec{
			{Name: "admin", Protocol: apiv1.ProtocolTCP, Port: int32(adminPort)},
			{Name: "sql", Protocol: apiv1.ProtocolTCP, Port: int32(px.WritePort)},
		}, nil
	case config.ConstProxyHaproxy:
		adminPort, err := strconv.Atoi(px.Port)
		if err != nil {
			return nil, fmt.Errorf("invalid HAProxy runtime API port %q: %s", px.Port, err)
		}
		return []ProxyPortSpec{
			{Name: "admin", Protocol: apiv1.ProtocolTCP, Port: int32(adminPort)},
			{Name: "write", Protocol: apiv1.ProtocolTCP, Port: int32(px.WritePort)},
			{Name: "read", Protocol: apiv1.ProtocolTCP, Port: int32(px.ReadPort)},
			{Name: "stat", Protocol: apiv1.ProtocolTCP, Port: int32(s.HaproxyStatPort)},
		}, nil
	case config.ConstProxyMaxscale:
		// maxscale-mode (legacy/pinloki config syntax) and maxscale-rest-api (REST vs MaxAdmin
		// client protocol) are independent settings -- but a pinloki config never generates a
		// MaxAdmin ("CLI") listener, so pinloki + maxscale-rest-api=false would otherwise produce a
		// Service exposing an admin port nothing is listening on. Checked here, before any
		// Kubernetes object is created, since this is the single source both ProxyContainerPorts
		// and ProxyServicePorts derive from.
		usesPinloki := s.MaxscalePinloki
		var adminPort int
		if s.MaxscaleRestAPI {
			adminPort = s.MaxscaleRestPort
		} else {
			if usesPinloki {
				return nil, fmt.Errorf("MaxScale is configured for pinloki-mode config (maxscale-mode=%q, image %q) but maxscale-rest-api is disabled: pinloki configs provide no MaxAdmin listener, so enable maxscale-rest-api or switch maxscale-mode to legacy", s.MaxscaleMode, s.MaxscaleImage)
			}
			var err error
			adminPort, err = strconv.Atoi(px.Port)
			if err != nil {
				return nil, fmt.Errorf("invalid MaxScale MaxAdmin port %q: %s", px.Port, err)
			}
		}
		specs := []ProxyPortSpec{
			{Name: "admin", Protocol: apiv1.ProtocolTCP, Port: int32(adminPort)},
			{Name: "write", Protocol: apiv1.ProtocolTCP, Port: int32(px.WritePort)},
			{Name: "rw-split", Protocol: apiv1.ProtocolTCP, Port: int32(px.ReadWritePort)},
			{Name: "binlog", Protocol: apiv1.ProtocolTCP, Port: int32(s.MaxscaleBinlogPort)},
		}
		// Side-effect-free equivalent of MaxScale's MaxscaleUsesMaxinfo (plugins/proxies/maxscale):
		// that method also raises WARN0211, which this pure port-spec builder must not do. Pinloki
		// dropped the maxinfo HTTP plugin entirely, so the port is simply omitted -- not a
		// provisioning failure -- leaving admin/write/rw-split/binlog intact and REST monitoring
		// unaffected.
		if s.MaxscaleGetInfoMethod == "maxinfo" && !usesPinloki {
			specs = append(specs, ProxyPortSpec{Name: "maxinfo", Protocol: apiv1.ProtocolTCP, Port: int32(s.MaxscaleMaxinfoPort)})
		}
		return specs, nil
	default:
		return nil, UnsupportedProxyTypeErr(px.Type)
	}
}

func (b *Backend) ProxyContainerPorts(d orchestrators.ServiceDescription) ([]apiv1.ContainerPort, error) {
	specs, err := b.ProxyPortSpecs(d)
	if err != nil {
		return nil, err
	}
	ports := make([]apiv1.ContainerPort, len(specs))
	for i, s := range specs {
		ports[i] = apiv1.ContainerPort{Name: s.Name, Protocol: s.Protocol, ContainerPort: s.Port}
	}
	return ports, nil
}

func (b *Backend) ProxyServicePorts(d orchestrators.ServiceDescription) ([]apiv1.ServicePort, error) {
	specs, err := b.ProxyPortSpecs(d)
	if err != nil {
		return nil, err
	}
	ports := make([]apiv1.ServicePort, len(specs))
	for i, s := range specs {
		ports[i] = apiv1.ServicePort{Name: s.Name, Protocol: s.Protocol, Port: s.Port}
	}
	return ports, nil
}

// ProxyTypeHasPersistentStorage reports whether the proxy type gets a PVC, a bootstrap init
// container, and a custom startup command.
func ProxyTypeHasPersistentStorage(proxyType string) bool {
	return proxyType == config.ConstProxySqlproxy || proxyType == config.ConstProxyHaproxy || proxyType == config.ConstProxyMaxscale
}

func ProxyPVCName(clusterName, proxyName string) string {
	return clusterName + "-" + proxyName + "-claim"
}

// ProxyVolumeName mirrors DatabaseVolumeName for the proxy side. Just the Pod-internal
// identifier linking this one Volume to its VolumeMounts -- not a globally-unique object name
// like the PVC's own (ProxyPVCName), so it doesn't need the cluster name too.
func ProxyVolumeName(proxyName string) string {
	return proxyName + "-data"
}

// ProxyPVC is sized from prov-proxy-disk-size (DiskQuantity), falling back to the setting
// default (config.DefaultProvDiskSize, 20G = 20Gi) if unusable.
func (b *Backend) ProxyPVC(d orchestrators.ServiceDescription) *apiv1.PersistentVolumeClaim {
	size := b.DiskQuantityOrDefault("prov-proxy-disk-size", b.Settings.ProxyDiskSize)
	pvc := &apiv1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:   ProxyPVCName(b.Settings.Namespace, d.Name),
			Labels: map[string]string{ProxyTypeLabel: d.Proxy.Type},
		},
		Spec: apiv1.PersistentVolumeClaimSpec{
			AccessModes: []apiv1.PersistentVolumeAccessMode{
				apiv1.ReadWriteOnce,
			},
			Resources: apiv1.VolumeResourceRequirements{
				Requests: apiv1.ResourceList{
					apiv1.ResourceName(apiv1.ResourceStorage): size,
				},
			},
		},
	}
	if b.Settings.ProxyStorageClass != "" {
		storageClass := b.Settings.ProxyStorageClass
		pvc.Spec.StorageClassName = &storageClass
	}
	return pvc
}

// ProxyConfPersistSubPath is a subPath mount for /etc/proxysql, alongside the PVC's full mount
// at /var/lib/proxysql, so a failed config fetch still has the last successful boot's config to
// fall back to.
const ProxyConfPersistSubPath = ".system/etc-proxysql"

// ProxySSLPersistSubPath mounts /etc/ssl separately from ProxyConfPersistSubPath:
// proxysql.cnf's ssl_p2s_* directives resolve CONFDIR to "/etc" on Kubernetes, so the certs must
// land at /etc/ssl/*.pem, not the /etc/proxysql/ssl/*.pem path the configurator stages them at.
const ProxySSLPersistSubPath = ".system/etc-ssl-proxysql"

// HaproxyConfPersistSubPath mounts /usr/local/etc/haproxy, where the haproxytech/haproxy-alpine
// image's default entrypoint reads haproxy.cfg from. HAProxy's SSL certs are staged under
// etc/haproxy/ssl/ in the tarball, inside this same directory, so no second SSL mount is needed.
const HaproxyConfPersistSubPath = ".system/etc-haproxy"

// MaxscaleConfPersistSubPath persists a whole directory (mounted at MaxscaleConfPersistDir), not
// /etc/maxscale.cnf directly: a subPath mount straight onto a single, not-yet-existing file fails
// on kubelet ("not a directory"), the same limitation HAProxy's checkmaster/checkslave hit. The
// main container's Command copies the persisted file over /etc/maxscale.cnf before exec'ing the
// real entrypoint.
const MaxscaleConfPersistSubPath = ".system/etc-maxscale-cnf"

// MaxscaleConfPersistDir is where MaxscaleConfPersistSubPath is mounted; the persisted config
// lands at MaxscaleConfPersistDir + "/maxscale.cnf".
const MaxscaleConfPersistDir = "/etc/maxscale-persist"

// MaxscaleCachePersistSubPath persists /var/cache/maxscale: the binlogrouter service is always
// generated regardless of MxsBinlogOn, so this is always mounted rather than gated on it.
const MaxscaleCachePersistSubPath = ".system/var-cache-maxscale"

// ProxyFetchConfigCmds builds the need-fetch/remote-fetch wget commands shared by every proxy
// family's bootstrap init container; only what each family does with the fetched tarball differs.
func (b *Backend) ProxyFetchConfigCmds(d orchestrators.ServiceDescription) (needFetchCmd string, remoteFetchCmd string, initEnv []apiv1.EnvVar) {
	base, noCheckCert := b.fetchBase()
	authHeader := ""
	if b.Settings.AuthHeader {
		authHeader = " --header=\"Authorization: Basic $" + SecretKeyAPIAuthHeader + "\""
	}

	// The proxy is found by host+port, not name, so the fetch target must use those too.
	remoteFetchCmd = "wget" + noCheckCert + " -T 8 -qO /tmp/config.tar.gz" + authHeader + " " + base + "/api/clusters/" + b.Settings.Namespace + "/servers/" + d.Host + "/" + d.Proxy.Port + "/config"
	needFetchCmd = "wget" + noCheckCert + " -T 8 -qO /dev/null" + authHeader + " " + base + "/api/clusters/" + b.Settings.Namespace + "/servers/" + d.Host + "/" + d.Proxy.Port + "/need-config-fetch"
	initEnv = b.authHeaderEnv()
	return
}

// ProxysqlBootstrapCommand builds the init container's fetch-and-apply command for ProxySQL:
// only on a successful fetch and extract does the persisted config/data get replaced, so a
// failure leaves the last successful boot's config untouched.
func (b *Backend) ProxysqlBootstrapCommand(d orchestrators.ServiceDescription) ([]string, []apiv1.EnvVar) {
	needFetchCmd, remoteFetchCmd, initEnv := b.ProxyFetchConfigCmds(d)

	applyConfig := "if " + needFetchCmd + " 2>/dev/null; then " +
		"if " + remoteFetchCmd + " 2>/dev/null; then " +
		"if tar xzf /tmp/config.tar.gz -C /tmp/cfg 2>/dev/null; then " +
		"cp /tmp/cfg/etc/proxysql/proxysql.cnf /etc/proxysql/proxysql.cnf 2>/dev/null; " +
		"cp /tmp/cfg/data/*.pem /var/lib/proxysql/ 2>/dev/null; " +
		// proxysql.cnf's ssl_p2s_* directives expect /etc/ssl/*.pem, not the tarball's
		// etc/proxysql/ssl/ staging path.
		"cp /tmp/cfg/etc/proxysql/ssl/*.pem /etc/ssl/ 2>/dev/null; " +
		"fi; fi; fi"

	cmd := []string{
		"sh", "-c",
		"mkdir -p /tmp/cfg /etc/proxysql /var/lib/proxysql /etc/ssl ; MKDIR_STATUS=$? ; " +
			applyConfig +
			" ; exit \"$MKDIR_STATUS\"",
	}
	return cmd, initEnv
}

// HaproxyBootstrapCommand copies the fetched tarball's etc/haproxy/ tree and init/checkmaster,
// init/checkslave into the persistent mount, chmod'd executable. checkmaster/checkslave land under
// /usr/local/etc/haproxy here, not at /usr/bin -- for haproxy-mode=externalcheck, the container's
// Command copies them into /usr/bin from there before exec'ing haproxy, since Kubernetes has no
// safe subPath mount to a single file that doesn't already exist in the image. The scripts are
// still staged here unconditionally regardless of mode, matching the proxy's config tarball,
// which doesn't vary by haproxy-mode either.
func (b *Backend) HaproxyBootstrapCommand(d orchestrators.ServiceDescription) ([]string, []apiv1.EnvVar) {
	needFetchCmd, remoteFetchCmd, initEnv := b.ProxyFetchConfigCmds(d)

	applyConfig := "if " + needFetchCmd + " 2>/dev/null; then " +
		"if " + remoteFetchCmd + " 2>/dev/null; then " +
		"if tar xzf /tmp/config.tar.gz -C /tmp/cfg 2>/dev/null; then " +
		"cp -r /tmp/cfg/etc/haproxy/. /usr/local/etc/haproxy/ 2>/dev/null; " +
		"cp /tmp/cfg/init/checkmaster /usr/local/etc/haproxy/checkmaster 2>/dev/null; " +
		"cp /tmp/cfg/init/checkslave /usr/local/etc/haproxy/checkslave 2>/dev/null; " +
		"chmod +x /usr/local/etc/haproxy/checkmaster /usr/local/etc/haproxy/checkslave 2>/dev/null; " +
		"fi; fi; fi"

	cmd := []string{
		"sh", "-c",
		"mkdir -p /tmp/cfg /usr/local/etc/haproxy ; MKDIR_STATUS=$? ; " +
			applyConfig +
			" ; exit \"$MKDIR_STATUS\"",
	}
	return cmd, initEnv
}

// MaxscaleBootstrapCommand fetches and stages MaxScale's config, selecting the legacy or pinloki
// source file per the settings' MaxscalePinloki (the same selection as on the OpenSVC side). The
// final cp+mv step is atomic: cp writes to a .tmp file in the same directory as the persisted
// config, and only a successful cp is followed by "mv -f" onto the real file -- so a failed
// need-config-fetch, remote fetch, tar extraction, missing source file, or failed copy all leave
// the previous known-good maxscale.cnf completely untouched, and a partially-written .tmp file is
// never mistaken for the active config (mv only ever promotes a fully-written one). No SSL copy
// step: none of the generated maxscale.cnf/maxscale-pinloki.cnf variants reference the ssl/*.pem
// files the configurator stages for every proxy family, so mounting/copying them here would be
// dead weight.
func (b *Backend) MaxscaleBootstrapCommand(d orchestrators.ServiceDescription) ([]string, []apiv1.EnvVar) {
	needFetchCmd, remoteFetchCmd, initEnv := b.ProxyFetchConfigCmds(d)

	sourceFile := "maxscale.cnf"
	if b.Settings.MaxscalePinloki {
		sourceFile = "maxscale-pinloki.cnf"
	}
	persistedFile := MaxscaleConfPersistDir + "/maxscale.cnf"
	tmpFile := persistedFile + ".tmp"

	applyConfig := "if " + needFetchCmd + " 2>/dev/null; then " +
		"if " + remoteFetchCmd + " 2>/dev/null; then " +
		"if tar xzf /tmp/config.tar.gz -C /tmp/cfg 2>/dev/null; then " +
		"if [ -f /tmp/cfg/etc/maxscale/" + sourceFile + " ]; then " +
		"if cp /tmp/cfg/etc/maxscale/" + sourceFile + " " + tmpFile + " 2>/dev/null; then " +
		"mv -f " + tmpFile + " " + persistedFile + " 2>/dev/null; " +
		"fi; fi; fi; fi; fi"

	cmd := []string{
		"sh", "-c",
		"mkdir -p /tmp/cfg " + MaxscaleConfPersistDir + " /var/cache/maxscale ; MKDIR_STATUS=$? ; " +
			applyConfig +
			" ; exit \"$MKDIR_STATUS\"",
	}
	return cmd, initEnv
}

// maxscaleContainerSpec fills in MaxScale's persistent-storage mounts and mode-specific startup
// command on container, and returns the bootstrap init container's command/env. See
// ProxyDeployment.
//
// Legacy and pinloki need different startup behavior because the images behave differently, not
// because of the config syntax itself: pinloki-era images (e.g. mariadb/maxscale:23.08) have a
// live-confirmed entrypoint bug where a bare "rsyslogd" call never daemonizes and hangs startup
// before maxscale-start ever runs -- harmless to skip since MaxScale itself logs via maxlog, not
// syslog. Legacy images don't carry that bug, so their normal docker-entrypoint.sh is used
// unchanged. Pinloki's shell must stay alive as PID 1 (the trap + "wait" pattern) so a Kubernetes
// TERM to the container reaches the trap and shuts MaxScale down gracefully via monit instead of
// killing it out from under a supervised process; an exec here would replace the shell and drop
// that trap.
func (b *Backend) maxscaleContainerSpec(d orchestrators.ServiceDescription, container *apiv1.Container, volumeName string) (mounts []apiv1.VolumeMount, initCmd []string, initEnv []apiv1.EnvVar) {
	mounts = []apiv1.VolumeMount{
		{
			Name:      volumeName,
			MountPath: MaxscaleConfPersistDir,
			SubPath:   MaxscaleConfPersistSubPath,
		},
		{
			Name:      volumeName,
			MountPath: "/var/cache/maxscale",
			SubPath:   MaxscaleCachePersistSubPath,
		},
	}

	copyPersistedConfig := "cp " + MaxscaleConfPersistDir + "/maxscale.cnf /etc/maxscale.cnf 2>/dev/null; "
	if b.Settings.MaxscalePinloki {
		container.Command = []string{
			"sh", "-c",
			copyPersistedConfig +
				"rm -f /var/run/*.pid; " +
				"chown -R maxscale:maxscale /var/lib/maxscale; " +
				"trap '/usr/bin/monit unmonitor all; /usr/bin/maxscale-stop; /usr/bin/monit quit' TERM; " +
				"maxscale-start && monit -I & " +
				"wait",
		}
	} else {
		container.Command = []string{
			"sh", "-c",
			copyPersistedConfig +
				"exec /usr/bin/docker-entrypoint.sh /bin/sh -c \"maxscale-start && monit -I\"",
		}
	}

	initCmd, initEnv = b.MaxscaleBootstrapCommand(d)
	return
}

// proxysqlContainerSpec fills in ProxySQL's persistent-storage mounts and startup command on
// container, and returns the bootstrap init container's command/env. See ProxyDeployment.
func (b *Backend) proxysqlContainerSpec(d orchestrators.ServiceDescription, container *apiv1.Container, volumeName string) (mounts []apiv1.VolumeMount, initCmd []string, initEnv []apiv1.EnvVar) {
	mounts = []apiv1.VolumeMount{
		{
			Name:      volumeName,
			MountPath: "/var/lib/proxysql",
		},
		{
			Name:      volumeName,
			MountPath: "/etc/proxysql",
			SubPath:   ProxyConfPersistSubPath,
		},
		{
			Name:      volumeName,
			MountPath: "/etc/ssl",
			SubPath:   ProxySSLPersistSubPath,
		},
	}
	// --initial re-derives ProxySQL's SQLite admin database from proxysql.cnf on every start, so a
	// stale proxysql.db from a previous boot never takes precedence over the fetched config.
	container.Command = []string{
		"sh", "-c",
		DockerParityUlimitShellPrefix() +
			"exec proxysql --initial -f -c /etc/proxysql/proxysql.cnf",
	}
	initCmd, initEnv = b.ProxysqlBootstrapCommand(d)
	return
}

// haproxyContainerSpec fills in HAProxy's persistent-storage mounts and startup command on
// container, and returns the bootstrap init container's command/env. See ProxyDeployment.
func (b *Backend) haproxyContainerSpec(d orchestrators.ServiceDescription, container *apiv1.Container, volumeName string) (mounts []apiv1.VolumeMount, initCmd []string, initEnv []apiv1.EnvVar) {
	mounts = []apiv1.VolumeMount{
		{
			Name:      volumeName,
			MountPath: "/usr/local/etc/haproxy",
			SubPath:   HaproxyConfPersistSubPath,
		},
	}
	// externalcheck needs an explicit Command (checkmaster/checkslave copied to /usr/bin, "-db"
	// passed explicitly) and RunAsUser=0 (the Debian haproxy:<tag> image drops to uid 99, unlike
	// haproxytech/haproxy-alpine's root default) -- see
	// doc/implementation/cluster/KUBERNETES_PROVISIONING.md. standby and runtimeapi both fall
	// through to the image's default entrypoint against the fetched haproxy.cfg.
	if b.Settings.HaproxyMode == "externalcheck" {
		runAsRoot := int64(0)
		container.SecurityContext = &apiv1.SecurityContext{RunAsUser: &runAsRoot}
		container.Command = []string{
			"sh", "-c",
			"cp /usr/local/etc/haproxy/checkmaster /usr/bin/checkmaster 2>/dev/null; " +
				"cp /usr/local/etc/haproxy/checkslave /usr/bin/checkslave 2>/dev/null; " +
				"chmod +x /usr/bin/checkmaster /usr/bin/checkslave 2>/dev/null; " +
				DockerParityUlimitShellPrefix() +
				"exec haproxy -W -db -f /usr/local/etc/haproxy/haproxy_check.cfg",
		}
	}
	initCmd, initEnv = b.HaproxyBootstrapCommand(d)
	return
}

// ProxyDeployment is a pure builder, returning before any Kubernetes object is touched when the
// proxy type isn't supported.
func (b *Backend) ProxyDeployment(d orchestrators.ServiceDescription) (*appsv1.Deployment, error) {
	image, err := b.ProxyImage(d)
	if err != nil {
		return nil, err
	}
	ports, err := b.ProxyContainerPorts(d)
	if err != nil {
		return nil, err
	}

	container := apiv1.Container{
		Name:            d.Name,
		Image:           image,
		ImagePullPolicy: b.ImagePullPolicy(),
		Ports:           ports,
	}
	var initContainers []apiv1.Container
	var volumes []apiv1.Volume

	if ProxyTypeHasPersistentStorage(d.Proxy.Type) {
		volumeName := ProxyVolumeName(d.Name)
		volumes = []apiv1.Volume{
			{
				Name: volumeName,
				VolumeSource: apiv1.VolumeSource{
					PersistentVolumeClaim: &apiv1.PersistentVolumeClaimVolumeSource{
						ClaimName: ProxyPVCName(b.Settings.Namespace, d.Name),
					},
				},
			},
		}

		var mounts []apiv1.VolumeMount
		var initCmd []string
		var initEnv []apiv1.EnvVar

		switch d.Proxy.Type {
		case config.ConstProxySqlproxy:
			mounts, initCmd, initEnv = b.proxysqlContainerSpec(d, &container, volumeName)
		case config.ConstProxyHaproxy:
			mounts, initCmd, initEnv = b.haproxyContainerSpec(d, &container, volumeName)
		case config.ConstProxyMaxscale:
			mounts, initCmd, initEnv = b.maxscaleContainerSpec(d, &container, volumeName)
		}

		container.VolumeMounts = mounts
		initContainers = []apiv1.Container{
			{
				Name:         d.Name + "-init",
				Image:        "alpine",
				Command:      initCmd,
				Env:          initEnv,
				VolumeMounts: mounts,
			},
		}
	}

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:   ProxyDeploymentName(b.Settings.Namespace, d.Name),
			Labels: map[string]string{ProxyTypeLabel: d.Proxy.Type},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": "repication-manager",
					"tag": d.Name,
				},
			},
			Template: apiv1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app": "repication-manager",
						"tag": d.Name,
					},
				},
				Spec: apiv1.PodSpec{
					InitContainers: initContainers,
					Containers:     []apiv1.Container{container},
					Volumes:        volumes,
				},
			},
		},
	}, nil
}

func (b *Backend) ProxyService(d orchestrators.ServiceDescription) (*apiv1.Service, error) {
	ports, err := b.ProxyServicePorts(d)
	if err != nil {
		return nil, err
	}
	return &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:   ProxyServiceName(d),
			Labels: map[string]string{ProxyTypeLabel: d.Proxy.Type},
		},
		Spec: apiv1.ServiceSpec{
			Ports: ports,
			Selector: map[string]string{
				"app": "repication-manager",
				"tag": d.Name,
			},
		},
	}, nil
}

// WarnIfLegacyProxyDeploymentExists never deletes, only warns: its selector also label-matches
// new per-proxy Deployments' pods, so no single-proxy operation can prove it's safe to remove.
func (b *Backend) WarnIfLegacyProxyDeploymentExists(client kclient.Interface) {
	name := LegacyProxyDeploymentName(b.Settings.Namespace)
	if _, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(context.TODO(), name, metav1.GetOptions{}); err == nil {
		b.Log(config.LvlWarn,
			"Legacy Kubernetes proxy deployment %s still exists alongside per-proxy deployments — see doc/implementation/cluster/KUBERNETES_PROVISIONING.md for manual migration steps", name)
	}
}

// ProxyNameError is the refusal of a proxy name that is not a Service name; the caller reports
// it (ERR00110) before anything is created.
type ProxyNameError struct{ Errs []string }

func (e *ProxyNameError) Error() string {
	return fmt.Sprintf("invalid Kubernetes Service name: %v", e.Errs)
}

// ProxyCollisionError is a proxy name another proxy type owns; the caller reports it (ERR00109)
// before anything is created.
type ProxyCollisionError struct{ Collision *ProxyNameCollision }

func (e *ProxyCollisionError) Error() string {
	return fmt.Sprintf("proxy name owned by a %s %s %s", e.Collision.OwnerType, e.Collision.ObjectKind, e.Collision.ObjectName)
}

// ProxyHandle is what ProvisionProxy asks the cluster for while it runs.
type ProxyHandle interface {
	// Refused turns a refusal (a *ProxyNameError or *ProxyCollisionError, returned before any
	// API write) into the reported error: its state and its log line.
	Refused(err error) error
	// PublishAuthHeader writes the API auth header into the cluster's Secret, when one is in use.
	PublishAuthHeader(client kclient.Interface) error
}

// ProvisionProxy creates the per-proxy Deployment and Service, and a PVC plus auth-header Secret
// for types with persistent storage. Ensures the Namespace itself (EnsureNamespace) rather than
// assuming DB provisioning already created it -- a proxy can be provisioned directly without a DB
// ever having been provisioned in this namespace, and OpenSVC's proxy provisioning is the parity
// reference: it never assumes DB provisioning ran either, it creates its own service and maps
// unconditionally.
//
// Also guards against a name already owned by a different proxy type
// (ProxyNameOwnedByDifferentType) before touching anything -- two different-type proxies may
// share a name (valid outside Kubernetes), so this is the point that actually knows the
// Deployment/Service names collide and must fail loudly instead of treating the second proxy's
// Create() calls as an idempotent AlreadyExists.
//
// Ordering: name validation, then the read-only collision checks and legacy warning, then the
// pure ProxyDeployment builder -- deliberately before EnsureNamespace and any Create() call.
// ProxyDeployment is where a proxy-type-specific configuration error surfaces (e.g. MaxScale's
// pinloki-without-REST combination, ProxyPortSpecs), so failing there first means an invalid
// configuration creates no Namespace, PVC, Deployment, or Service, rather than leaving a
// half-provisioned proxy behind.
func (b *Backend) ProvisionProxy(client kclient.Interface, d orchestrators.ServiceDescription, h ProxyHandle) error {
	ns := b.Settings.Namespace
	if errs := ProxyServiceNameErrs(d); len(errs) > 0 {
		return h.Refused(&ProxyNameError{Errs: errs})
	}

	collision, err := b.ProxyNameOwnedByDifferentType(client, d)
	if err != nil {
		b.Log(config.LvlErr, "Cannot check for a Kubernetes proxy name collision: %s ", err)
		return err
	}
	if collision != nil {
		return h.Refused(&ProxyCollisionError{Collision: collision})
	}

	b.WarnIfLegacyProxyDeploymentExists(client)

	deployment, err := b.ProxyDeployment(d)
	if err != nil {
		b.Log(config.LvlErr, "Cannot build Kubernetes proxy deployment: %s ", err)
		return err
	}

	b.EnsureNamespace(client, ns)

	if ProxyTypeHasPersistentStorage(d.Proxy.Type) {
		if err := h.PublishAuthHeader(client); err != nil {
			return err
		}

		pvc := b.ProxyPVC(d)
		pvcResult, pvcErr := client.CoreV1().PersistentVolumeClaims(ns).Create(context.TODO(), pvc, metav1.CreateOptions{})
		if pvcErr != nil && !apierrors.IsAlreadyExists(pvcErr) {
			b.Log(config.LvlErr, "Cannot deploy Kubernetes proxy pvc %s ", pvcErr)
			return pvcErr
		}
		if pvcErr == nil {
			b.Log(config.LvlInfo, "Created Kubernetes proxy physical volume claim %q.\n", pvcResult.GetObjectMeta().GetName())
		}
	}

	deploymentsClient := client.AppsV1().Deployments(ns)
	b.Log(config.LvlInfo, "Creating deployment...")
	result, err := deploymentsClient.Create(context.TODO(), deployment, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		b.Log(config.LvlErr, "Cannot deploy Kubernetes deployment %s ", err)
		return err
	}
	if err == nil {
		b.Log(config.LvlInfo, "Created deployment %q.\n", result.GetObjectMeta().GetName())
	}

	// Not re-checked for a type error here: ProxyDeployment already validated the type above via
	// the same ProxyImage/ProxyContainerPorts switch ProxyService's own port lookup goes through,
	// so this can only fail on a genuine builder bug.
	service, err := b.ProxyService(d)
	if err != nil {
		b.Log(config.LvlErr, "Cannot build Kubernetes proxy service: %s ", err)
		return err
	}

	servicesClient := client.CoreV1().Services(ns)
	b.Log(config.LvlInfo, "Creating service...")
	result2, err := servicesClient.Create(context.TODO(), service, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		b.Log(config.LvlErr, "Cannot deploy Kubernetes service %s ", err)
		return err
	}
	if err == nil {
		b.Log(config.LvlInfo, "Created service %q.\n", result2.GetObjectMeta().GetName())
	}
	return nil
}

// UnprovisionProxy deletes both the per-proxy Deployment and its Service, the firstErr pattern of
// UnprovisionDatabase: a Service delete failure doesn't stop the Deployment delete from being
// attempted, and either one failing (genuinely, not NotFound) is still reported. The PVC
// (ProxyPVC) is intentionally retained -- same rationale as the database PVC: deletion is
// destructive and retention semantics are an open question.
func (b *Backend) UnprovisionProxy(client kclient.Interface, d orchestrators.ServiceDescription) error {
	ns := b.Settings.Namespace
	deletePolicy := metav1.DeletePropagationForeground
	var firstErr error

	deploymentName := ProxyDeploymentName(ns, d.Name)
	if err := client.AppsV1().Deployments(ns).Delete(context.TODO(), deploymentName, metav1.DeleteOptions{
		PropagationPolicy: &deletePolicy,
	}); err != nil && !apierrors.IsNotFound(err) {
		b.Log(config.LvlErr, "Cannot delete Kubernetes deployment %s %s ", deploymentName, err)
		firstErr = err
	} else {
		b.Log(config.LvlInfo, "Deleted Kubernetes deployment %s.", deploymentName)
	}

	serviceName := ProxyServiceName(d)
	if err := client.CoreV1().Services(ns).Delete(context.TODO(), serviceName, metav1.DeleteOptions{
		PropagationPolicy: &deletePolicy,
	}); err != nil && !apierrors.IsNotFound(err) {
		b.Log(config.LvlErr, "Cannot delete Kubernetes service %s %s ", serviceName, err)
		if firstErr == nil {
			firstErr = err
		}
	} else {
		b.Log(config.LvlInfo, "Deleted Kubernetes service %s.", serviceName)
	}

	b.WarnIfLegacyProxyDeploymentExists(client)
	return firstErr
}

// StopProxyDeployment scales the per-proxy Deployment name to 0 replicas -- same scale-to-0
// pattern as StopDatabase, never the shared legacy Deployment (LegacyProxyDeploymentName).
func (b *Backend) StopProxyDeployment(client kclient.Interface, name string) error {
	patch := []byte(`{"spec":{"replicas":0}}`)
	_, err := client.AppsV1().Deployments(b.Settings.Namespace).Patch(context.TODO(), name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		b.Log(config.LvlErr, "Cannot stop proxy %s: %s ", name, err)
	}
	return err
}

// StartProxyDeployment scales the per-proxy Deployment name back to 1 replica -- idempotent,
// same as StartDatabase: a no-op if already at 1, since Start is called unconditionally
// regardless of whether Stop actually ran.
func (b *Backend) StartProxyDeployment(client kclient.Interface, name string) error {
	patch := []byte(`{"spec":{"replicas":1}}`)
	_, err := client.AppsV1().Deployments(b.Settings.Namespace).Patch(context.TODO(), name, ktypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		b.Log(config.LvlErr, "Cannot start proxy %s: %s ", name, err)
	}
	return err
}

// StartProxy and StopProxy are the lifecycle of the proxy described by d: its own Deployment,
// never the legacy shared one, and no Deployment provisioned when it is missing.
func (b *Backend) StartProxy(d orchestrators.ServiceDescription) error {
	client, err := b.Connect()
	if err != nil {
		return err
	}
	return b.StartProxyDeployment(client, ProxyDeploymentName(b.Settings.Namespace, d.Name))
}

func (b *Backend) StopProxy(d orchestrators.ServiceDescription) error {
	client, err := b.Connect()
	if err != nil {
		return err
	}
	return b.StopProxyDeployment(client, ProxyDeploymentName(b.Settings.Namespace, d.Name))
}
