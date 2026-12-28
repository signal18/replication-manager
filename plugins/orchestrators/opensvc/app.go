// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// The priority of the app services: after the databases and the proxies.
const PriorityApp = "30"

// AppImageReference is how the containers that run the app's image name it.
const AppImageReference = "{env.app_img}"

// The app jobs sidecar: its key, directory and mount, and the reload task.
const (
	AppJobsScriptKey         = "APP_JOBS_SCRIPT"
	AppJobsDir               = "jobs"
	AppJobsMount             = "/jobs"
	AppReloadCommandVariable = "APP_RELOAD_COMMAND"
	AppReloadTask            = "task#reload"
	AppIPv6ForwardImage      = "alpine/socat:1.8.1.1"
)

// AppSections is an app's service definition, translated from its description; pools are the
// orchestrator's pools (the volumes on a failover pool are shared). log is the app module's,
// orchLog the orchestrator module's.
func AppSections(s Settings, d orchestrators.ServiceDescription, pools []PoolInfo, log, orchLog func(level, format string, args ...interface{})) (Sections, error) {
	a := d.App
	appcnf := a.Config
	deployment := appcnf.Deployment

	containernum := 1
	svcsection := Sections{}
	svcsection["DEFAULT"] = AppDefaultSection(s, d)
	for k, v := range a.PGKeywords {
		svcsection["DEFAULT"][k] = v
	}
	svcsection["ip#01"] = NetSection(s)
	if err := AppVolumeSections(svcsection, d, pools, orchLog); err != nil {
		return nil, err
	}
	// a git clone or an S3 mount whose volume or endpoint could not be resolved
	if a.StorageErr != nil {
		return nil, a.StorageErr
	}
	svcsection[fmt.Sprintf("container#%02d", containernum)] = NamespaceContainerSection(s, d.StartTimeout)

	for _, gc := range deployment.Storages.GitClones {
		containernum++
		svcsection[fmt.Sprintf("container#%02dinit%s", containernum, gc.Name)] = AppGitInitContainerSection(s, d, gc)
	}
	for _, s3m := range deployment.Storages.S3Mounts {
		containernum++
		svcsection[fmt.Sprintf("container#%02dinit%s", containernum, s3m.Name)] = AppS3MountContainerSection(s, d, s3m, log)
	}

	appContainer, err := AppContainerSection(s, d, log)
	if err != nil {
		return nil, fmt.Errorf("app %s: %w", d.Name, err)
	}
	svcsection["container#app"] = appContainer
	AddAppJobsSections(s, svcsection, d, &containernum, log)
	AddAppReloadSection(s, svcsection, d) // the template's APP_RELOAD_COMMAND, run by a live resize
	// APU (Compute) + internal network sensor sidecar, same gate as the proxy one
	if a.Sensor {
		svcsection["container#sensor"] = AppSensorContainerSection(s, d)
	}
	// an image listening on IPv4 only, on an IPv6-only network (app-ipv6-forward-ports)
	if fwd := AppIPv6ForwardSection(s, d); fwd != nil {
		svcsection["container#v6fwd"] = fwd
	}
	svcsection["env"] = AppEnvSection(d)
	// the sandbox runtime on every container of the client's image (prov-app-docker-runtime)
	// unless the instance admin trusts the app (prov-app-docker-trusted)
	if a.RuntimeErr != nil {
		return nil, fmt.Errorf("app %s: %w", d.Name, a.RuntimeErr)
	}
	ApplyAppDockerRuntime(svcsection, d)
	if err := ValidateAppServiceSections(svcsection); err != nil {
		return nil, fmt.Errorf("app %s: %w", d.Name, err)
	}
	return svcsection, nil
}

// AppTemplateV3 is an app's v3 definition.
func AppTemplateV3(s Settings, d orchestrators.ServiceDescription, pools []PoolInfo, log, orchLog func(level, format string, args ...interface{})) ([]byte, error) {
	svcsection, err := AppSections(s, d, pools, log, orchLog)
	if err != nil {
		return nil, err
	}
	return IniBytes(svcsection)
}

func AppDefaultSection(s Settings, d orchestrators.ServiceDescription) map[string]string {
	a := d.App
	svcdefault := make(map[string]string)
	svcdefault["nodes"] = strings.ReplaceAll(a.Agents, ",", " ")
	nodes := strings.Split(svcdefault["nodes"], " ")
	if a.Config.ProvAppHATopology == "flex" {
		svcdefault["topology"] = "flex"
		svcdefault["flex_primary"] = nodes[0]
		svcdefault["flex_target"] = strconv.Itoa(len(nodes))
	} else {
		svcdefault["rollback"] = "false"
	}
	svcdefault["orchestrate"] = "ha"
	svcdefault["app"] = s.CodeApp
	svcdefault["priority"] = PriorityApp
	if a.Engine {
		svcdefault["priority"] = PriorityDatabase // an engine server is a database
	}
	return svcdefault
}

func AppEnvSection(d orchestrators.ServiceDescription) map[string]string {
	a := d.App
	svcenv := make(map[string]string)
	svcenv["base_dir"] = "/srv/{namespace}-{svcname}"
	svcenv["mrm_api_addr"] = a.APIAddr
	svcenv["mrm_cluster_name"] = a.ClusterName
	svcenv["nodes"] = strings.ReplaceAll(a.Agents, ",", " ")
	svcenv["size"] = a.Disk + "g"
	svcenv["app_img"] = a.Config.ProvAppDockerImg
	// APU compute sensor identity (kind=app). NON-secret only.
	svcenv["sensor_kind"] = "app"
	svcenv["sensor_name"] = d.Name
	return svcenv
}

// AppEnvReference is the reference of a container's environment to the app's map of
// variables (vartype env or secret): the map as a whole, so newly registered keys are available.
func AppEnvReference(name, vartype string) string {
	switch vartype {
	case config.VariableTypeSecret, config.VariableTypeEnv:
		if name == "" {
			return ""
		}
		return name + "/*"
	default:
		return ""
	}
}

// AppSecretsEnvironment is the app's secrets reference, its database credentials included when
// its template asks for them.
func AppSecretsEnvironment(d orchestrators.ServiceDescription) string {
	s := AppEnvReference(d.Name, config.VariableTypeSecret)
	if d.App.Config.ProvAppDbCredentials {
		s = strings.TrimSpace(s + " env/MYSQL_ROOT_PASSWORD")
	}
	return s
}

type appConditionalMappings struct {
	cfg []string
	sec []string
}

// appConditionalEnvironment returns, per agent, the mappings for the app's variables that carry
// a per-agent value (Conditional): <NAME>=<app>/<NAME>@<agent>.
func appConditionalEnvironment(name string, appcnf *config.AppConfig) map[string]*appConditionalMappings {
	res := make(map[string]*appConditionalMappings)
	if name == "" || appcnf == nil || appcnf.Deployment == nil {
		return res
	}
	for _, v := range appcnf.Deployment.Variables {
		if v.Name == "" || strings.ContainsAny(v.Name, " \t\n=@") {
			continue // not mappable in a space-separated keyword
		}
		for _, cd := range v.Conditional {
			if cd.Agent == "" || strings.ContainsAny(cd.Agent, " \t\n=@/") {
				continue
			}
			m := res[cd.Agent]
			if m == nil {
				m = &appConditionalMappings{}
				res[cd.Agent] = m
			}
			mapping := fmt.Sprintf("%s=%s/%s@%s", v.Name, name, v.Name, cd.Agent)
			if v.Type == config.VariableTypeSecret {
				m.sec = append(m.sec, mapping)
			} else {
				m.cfg = append(m.cfg, mapping)
			}
		}
	}
	return res
}

// AppDeploymentPathMapping is the app container's volume mounts from its deployment paths;
// an unresolved or unsafe mapping is skipped and logged.
func AppDeploymentPathMapping(name string, appcnf *config.AppConfig, log func(level, format string, args ...interface{})) string {
	var results []string
	if appcnf == nil {
		return ""
	}
	deployment := appcnf.Deployment
	deployment.SortPaths()
	if len(deployment.Paths) == 0 {
		return ""
	}
	for _, path := range deployment.Paths {
		if path.SourceType != "" && path.SourceName != "" && path.VolumeName == "" {
			log(config.LvlWarn, "Skipping unresolved deployment path mapping dockerpath=%q name=%q parentname=%q srctype=%q srcname=%q srcpath=%q volumename=%q",
				path.DockerPath, path.Name, path.ParentName, path.SourceType, path.SourceName, path.SourcePath, path.VolumeName)
			continue
		}
		vol, err := deployment.GetVolumeByName(path.VolumeName)
		if err != nil {
			log(config.LvlWarn, "Skipping deployment path mapping dockerpath=%q name=%q volumename=%q srctype=%q srcname=%q: %v",
				path.DockerPath, path.Name, path.VolumeName, path.SourceType, path.SourceName, err)
			continue
		}
		mapping, err := path.SafeDockerMapping(vol.Name)
		if err != nil {
			log(config.LvlErr, "App %s: refusing deployment path mapping dockerpath=%q: %v", name, path.DockerPath, err)
			continue
		}
		results = append(results, mapping)
	}
	return strings.Join(results, " ")
}

// AppContainerSection renders container#app. It fails when the app's docker cap (memory, cores)
// is not a number: the container is never rendered uncapped.
func AppContainerSection(s Settings, d orchestrators.ServiceDescription, log func(level, format string, args ...interface{})) (map[string]string, error) {
	a := d.App
	svccontainer := make(map[string]string)
	if !s.isContainer() {
		return svccontainer, nil
	}
	svccontainer["tags"] = ""
	svccontainer["netns"] = "container#01"
	svccontainer["rm"] = "true"
	svccontainer["image"] = AppImageReference
	svccontainer["type"] = s.ProvType
	// the app's prov-app-start-timeout (else the cluster default) bounds both the pull and the start
	svccontainer["start_timeout"] = d.StartTimeout
	svccontainer["pull_timeout"] = d.StartTimeout
	if a.Config.ProvAppHATopology == "failover" {
		svccontainer["shared"] = "true"
	}
	if a.Config.ProvAppDockerCmd != "" {
		svccontainer["run_command"] = a.DockerCommand
	}
	if a.DockerLimits {
		// a plain app keeps the docker limit of its own plan; a monitored engine never carries
		// one: its cap lives on the om3 PG slice like a MariaDB server's
		if a.DockerLimitsErr != nil {
			return nil, a.DockerLimitsErr
		}
		svccontainer["run_args"] = svccontainer["run_args"] + " " + a.DockerLimitsArgs // the rendered form of before, unchanged
	}
	svccontainer["volume_mounts"] = strings.TrimSpace(AppDeploymentPathMapping(d.Name, a.Config, log) + " " + a.WalArchiveMount)
	svccontainer["configs_environment"] = AppEnvReference(d.Name, "env")
	svccontainer["secrets_environment"] = AppSecretsEnvironment(d)
	// per-agent values (#2282): the <NAME>@<agent> key is mapped onto <NAME> by a keyword
	// scoped to that agent, which replaces the default keyword on that node
	for agent, m := range appConditionalEnvironment(d.Name, a.Config) {
		if len(m.cfg) > 0 {
			svccontainer["configs_environment@"+agent] = strings.Join(append([]string{svccontainer["configs_environment"]}, m.cfg...), " ")
		}
		if len(m.sec) > 0 {
			svccontainer["secrets_environment@"+agent] = strings.Join(append([]string{svccontainer["secrets_environment"]}, m.sec...), " ")
		}
	}
	return svccontainer, nil
}

func appGitInitDefaultSection(s Settings, d orchestrators.ServiceDescription) map[string]string {
	svccontainer := make(map[string]string)
	if s.isContainer() {
		svccontainer["detach"] = "false"
		svccontainer["type"] = "docker"
		svccontainer["image"] = "alpine/git"
		svccontainer["netns"] = "container#01"
		svccontainer["rm"] = "true"
		svccontainer["start_timeout"] = "300s"
		svccontainer["pull_timeout"] = d.StartTimeout
		svccontainer["optional"] = "true"
		svccontainer["entrypoint"] = "/bin/sh"
	}
	return svccontainer
}

// AppGitInitContainerSection is a git clone's init container. The clone is a fixed script: no
// client value is ever part of its text, the values are read from the environment, each
// expanded inside double quotes.
func AppGitInitContainerSection(s Settings, d orchestrators.ServiceDescription, gc *config.GitClone) map[string]string {
	svccontainer := make(map[string]string)
	if !s.isContainer() {
		return svccontainer
	}
	svccontainer = appGitInitDefaultSection(s, d)
	svccontainer["volume_mounts"] = fmt.Sprintf("/etc/localtime:/etc/localtime:ro %s:/bootstrap", gc.GetSourceVolumeName())
	svccontainer["secrets_environment"] = AppSecretsEnvironment(d)
	svccontainer["configs_environment"] = AppEnvReference(d.Name, config.VariableTypeEnv)
	dirname := filepath.Join("/bootstrap", gc.GetSourcePath())
	prefix := gc.GetVariablePrefix()
	url := "https://$" + prefix + config.GitVarSuffixRepo
	if d.App.GitPassword[gc.Name] {
		if strings.Contains(gc.GitRepo, "github.com") {
			url = "https://$" + prefix + config.GitVarSuffixPass + "@$" + prefix + config.GitVarSuffixRepo
		} else {
			url = "https://$" + prefix + config.GitVarSuffixUser + ":$" + prefix + config.GitVarSuffixPass + "@$" + prefix + config.GitVarSuffixRepo
		}
	}
	svccontainer["command"] = `-c 'rm -rf "$1" && mkdir "$1" && git clone -b "$` + prefix + config.GitVarSuffixBranch + `" -- "` + url + `" "$1"' sh ` + dirname
	return svccontainer
}

// AppS3MountContainerSection is an S3 mount's sidecar: privileged, it gets the keys of its own
// mount only, never the app's environment.
func AppS3MountContainerSection(s Settings, d orchestrators.ServiceDescription, s3m *config.S3Mount, log func(level, format string, args ...interface{})) map[string]string {
	svccontainer := make(map[string]string)
	if !s.isContainer() {
		return svccontainer
	}
	svccontainer["type"] = "docker"
	svccontainer["rm"] = "true"
	svccontainer["image"] = "signal18/nfsmixr:latest"
	svccontainer["netns"] = "container#01"
	svccontainer["privileged"] = "true"
	svccontainer["configs_environment"] = s3m.GetVariableKeys(d.Name, config.VariableTypeEnv)
	svccontainer["secrets_environment"] = s3m.GetVariableKeys(d.Name, config.VariableTypeSecret)
	diskname := s3m.GetSourceVolumeName()
	if src, err := config.VolumeSource(diskname, s3m.VolumeDir); err == nil {
		svccontainer["volume_mounts"] = src + ":/mnt:rw,rshared"
	} else {
		log(config.LvlErr, "App %s: refusing S3 mount: %v", d.Name, err)
	}
	svccontainer["run_command"] = "-o allow_other -o nonempty --use-content-type --uid " + s3m.MountUid() + " --gid " + s3m.MountGid() + " -f"
	svccontainer["blocking_post_provision"] = "sleep 3"
	svccontainer["blocking_post_start"] = "sleep 3"
	return svccontainer
}

// AppVolumeSections adds the app's volumes, volume#1 onwards, each on its pool; a replicated
// engine member's failover volumes on the member pool.
func AppVolumeSections(svcsection Sections, d orchestrators.ServiceDescription, pools []PoolInfo, log func(level, format string, args ...interface{})) error {
	a := d.App
	deployment := a.Config.Deployment
	if len(deployment.Storages.Volumes) == 0 {
		return nil
	}
	deployment.Paths.Sort()
	pathmap := deployment.Paths.GetVolumeDirs()
	if a.PoolsErr != nil {
		return fmt.Errorf("failed to fetch OpenSVC pool list before app volume provisioning: %w", a.PoolsErr)
	}
	if len(pools) == 0 {
		return errors.New("OpenSVC pool list is empty; cannot provision app volumes")
	}
	poolSet := make(map[string]PoolInfo, len(pools))
	for _, pool := range pools {
		if pool.Name != "" {
			poolSet[pool.Name] = pool
		}
	}
	seq := 1
	memberPool := a.MemberPool
	for _, vol := range deployment.Storages.Volumes {
		if memberPool != "" && IsFailoverPool(poolSet, vol.PoolName) && vol.PoolName != memberPool {
			log(config.LvlInfo, "Volume %s of engine server %s: pool %s of the template replaced by the cluster's data pool %s (replicated member, own data, no failover move)", vol.Name, d.Name, vol.PoolName, memberPool)
			v := *vol
			v.PoolName = memberPool
			vol = &v
		}
		poolInfo, ok := poolSet[vol.PoolName]
		if !ok {
			return fmt.Errorf("OpenSVC pool %q not found in runtime pool list", vol.PoolName)
		}
		svcsection["volume#"+strconv.Itoa(seq)] = AppVolumeSection(vol, pathmap, poolInfo.Shared)
		seq++
	}
	return nil
}

// AppVolumeSection is the volume#N section of one saved app volume row: its own directories and
// the ones its deployment paths need, one entry per directory.
func AppVolumeSection(vol *config.Volume, pathmap map[string][]string, shared bool) map[string]string {
	svcvol := make(map[string]string)
	svcvol["name"] = vol.Name
	svcvol["pool"] = vol.PoolName
	if vol.Size != "" {
		svcvol["size"] = vol.Size + "g"
	} else {
		svcvol["size"] = "{env.size}"
	}
	if shared {
		svcvol["shared"] = "true"
	}
	directorySet := make(map[string]struct{})
	for _, baseDir := range vol.GetVolumeDirs() {
		directorySet[baseDir] = struct{}{}
	}
	if mappedPaths, ok := pathmap[vol.Name]; ok {
		for _, path := range mappedPaths {
			// if path is not end with "/", get parent directory
			if !strings.HasSuffix(path, "/") {
				path = filepath.Dir(path) + "/"
			}
			directorySet[filepath.Join(path)] = struct{}{}
		}
	}
	dirs := make([]string, 0, len(directorySet))
	for dir := range directorySet {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	svcvol["directories"] = strings.Join(dirs, " ")
	// Owner of the directories, for images running as a non-root user (#1870).
	if v := strings.TrimSpace(vol.User); v != "" {
		svcvol["user"] = v
	}
	if v := strings.TrimSpace(vol.Group); v != "" {
		svcvol["group"] = v
	}
	if v := strings.TrimSpace(vol.DirPerm); v != "" {
		svcvol["dirperm"] = v
	}
	return svcvol
}

// AddAppJobsSections adds the jobs directory, the client init container and the jobs sidecar to
// an app service definition, when the app's engine has a jobs script.
func AddAppJobsSections(s Settings, svcsection Sections, d orchestrators.ServiceDescription, containernum *int, log func(level, format string, args ...interface{})) {
	a := d.App
	if !a.JobsScript || !s.isContainer() {
		return
	}
	mount := a.JobsMount
	if mount == "" {
		return
	}
	// the first volume is volume#1 (AppVolumeSections numbers them in order)
	if vol, ok := svcsection["volume#1"]; ok {
		if !strings.Contains(" "+vol["directories"]+" ", " "+AppJobsDir+" ") {
			vol["directories"] = strings.TrimSpace(vol["directories"] + " " + AppJobsDir)
		}
	}
	*containernum++
	init := map[string]string{
		"type":                "docker",
		"image":               "alpine",
		"netns":               "container#01",
		"detach":              "false",
		"rm":                  "true",
		"optional":            "true",
		"start_timeout":       "300s",
		"entrypoint":          "/bin/sh",
		"configs_environment": "env/REPLICATION_MANAGER_URL",
		"volume_mounts":       "/etc/localtime:/etc/localtime:ro " + mount,
		"command":             a.JobsInitCommand,
	}
	svcsection[fmt.Sprintf("container#%02dinitjobs", *containernum)] = init
	svcsection["container#jobs"] = map[string]string{
		"type":                s.ProvType,
		"image":               AppImageReference,
		"netns":               "container#01",
		"detach":              "true",
		"rm":                  "true",
		"entrypoint":          "/bin/bash",
		"configs_environment": "env/REPLICATION_MANAGER_URL " + AppEnvReference(d.Name, "env"),
		"secrets_environment": AppEnvReference(d.Name, "secret"),
		// who this server is for replication-manager: the cluster, and the host and port the
		// monitor knows it by (the service name in the cluster namespace)
		"environment": "REPLICATION_MANAGER_CLUSTER_NAME={namespace} REPLICATION_MANAGER_HOST_NAME={svcname}.{namespace}.svc.{clustername} REPLICATION_MANAGER_HOST_PORT=" + a.Port,
		// the client, the app's own mounts and ONLY this service's cgroup slice read-only
		"volume_mounts": strings.TrimSpace("/etc/localtime:/etc/localtime:ro " + mount + " " + AppDeploymentPathMapping(d.Name, a.Config, log) +
			" " + a.WalArchiveMount + " " + ServiceCgroupMount(d.Namespace, d.Name)),
		"command": "-c 'printenv " + AppJobsScriptKey + " > /tmp/app_jobs; exec bash /tmp/app_jobs'",
	}
	if a.Config.ProvAppHATopology == "failover" {
		// Both mount the app's volume, which a failover app has on ONE node at a time: shared
		// resources, provisioned and started by the leader only.
		init["shared"] = "true"
		svcsection["container#jobs"]["shared"] = "true"
	}
}

// AddAppReloadSection adds the reload task of the template's APP_RELOAD_COMMAND: under a sandbox
// runtime a host task that checks it runs in the sandbox, else a docker task in the app's PID
// namespace.
func AddAppReloadSection(s Settings, svcsection Sections, d orchestrators.ServiceDescription) {
	a := d.App
	if !a.Reload || !s.isContainer() {
		return
	}
	if a.RuntimeErr == nil && a.Runtime != "" {
		task := map[string]string{
			"type":                "host",
			"container":           "container#app",
			"configs_environment": AppEnvReference(d.Name, config.VariableTypeEnv),
			"command":             a.ReloadSandboxCommand,
		}
		if a.Config.ProvAppHATopology == "failover" {
			task["shared"] = "true"
		}
		svcsection[AppReloadTask] = task
		return
	}
	task := map[string]string{
		"type":                s.ProvType,
		"image":               AppImageReference,
		"netns":               "container#01",
		"pidns":               "container#app",
		"rm":                  "true",
		"entrypoint":          "/bin/sh",
		"configs_environment": AppEnvReference(d.Name, config.VariableTypeEnv),
		"command":             `-c 'eval "$` + AppReloadCommandVariable + `"'`,
	}
	if a.Config.ProvAppHATopology == "failover" {
		task["shared"] = "true"
	}
	svcsection[AppReloadTask] = task
}

// AppSensorContainerSection is the sensor sidecar of an app service: the script arrives as a
// config key of the namespace env object and is materialised from the environment at start.
func AppSensorContainerSection(s Settings, d orchestrators.ServiceDescription) map[string]string {
	a := d.App
	svccontainer := SensorContainerSection(s, "app", d.Name, d.Namespace, a.SensorStartTimeout)
	if len(svccontainer) == 0 {
		return svccontainer
	}
	svccontainer["start_timeout"] = d.StartTimeout // the app's own timeout, like its pause and main containers
	svccontainer["pull_timeout"] = d.StartTimeout
	svccontainer["volume_mounts"] = "/etc/localtime:/etc/localtime:ro " + ServiceCgroupMount(d.Namespace, d.Name)
	svccontainer["configs_environment"] = "env/REPLICATION_MANAGER_URL env/" + a.SensorScriptKey
	svccontainer["command"] = "-c 'printf \"%s\\n\" \"$" + a.SensorScriptKey + "\" > /tmp/app_job; exec sh /tmp/app_job'"
	return svccontainer
}

// AppIPv6ForwardSection is the socat container in the app's network namespace forwarding its
// IPv6 ports to IPv4, nil when the app has no port to forward.
func AppIPv6ForwardSection(s Settings, d orchestrators.ServiceDescription) map[string]string {
	a := d.App
	if len(a.IPv6ForwardPorts) == 0 || !s.isContainer() {
		return nil
	}
	return map[string]string{
		"type":          "docker",
		"image":         AppIPv6ForwardImage,
		"netns":         "container#01",
		"detach":        "true",
		"rm":            "true",
		"start_timeout": d.StartTimeout,
		"pull_timeout":  d.StartTimeout,
		"entrypoint":    "/bin/sh",
		"command":       "-c '" + a.IPv6ForwardScript + "'",
	}
}

// ApplyAppDockerRuntime puts the sandbox runtime on every container of the client's image; under
// the node's runtime a stateful app's containers get the nofile ulimit instead.
func ApplyAppDockerRuntime(svcsection Sections, d orchestrators.ServiceDescription) {
	a := d.App
	if a.Runtime == "" {
		n := a.Nofile
		if n <= 0 || !a.Config.AppStateful {
			return
		}
		for _, section := range svcsection {
			if section["image"] != AppImageReference {
				continue
			}
			if t := section["type"]; t != "docker" && t != "podman" {
				continue
			}
			section["run_args"] = strings.TrimSpace(section["run_args"] + fmt.Sprintf(" --ulimit nofile=%d:%d", n, n))
		}
		return
	}
	for _, section := range svcsection {
		if section["image"] != AppImageReference {
			continue
		}
		if t := section["type"]; t != "docker" && t != "podman" {
			continue
		}
		section["run_args"] = strings.TrimSpace(section["run_args"] + " --runtime=" + a.Runtime)
	}
}

// ValidateAppServiceSections refuses a line break in a section name, a keyword or a value: the
// INI writer would turn it into another keyword.
func ValidateAppServiceSections(svcsection map[string]map[string]string) error {
	names := make([]string, 0, len(svcsection))
	for name := range svcsection {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if strings.ContainsAny(name, "\r\n") {
			return fmt.Errorf("service section %q: line break refused", name)
		}
		section := svcsection[name]
		keys := make([]string, 0, len(section))
		for k := range section {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.ContainsAny(k, "\r\n") || strings.ContainsAny(section[k], "\r\n") {
				return fmt.Errorf("service keyword %s.%s: line break refused", name, k)
			}
		}
	}
	return nil
}
