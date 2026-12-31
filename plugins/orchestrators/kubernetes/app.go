// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/anmitsu/go-shlex"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// The app services (#2639): the objects of an app, translated from its description. Pure builders,
// no API call (app_actions.go creates them).
//
// An app is one pod, whatever its topology setting (flex runs one instance per agent on OpenSVC).
// Not rendered: the sensor sidecar and the cgroup mount, the reload task, the om3 slice keywords, the
// volumes' pools and the nofile ulimit (a pod has none).

// AppLabel is the owner label of an app, its name as value: on every object of the app and on its
// pod, which its workload and its Service select with it. The pod never carries the labels the
// databases and the proxies are selected by.
const AppLabel = "replication-manager.signal18.io/app"

// appContainerName names the app's own container, the first of its pod.
const appContainerName = "app"

// AppIPv6ForwardImage is the image of the IPv6 forward container, the one OpenSVC runs.
const AppIPv6ForwardImage = "alpine/socat:1.8.1.1"

// AppWorkloadName names the app's Deployment or StatefulSet, its ConfigMap and its Secret.
func AppWorkloadName(appName string) string { return appName + "-app" }

// AppPVCName names the claim of one of the app's volumes.
func AppPVCName(appName, volumeName string) string { return appName + "-" + volumeName + "-app" }

// AppServiceName names the app's Service: the app's own name, which its host resolves to.
func AppServiceName(appName string) string { return appName }

// AppValues are the app's variables as the common code resolved them: the ones of its ConfigMap and
// the ones of its Secret.
type AppValues struct {
	Config map[string]string
	Secret map[string]string
}

// AppObjects are the objects of one app. Its workload is the StatefulSet when it holds data
// (app-stateful), the Deployment otherwise; the other one is nil.
type AppObjects struct {
	ConfigMap   *apiv1.ConfigMap
	Secret      *apiv1.Secret
	PVCs        []*apiv1.PersistentVolumeClaim
	Service     *apiv1.Service
	Deployment  *appsv1.Deployment
	StatefulSet *appsv1.StatefulSet
}

// AppObjects builds the objects of the app described by d. What the description or the app cannot
// give (a plan that is not a number, an unusable size, port or command, an S3 mount) is an error
// and no object at all, never a part of them.
func (b *Backend) AppObjects(d orchestrators.ServiceDescription, values AppValues) (*AppObjects, error) {
	objects, err := b.appObjects(d, values)
	if err != nil {
		return nil, fmt.Errorf("app %s: %w", d.Name, err)
	}
	return objects, nil
}

func (b *Backend) appObjects(d orchestrators.ServiceDescription, values AppValues) (*AppObjects, error) {
	a := d.App
	deployment := a.Config.Deployment
	if deployment == nil {
		deployment = config.NewDeploymentConfig()
	}
	if s3 := deployment.Storages.S3Mounts; len(s3) > 0 {
		return nil, fmt.Errorf("S3 mount %s: S3 mounts are not supported on Kubernetes", s3[0].Name)
	}
	for _, err := range []error{a.RuntimeErr, a.StorageErr, a.DockerLimitsErr} {
		if err != nil {
			return nil, err
		}
	}
	pvcs, err := appPVCs(d, deployment.Storages.Volumes)
	if err != nil {
		return nil, err
	}
	service, err := appService(d, deployment.Routes)
	if err != nil {
		return nil, err
	}
	pod, err := b.appPodTemplate(d, deployment)
	if err != nil {
		return nil, err
	}

	name := AppWorkloadName(d.Name)
	objects := &AppObjects{PVCs: pvcs, Service: service}
	objects.ConfigMap, objects.Secret = appMaps(d.Name, values)
	selector := &metav1.LabelSelector{MatchLabels: appLabels(d.Name)}
	if a.Config.AppStateful {
		objects.StatefulSet = &appsv1.StatefulSet{ObjectMeta: appMeta(d.Name, name), Spec: appsv1.StatefulSetSpec{
			Replicas:    int32Ptr(1),
			ServiceName: AppServiceName(d.Name),
			Selector:    selector,
			Template:    pod,
		}}
		return objects, nil
	}
	objects.Deployment = &appsv1.Deployment{ObjectMeta: appMeta(d.Name, name), Spec: appsv1.DeploymentSpec{
		Replicas: int32Ptr(1),
		// The new pod never runs beside the old one: they share the volumes.
		Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
		Selector: selector,
		Template: pod,
	}}
	return objects, nil
}

// appMaps are the ConfigMap and the Secret of the app's variables.
func appMaps(appName string, values AppValues) (*apiv1.ConfigMap, *apiv1.Secret) {
	name := AppWorkloadName(appName)
	return &apiv1.ConfigMap{ObjectMeta: appMeta(appName, name), Data: values.Config},
		&apiv1.Secret{ObjectMeta: appMeta(appName, name), Type: apiv1.SecretTypeOpaque, StringData: values.Secret}
}

func appLabels(appName string) map[string]string { return map[string]string{AppLabel: appName} }

func appMeta(appName, objectName string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: objectName, Labels: appLabels(appName)}
}

// appPVCs are the claims of the app's volumes, each of its own size or else the app's disk, on the
// cluster's default storage class. The description names another one (Volume.Pool) for the data of
// a replicated engine member: its first volume, which holds its jobs directory and WAL archive too.
func appPVCs(d orchestrators.ServiceDescription, volumes config.Volumes) ([]*apiv1.PersistentVolumeClaim, error) {
	var pvcs []*apiv1.PersistentVolumeClaim
	for i, vol := range volumes {
		var storageClass *string
		if i == 0 && d.Volume.Pool != "" {
			storageClass = &d.Volume.Pool
		}
		value := vol.Size
		if value == "" {
			value = d.App.Disk
		}
		size, err := DiskQuantity(value)
		if err != nil {
			return nil, fmt.Errorf("volume %s: %w", vol.Name, err)
		}
		pvcs = append(pvcs, &apiv1.PersistentVolumeClaim{
			ObjectMeta: appMeta(d.Name, AppPVCName(d.Name, vol.Name)),
			Spec: apiv1.PersistentVolumeClaimSpec{
				AccessModes:      []apiv1.PersistentVolumeAccessMode{apiv1.ReadWriteOnce},
				Resources:        apiv1.VolumeResourceRequirements{Requests: apiv1.ResourceList{apiv1.ResourceStorage: size}},
				StorageClassName: storageClass,
			},
		})
	}
	return pvcs, nil
}

// appService publishes the app's port and the destination ports of its routes, each once. The one of
// a database engine is headless: its name is the pod's address, as on OpenSVC, with the port its jobs
// sidecar receives a restore on.
func appService(d orchestrators.ServiceDescription, routes config.Routes) (*apiv1.Service, error) {
	values := []string{d.App.Port}
	for _, route := range routes {
		r := route.Clone()
		r.Normalize() // a route saved with its port only: that port is the destination
		if r.DestinationPort != "" {
			values = append(values, r.DestinationPort)
		}
	}
	var ports []apiv1.ServicePort
	seen := map[int]bool{}
	for _, value := range values {
		if err := config.ValidatePort(value); err != nil {
			return nil, err
		}
		port, _ := strconv.Atoi(value)
		if seen[port] {
			continue
		}
		seen[port] = true
		ports = append(ports, apiv1.ServicePort{
			Name:       "port-" + strconv.Itoa(port),
			Protocol:   apiv1.ProtocolTCP,
			Port:       int32(port),
			TargetPort: intstr.FromInt32(int32(port)),
		})
	}
	service := &apiv1.Service{
		ObjectMeta: appMeta(d.Name, AppServiceName(d.Name)),
		Spec:       apiv1.ServiceSpec{Ports: ports, Selector: appLabels(d.Name)},
	}
	if d.App.Engine {
		service.Spec.ClusterIP = apiv1.ClusterIPNone
	}
	return service, nil
}

// appPodTemplate is the app's pod: its volumes, the init containers that prepare them (the
// directories, then the git clones), the app, the IPv6 forward and an engine's jobs sidecar, on the
// node the description names, if any (a replicated engine member).
func (b *Backend) appPodTemplate(d orchestrators.ServiceDescription, deployment *config.Deployment) (apiv1.PodTemplateSpec, error) {
	a := d.App
	// The volumes' names in the pod: an index, a volume's own name may hold characters refused here.
	podVolumes := map[string]string{}
	no := false
	spec := apiv1.PodSpec{
		// The Services of the namespace would add variables to the app's own (<NAME>_PORT...).
		EnableServiceLinks: &no,
		// The client chooses the image: it gets no token of the Kubernetes API.
		AutomountServiceAccountToken: &no,
	}
	if a.Runtime != "" {
		runtime := a.Runtime
		spec.RuntimeClassName = &runtime
	}
	if d.Placement.Node != "" {
		spec.NodeSelector = map[string]string{"kubernetes.io/hostname": d.Placement.Node} // as a database's
	}
	for i, vol := range deployment.Storages.Volumes {
		podVolumes[vol.Name] = "volume-" + strconv.Itoa(i+1)
		spec.Volumes = append(spec.Volumes, apiv1.Volume{Name: podVolumes[vol.Name], VolumeSource: apiv1.VolumeSource{
			PersistentVolumeClaim: &apiv1.PersistentVolumeClaimVolumeSource{ClaimName: AppPVCName(d.Name, vol.Name)},
		}})
	}

	paths := append(config.PathMaps{}, deployment.Paths...) // sorted here, never in the app's configuration
	paths.Sort()
	jobs := a.JobsScript && a.JobsMount != ""
	jobsPaths := paths
	if jobs {
		// the WAL archive only with the sidecar, which empties it
		paths = append(paths, appMountPaths(a.WalArchiveMount)...)
		jobsPaths = append(slices.Clip(paths), appMountPaths(a.JobsMount)...)
	}
	if len(deployment.Storages.Volumes) > 0 {
		spec.InitContainers = append(spec.InitContainers, b.appDirectoriesContainer(d.Name, deployment.Storages.Volumes, jobsPaths, podVolumes))
	}
	for i, gc := range deployment.Storages.GitClones {
		clone, err := b.appGitCloneContainer(d, i+1, gc, podVolumes)
		if err != nil {
			return apiv1.PodTemplateSpec{}, err
		}
		spec.InitContainers = append(spec.InitContainers, clone)
	}

	args, err := shlex.Split(a.DockerCommand, true) // as OpenSVC splits run_command
	if err != nil {
		return apiv1.PodTemplateSpec{}, fmt.Errorf("prov-app-docker-cmd: %w", err)
	}
	envFrom, env := b.appEnvironment(d)
	app := apiv1.Container{
		Name:            appContainerName,
		Image:           a.Config.ProvAppDockerImg,
		ImagePullPolicy: b.ImagePullPolicy(),
		Args:            appLiteralArgs(args...), // arguments: the image keeps its entrypoint
		EnvFrom:         envFrom,
		Env:             env,
		Resources:       DatabaseContainerResources(d.Resources),
		VolumeMounts:    b.appVolumeMounts(d.Name, paths, podVolumes),
	}
	spec.Containers = append(spec.Containers, app)

	if len(a.IPv6ForwardPorts) > 0 {
		spec.Containers = append(spec.Containers, apiv1.Container{
			Name:            "ipv6-forward",
			Image:           AppIPv6ForwardImage,
			ImagePullPolicy: b.ImagePullPolicy(),
			Command:         []string{"/bin/sh"},
			Args:            appLiteralArgs("-c", a.IPv6ForwardScript),
		})
	}
	if jobs {
		client, sidecar, err := b.appJobsContainers(d, jobsPaths, podVolumes)
		if err != nil {
			return apiv1.PodTemplateSpec{}, err
		}
		spec.InitContainers = append(spec.InitContainers, client)
		spec.Containers = append(spec.Containers, sidecar)
	}
	return apiv1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: appLabels(d.Name)}, Spec: spec}, nil
}

// appJobsScriptKey is the variable that holds the jobs script of an engine.
const appJobsScriptKey = "APP_JOBS_SCRIPT"

// appJobsContainers are the two containers OpenSVC gives an engine that has a jobs script
// (AddAppJobsSections): the init container that downloads replication-manager-cli, for at most 300
// seconds and without ever keeping the engine down (optional there), and the sidecar that runs the
// script, from the app's image, with its variables and its mounts and without limits, as the
// databases' jobs container. The sidecar names its server as replication-manager knows it, the app's
// host and port. The cgroup mount is left out: this pod has no metering.
func (b *Backend) appJobsContainers(d orchestrators.ServiceDescription, paths config.PathMaps, podVolumes map[string]string) (client, sidecar apiv1.Container, err error) {
	command, err := shlex.Split(d.App.JobsInitCommand, true) // the arguments of /bin/sh
	if err != nil {
		return client, sidecar, fmt.Errorf("jobs init command: %w", err)
	}
	const bounded = `timeout 300 /bin/sh "$@" || echo "replication-manager-cli not downloaded: the app starts without it" >&2`
	base, _ := b.fetchBase()
	url := apiv1.EnvVar{Name: "REPLICATION_MANAGER_URL", Value: base}
	envFrom, _ := b.appEnvironment(d)
	client = apiv1.Container{
		Name:            "jobs-client",
		Image:           "alpine",
		ImagePullPolicy: b.ImagePullPolicy(),
		Command:         []string{"/bin/sh"},
		Args:            appLiteralArgs(append([]string{"-c", bounded, "sh"}, command...)...),
		Env:             []apiv1.EnvVar{url},
		VolumeMounts:    b.appVolumeMounts(d.Name, appMountPaths(d.App.JobsMount), podVolumes),
	}
	sidecar = apiv1.Container{
		Name:            "jobs",
		Image:           d.App.Config.ProvAppDockerImg,
		ImagePullPolicy: b.ImagePullPolicy(),
		Command:         []string{"/bin/bash"},
		Args:            appLiteralArgs("-c", "printenv "+appJobsScriptKey+" > /tmp/app_jobs; exec bash /tmp/app_jobs"),
		EnvFrom:         envFrom,
		Env: []apiv1.EnvVar{
			url,
			{Name: "REPLICATION_MANAGER_CLUSTER_NAME", Value: d.Namespace},
			{Name: "REPLICATION_MANAGER_HOST_NAME", Value: d.Host},
			{Name: "REPLICATION_MANAGER_HOST_PORT", Value: d.App.Port},
		},
		Resources:    DBJobsContainerResources(),
		VolumeMounts: b.appVolumeMounts(d.Name, paths, podVolumes),
	}
	return client, sidecar, nil
}

// appMountPaths is a mount of the description, "volume/directory:/mount", as a deployment path; none
// for "".
func appMountPaths(mount string) config.PathMaps {
	source, dockerPath, ok := strings.Cut(mount, ":")
	if !ok {
		return nil
	}
	volume, directory, _ := strings.Cut(source, "/")
	return config.PathMaps{{SourceType: config.SourceVolume, SourceName: volume, VolumeName: volume, SourcePath: directory + "/", DockerPath: dockerPath}}
}

// appEnvironment is the environment of the app and of its git clones, as on OpenSVC (<app>/* of the
// cfg and of the sec object): every key of the ConfigMap and of the Secret, whose value wins for a
// key in both, and the cluster's database credential when the app asks for it.
func (b *Backend) appEnvironment(d orchestrators.ServiceDescription) (from []apiv1.EnvFromSource, env []apiv1.EnvVar) {
	values := apiv1.LocalObjectReference{Name: AppWorkloadName(d.Name)}
	if d.App.Config.ProvAppDbCredentials {
		env = append(env, b.rootPasswordEnv())
	}
	return []apiv1.EnvFromSource{
		{ConfigMapRef: &apiv1.ConfigMapEnvSource{LocalObjectReference: values}},
		{SecretRef: &apiv1.SecretEnvSource{LocalObjectReference: values}},
	}, env
}

// appLiteralArgs are arguments the container receives as they are written. Kubernetes replaces
// $(NAME) in an argument and reads $$ as one $, so every $ is doubled.
func appLiteralArgs(args ...string) []string {
	var literal []string
	for _, arg := range args {
		literal = append(literal, strings.ReplaceAll(arg, "$", "$$"))
	}
	return literal
}

// appVolumeMounts are the app container's mounts from its deployment paths, by the rules OpenSVC
// has: an unresolved or unsafe path is skipped and logged.
func (b *Backend) appVolumeMounts(appName string, paths config.PathMaps, podVolumes map[string]string) []apiv1.VolumeMount {
	var mounts []apiv1.VolumeMount
	for _, p := range paths {
		volume, ok := podVolumes[p.VolumeName]
		if !ok {
			b.Log(config.LvlWarn, "App %s: skipping unresolved deployment path mapping dockerpath=%q name=%q srctype=%q srcname=%q srcpath=%q volumename=%q",
				appName, p.DockerPath, p.Name, p.SourceType, p.SourceName, p.SourcePath, p.VolumeName)
			continue
		}
		if _, err := p.SafeDockerMapping(p.VolumeName); err != nil {
			b.Log(config.LvlErr, "App %s: refusing deployment path mapping dockerpath=%q: %v", appName, p.DockerPath, err)
			continue
		}
		subPath, _ := pathInVolume(p.VolumeName, p.SourcePath) // checked by SafeDockerMapping
		mounts = append(mounts, apiv1.VolumeMount{Name: volume, MountPath: p.DockerPath, SubPath: subPath})
	}
	return mounts
}

// pathInVolume is srcpath relative to the root of its volume, "" for the root itself, or an error
// when it leaves the volume (config.VolumeSource).
func pathInVolume(volumeName, srcpath string) (string, error) {
	src, err := config.VolumeSource(volumeName, srcpath)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(strings.TrimPrefix(src, volumeName), "/"), nil
}

// appDirectoriesScript creates directories, each given as owner, mode and path, and applies the
// owner and the mode, to the missing directories above too. An empty owner or mode is left as it is.
const appDirectoriesScript = `set -e
own() {
  [ -z "$1" ] || chown -- "$1" "$3"
  [ -z "$2" ] || chmod -- "$2" "$3"
}
create() {
  [ ! -d "$3" ] || return 0
  create "$1" "$2" "${3%/*}"
  mkdir "$3"
  own "$1" "$2" "$3"
}
while [ $# -gt 0 ]; do
  create "$1" "$2" "$3"
  own "$1" "$2" "$3"
  shift 3
done`

// appDirectoriesContainer is the init container that does at every start what the volume section
// does on OpenSVC (AppVolumeSection): the directories of every volume, its own and the ones its
// deployment paths need, get the volume's owner and mode, root and 0755 when it has none, and the
// volume's root gets what the volume has. A path without a trailing slash is a file: only its
// directory is created, and a file that is not there is mounted as a directory, on both.
func (b *Backend) appDirectoriesContainer(appName string, volumes config.Volumes, paths config.PathMaps, podVolumes map[string]string) apiv1.Container {
	args := []string{"-c", appDirectoriesScript, "sh"}
	var mounts []apiv1.VolumeMount
	needed := paths.GetVolumeDirs()
	for _, vol := range volumes {
		root := "/volumes/" + podVolumes[vol.Name]
		mounts = append(mounts, apiv1.VolumeMount{Name: podVolumes[vol.Name], MountPath: root})
		user, group, mode := strings.TrimSpace(vol.User), strings.TrimSpace(vol.Group), strings.TrimSpace(vol.DirPerm)
		owner := cmp.Or(user, "0") + ":" + cmp.Or(group, "0")
		switch {
		case mode != "":
			args = append(args, owner, mode, root)
		case group != "":
			args = append(args, user+":"+group, "", root)
		case user != "":
			args = append(args, user, "", root)
		}
		sources := vol.GetVolumeDirs()
		for _, source := range needed[vol.Name] {
			if !strings.HasSuffix(source, "/") {
				source = path.Dir(source) // a file: its directory
			}
			sources = append(sources, source)
		}
		directories := map[string]bool{}
		for _, source := range sources {
			directory, err := pathInVolume(vol.Name, source)
			if err != nil {
				b.Log(config.LvlErr, "App %s: refusing volume directory: %v", appName, err)
				continue
			}
			directories[path.Join(root, directory)] = true
		}
		sorted := make([]string, 0, len(directories))
		for directory := range directories {
			sorted = append(sorted, directory)
		}
		sort.Strings(sorted)
		for _, directory := range sorted {
			args = append(args, owner, cmp.Or(mode, "0755"), directory)
		}
	}
	return apiv1.Container{
		Name:            "directories",
		Image:           "alpine",
		ImagePullPolicy: b.ImagePullPolicy(),
		Command:         []string{"/bin/sh"},
		Args:            appLiteralArgs(args...),
		VolumeMounts:    mounts,
	}
}

// appGitCloneScript is the clone OpenSVC runs (AppGitInitContainerSection), in the same alpine/git:
// at every start it replaces the directory given as its argument, within the 300 seconds OpenSVC
// gives it, and the app starts without the clone when it fails (OpenSVC marks it optional). As there,
// it names the clone's own variables, by their prefix, and reads them from the environment.
//
// Only the credential is given another way (#2639: from the secret, never on a command line): a
// clone configured with a password has a credential helper, which answers git's get with the clone's
// variables and keeps nothing. Without a user it answers "git". Hosts that read the token alone
// accept any name; one that checks the name too (a GitLab deploy token, a Bitbucket account)
// refuses it, and the clone's user has to be set.
func appGitCloneScript(prefix string, password bool) string {
	helper, option := "", ""
	if password {
		helper = `helper='!f() { if [ "$1" = get ]; then printf "username=%s\npassword=%s\n" "${` + prefix + config.GitVarSuffixUser +
			`:-git}" "$` + prefix + config.GitVarSuffixPass + `"; fi; }; f'` + "\n"
		option = `-c "credential.helper=$helper" `
	}
	return helper + `rm -rf "$1" && mkdir "$1" && timeout 300 git ` + option + `clone -b "$` + prefix + config.GitVarSuffixBranch +
		`" -- "https://$` + prefix + config.GitVarSuffixRepo + `" "$1" ||
  echo "git clone failed: the app starts without it" >&2`
}

// appGitCloneContainer is the init container of the app's n-th git clone.
func (b *Backend) appGitCloneContainer(d orchestrators.ServiceDescription, n int, gc *config.GitClone, podVolumes map[string]string) (apiv1.Container, error) {
	volume, ok := podVolumes[gc.GetSourceVolumeName()]
	if !ok {
		return apiv1.Container{}, fmt.Errorf("git clone %s: volume %s not found in deployment", gc.Name, gc.GetSourceVolumeName())
	}
	directory, err := pathInVolume(gc.GetSourceVolumeName(), gc.GetSourcePath())
	if err != nil {
		return apiv1.Container{}, fmt.Errorf("git clone %s: %w", gc.Name, err)
	}
	script := appGitCloneScript(gc.GetVariablePrefix(), d.App.GitPassword[gc.Name])
	envFrom, env := b.appEnvironment(d)
	return apiv1.Container{
		Name:            "clone-" + strconv.Itoa(n),
		Image:           "alpine/git",
		ImagePullPolicy: b.ImagePullPolicy(),
		Command:         []string{"/bin/sh"},
		Args:            appLiteralArgs("-c", script, "sh", path.Join("/bootstrap", directory)),
		EnvFrom:         envFrom,
		Env:             env,
		VolumeMounts:    []apiv1.VolumeMount{{Name: volume, MountPath: "/bootstrap"}},
	}, nil
}
