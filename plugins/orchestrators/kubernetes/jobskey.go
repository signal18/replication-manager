// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/plugins/orchestrators"
	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kclient "k8s.io/client-go/kubernetes"
)

// The cluster's jobs key on Kubernetes: what the OpenSVC services already do (doc/implementation/security/JOB_LOGIN.md).
// The key is derived from replication-manager's persistent key and never stored; it is delivered in the cluster's
// Secret under the same name as OpenSVC's env secret, and read by the database init container and the dbjobs sidecar
// only, from a file (not an environment variable: frozen at start, shown by `kubectl describe pod`).
const (
	// SecretKeyJobsKey is the key of the cluster's Secret (ClusterSecretName) that holds the jobs key; the monitor
	// repairs it with the other init credentials after a key rotation or a lost Secret.
	SecretKeyJobsKey = "JOBS_API_KEY"
	// JobsKeyVolumeName is the Pod volume that projects that one key, and nothing else of the Secret.
	JobsKeyVolumeName = "jobs-key"
	// JobsKeyDir is where the CLI looks for the key when $JOBS_API_KEY is empty (jobapi.JobsKeyFromEnv).
	JobsKeyDir = "/credentials"
	// InitCLIPath is where the init container keeps the CLI it logs in with.
	InitCLIPath = "/tmp/replication-manager-cli"
)

// JobsKeyInitParts are the pieces of the database init container that change when the jobs key is mapped.
type JobsKeyInitParts struct {
	// Prep gets the CLI before the authenticated fetch: the public copy of the running replication-manager, else the
	// one a previous start left on the volume. It follows a " ; " and ends with one.
	Prep string
	// Need, Fetch replace the admin-login need-config-fetch and config download: `replication-manager-cli job config`
	// asks need-config-fetch, logs in with the jobs key (a token scoped to this server) and writes the archive.
	Need, Fetch string
	// Tail keeps the CLI on the volume for the dbjobs container and the next start.
	Tail string
	// Env names the server to the CLI (no credential).
	Env []apiv1.EnvVar
}

// JobsKeyInit builds the init container's jobs-key fetch, following OpenSVC's bootstrap
// (share/dashboard/static/configurator/opensvc/bootstrap): the CLI is fetched first from the public /static route
// and must run (`version`), an unusable download leaves the previous copy, and the config is fetched with
// `replication-manager-cli job config`. serverPath and baseRef are the values the admin-login fetch uses.
// The CLI's own messages reach the container log (the surrounding `2>/dev/null` of the fetch would hide why a login
// was refused); they carry no key.
//
// `job config` asks need-config-fetch itself, which answers 500 for a server with the no-config-fetch cookie or an
// ignored one. On the service-dirs-v1 layout the first install must happen whatever that answer (#2395: nothing else
// populates /etc/mysql and the guard holds the Pod in Init otherwise), so while the volume has no usable my.cnf the
// fetch passes `--force` to the CLI, which then does not ask; a refresh asks, as the admin-login fetch does through
// its own gate. The legacy layout keeps the plain `job config`.
func (b *Backend) JobsKeyInit(port, serverPath, noCheckCert, baseRef string, layout PVCLayout) JobsKeyInitParts {
	cli := InitCLIPath
	cached := "/docker-entrypoint-initdb.d/replication-manager-cli"
	force := ""
	configArgs := ""
	if layout == LayoutServiceDirs {
		force = "FORCE= ; [ -s /etc/mysql/my.cnf ] || FORCE=--force ; "
		configArgs = "$FORCE "
	}
	return JobsKeyInitParts{
		Prep: "if wget" + noCheckCert + " -T 8 -qO " + cli + ".new " + baseRef + "/static/configurator/bin/replication-manager-cli 2>/dev/null" +
			" && chmod +x " + cli + ".new && " + cli + ".new version >/dev/null 2>&1 ; then mv " + cli + ".new " + cli +
			" ; else rm -f " + cli + ".new ; [ -x " + cached + " ] && cp " + cached + " " + cli + " 2>/dev/null ; fi ; ",
		Need:  "[ -x " + cli + " ]",
		Fetch: "{ " + force + "REPLICATION_MANAGER_URL=" + baseRef + " " + cli + " job config " + configArgs + "/tmp/config.tar.gz 2>&3 ; } 3>&2",
		Tail:  " ; [ -x " + cli + " ] && cp " + cli + " " + cached + " 2>/dev/null",
		Env: []apiv1.EnvVar{
			{Name: "REPLICATION_MANAGER_CLUSTER_NAME", Value: b.Settings.Namespace},
			{Name: "REPLICATION_MANAGER_HOST_NAME", Value: serverPath},
			{Name: "REPLICATION_MANAGER_HOST_PORT", Value: port},
		},
	}
}

// JobsKeyVolume projects the jobs key alone from the cluster's Secret: the database password and the admin login of
// the same Secret are not in the volume. A volume, not a subPath mount, so that the kubelet refreshes the file when the
// key is written again.
//
// The file is 0400 and belongs to root: restricted access comparable to OpenSVC's jobs volume (owner 99, mode 600,
// directory 700), not identical to it (a Secret file cannot belong to uid 99). It is readable by root in the two
// containers that mount it. The dbjobs container runs as root only when the identity is managed, the same rule as
// OpenSVC's; otherwise it runs as the image's own USER, which then cannot read the file, and the shared CLI uses the
// database password without a message (JobsKeyFromEnv ignores a read error). Which users can read the file differs
// between the orchestrators, so this is not claimed to behave identically for every uid: not every DBJobs
// configuration authenticates with the jobs key, and the fallback is not fail-closed. No Pod-level fsGroup (it also
// applies to the data volume) and the jobs container is not forced to root.
//
// The mode does not give the cross-container isolation OpenSVC has when the Pod shares its process namespace
// (monitoring-system-resources, ProvisionDatabase), which OpenSVC does not do: the sharing predates the key, but the
// key is one more credential reachable through it. See doc/implementation/security/JOB_LOGIN.md.
func (b *Backend) JobsKeyVolume() apiv1.Volume {
	mode := int32(0400)
	return apiv1.Volume{
		Name: JobsKeyVolumeName,
		VolumeSource: apiv1.VolumeSource{
			Secret: &apiv1.SecretVolumeSource{
				SecretName:  ClusterSecretName(b.Settings.Namespace),
				Items:       []apiv1.KeyToPath{{Key: SecretKeyJobsKey, Path: SecretKeyJobsKey}},
				DefaultMode: &mode,
			},
		},
	}
}

// AddJobsKey maps the jobs key into the two containers that log in to replication-manager as the jobs, the init
// container and the dbjobs sidecar, and into no other (the database container never sees it). Called on the finished
// Deployment, as AddXtrabackupBundle: a Deployment without the key (the description's JobsKey off) is untouched.
func (b *Backend) AddJobsKey(dep *appsv1.Deployment, d orchestrators.ServiceDescription) {
	if !d.Database.JobsKey {
		return
	}
	spec := &dep.Spec.Template.Spec
	spec.Volumes = append(spec.Volumes, b.JobsKeyVolume())
	mount := apiv1.VolumeMount{Name: JobsKeyVolumeName, MountPath: JobsKeyDir, ReadOnly: true}
	for i := range spec.InitContainers {
		if spec.InitContainers[i].Name == d.Name+"-init" {
			spec.InitContainers[i].VolumeMounts = append(spec.InitContainers[i].VolumeMounts, mount)
		}
	}
	for i := range spec.Containers {
		if spec.Containers[i].Name == d.Name+"-dbjobs" {
			spec.Containers[i].VolumeMounts = append(spec.Containers[i].VolumeMounts, mount)
		}
	}
}

// InitUsesJobsKey says whether the init container of a database Deployment logs in with the jobs key: it maps the
// jobs-key volume and fetches its config with the CLI. It reads the Deployment itself: the cluster's persistent key does
// not say which authentication an existing Deployment uses (provisioning keeps one that exists, whatever it was rendered
// with, and only a Deployment rendered by this code maps the key).
func InitUsesJobsKey(dep *appsv1.Deployment) bool {
	if dep == nil {
		return false
	}
	for _, c := range dep.Spec.Template.Spec.InitContainers {
		mounted := false
		for _, m := range c.VolumeMounts {
			mounted = mounted || m.Name == JobsKeyVolumeName
		}
		if mounted && strings.Contains(strings.Join(c.Command, " "), InitCLIPath+" job config") {
			return true
		}
	}
	return false
}

// DeploymentInEffect is the Deployment whose init container will log in: the one Create returned, or, when Create
// reported that it already exists, the existing one. nil when it cannot be read.
func (b *Backend) DeploymentInEffect(client kclient.Interface, created *appsv1.Deployment, name string, alreadyExists bool) *appsv1.Deployment {
	if !alreadyExists {
		return created
	}
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	dep, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return dep
}

// AdminGrantWarning is the warning that the admin login of the init container will be refused, or "". The admin login
// fetches the config only with the db-config-flag grant (api-credentials-secure-config): a Deployment that logs in with
// the jobs key does not need it, so it gets no warning; a Deployment that does not (a legacy one, or one rendered without
// a persistent key) keeps it. When the Deployment cannot be read the path is unknown and the warning is given as before.
func (b *Backend) AdminGrantWarning(name string, dep *appsv1.Deployment) string {
	if !b.Settings.APISecureConfig || InitUsesJobsKey(dep) {
		return ""
	}
	if b.Settings.AdminConfigGrant {
		return ""
	}
	return fmt.Sprintf("api-credentials-secure-config is enabled but the admin user lacks the db-config-flag grant: the Kubernetes DB init-container config fetch will get HTTP 403, so %s will not bootstrap", name)
}
