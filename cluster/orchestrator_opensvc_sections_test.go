package cluster

import (
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	osvcbackend "github.com/signal18/replication-manager/plugins/orchestrators/opensvc"
)

// The sections of a database server's OpenSVC definition, one at a time, for the tests that
// check one of them: each is the section of the whole definition the backend translates from the
// server's description (osvcbackend.DatabaseSections), never a rendering of its own.

// openSVCTestServer is the server a cluster-level section is read for: the first server, or a
// bare one on port.
func (cluster *Cluster) openSVCTestServer(port string) *ServerMonitor {
	if len(cluster.Servers) > 0 && cluster.Servers[0] != nil && port == "" {
		return cluster.Servers[0]
	}
	if port == "" {
		port = "3306"
	}
	return &ServerMonitor{ClusterGroup: cluster, Port: port, Name: "db1", URL: "db1:" + port}
}

func (server *ServerMonitor) openSVCTestDescription(edit func(d *ServiceDescription)) ServiceDescription {
	d := server.ClusterGroup.describeDatabase(server, false, nil)
	if edit != nil {
		edit(&d)
	}
	return d
}

func (server *ServerMonitor) OpenSVCGetDBDefaultSection() map[string]string {
	return osvcbackend.DatabaseDefaultSection(server.ClusterGroup.openSVCSettings(), server.openSVCTestDescription(nil))
}

func (server *ServerMonitor) OpenSVCGetDBContainerSection() map[string]string {
	return osvcbackend.DatabaseContainerSection(server.ClusterGroup.openSVCSettings(), server.openSVCTestDescription(nil))
}

func (server *ServerMonitor) OpenSVCGetDBContainerEnvironment() string {
	return osvcbackend.DatabaseContainerEnvironment(server.openSVCTestDescription(nil).Database)
}

func (server *ServerMonitor) OpenSVCGetJobsContainerSection() map[string]string {
	return osvcbackend.JobsContainerSection(server.ClusterGroup.openSVCSettings(), server.openSVCTestDescription(nil))
}

// openSVCGetJobsContainerSection is the jobs container with the xtrabackup helper image already
// resolved.
func (server *ServerMonitor) openSVCGetJobsContainerSection(xtrabackupImage string) map[string]string {
	return osvcbackend.JobsContainerSection(server.ClusterGroup.openSVCSettings(), server.openSVCTestDescription(func(d *ServiceDescription) {
		d.Database.XtrabackupImage = xtrabackupImage
		d.Database.XtrabackupPath = server.ClusterGroup.xtrabackupBundlePathForImage(xtrabackupImage)
	}))
}

func (server *ServerMonitor) applyDBFailoverPlacement(svcsection map[string]map[string]string, nodes []string) error {
	cluster := server.ClusterGroup
	d := cluster.describeDatabase(server, true, nodes)
	return osvcbackend.ApplyDatabaseFailoverPlacement(osvcbackend.Sections(svcsection), d, cluster.openSVCLog)
}

func (cluster *Cluster) OpenSVCGetVolumeDataSection() map[string]string {
	return osvcbackend.DatabaseVolumeDataSection(cluster.openSVCTestServer("").openSVCTestDescription(nil))
}

func (cluster *Cluster) openSVCGetVolumeDataSection(xtrabackupImage string) map[string]string {
	return osvcbackend.DatabaseVolumeDataSection(cluster.openSVCTestServer("").openSVCTestDescription(func(d *ServiceDescription) { d.Database.XtrabackupImage = xtrabackupImage }))
}

func (cluster *Cluster) openSVCGetColumnstoreShmSection() map[string]string {
	return osvcbackend.ColumnstoreShmSection(cluster.openSVCTestServer("").openSVCTestDescription(nil))
}

func (cluster *Cluster) OpenSVCGetJobsVolumeSecret() map[string]string {
	return osvcbackend.JobsVolumeSecret(cluster.openSVCTestServer("").openSVCTestDescription(nil).Database)
}

func (cluster *Cluster) OpenSVCGetDBInitContainerSection(port string) map[string]string {
	return osvcbackend.DatabaseInitContainerSection(cluster.openSVCSettings(), cluster.openSVCTestServer(port).openSVCTestDescription(nil))
}

func (cluster *Cluster) OpenSVCGetXtrabackupBundleContainerSection() map[string]string {
	return osvcbackend.XtrabackupBundleContainerSection(cluster.openSVCSettings(), cluster.openSVCTestServer("").openSVCTestDescription(nil))
}

func openSVCAddEnginesBundleToJobsContainer(svccontainer map[string]string, engines []string) {
	osvcbackend.AddEnginesBundleToJobsContainer(svccontainer, engines)
}

func systemdEscape(s string) string { return osvcbackend.SystemdEscape(s) }

func (cluster *Cluster) openSVCProxyContainerSection(c ProxyContainer) map[string]string {
	return osvcbackend.ProxyContainerSection(cluster.openSVCSettings(), cluster.openSVCProxySettings(), orchestratorProxyContainer(c))
}

func (cluster *Cluster) openSVCAddProxyKindSections(svcsection map[string]map[string]string, pri DatabaseProxy) {
	osvcbackend.AddProxyKindSections(cluster.openSVCSettings(), cluster.openSVCProxySettings(), osvcbackend.Sections(svcsection), cluster.describeProxy(pri, ""))
}

func (cluster *Cluster) applyProxyFailoverPlacement(svcsection map[string]map[string]string, pri DatabaseProxy, pools []opensvc.PoolInfo, poolsErr error) {
	d := cluster.describeProxy(pri, "")
	d.Placement.Nodes = cluster.proxyFailoverNodes(pri.GetAgent())
	osvcbackend.ApplyProxyFailoverPlacement(osvcbackend.Sections(svcsection), d, openSVCPools(pools), poolsErr, cluster.openSVCLog)
}

// The sections of an app's OpenSVC definition, for the tests that check one of them.

func (cluster *Cluster) openSVCTestAppDescription(app *App) ServiceDescription {
	return cluster.describeApp(app)
}

func (cluster *Cluster) OpenSVCGetAppDefaultSection(app *App) map[string]string {
	d := ServiceDescription{Name: app.Name, App: &orchestrators.AppService{Config: app.AppConfig,
		Agents: cluster.GetAppAgents(app.AppConfig), Engine: isDatabaseEngineApp(app.AppConfig)}}
	return osvcbackend.AppDefaultSection(cluster.openSVCSettings(), d)
}

func (cluster *Cluster) OpenSVCGetAppContainerSection(app *App) (map[string]string, error) {
	return osvcbackend.AppContainerSection(cluster.openSVCSettings(), cluster.describeApp(app), cluster.openSVCAppLog)
}

// openSVCTestAppConfig is the app's configuration, an empty one for a bare test app.
func openSVCTestAppConfig(app *App) *config.AppConfig {
	if app.AppConfig != nil {
		return app.AppConfig
	}
	return &config.AppConfig{Deployment: config.NewDeploymentConfig()}
}

func (cluster *Cluster) OpenSVCGetAppGitInitContainerSection(app *App, gc *config.GitClone) map[string]string {
	d := ServiceDescription{Name: app.Name, StartTimeout: app.GetStartTimeout(), App: &orchestrators.AppService{Config: openSVCTestAppConfig(app),
		GitPassword: map[string]bool{gc.Name: cluster.Conf.GetDecryptedPassword(gc.Name, gc.GitPass) != ""}}}
	return osvcbackend.AppGitInitContainerSection(cluster.openSVCSettings(), d, gc)
}

func (cluster *Cluster) OpenSVCGetAppS3MountContainerSection(app *App, s3m *config.S3Mount) map[string]string {
	d := ServiceDescription{Name: app.Name, App: &orchestrators.AppService{Config: openSVCTestAppConfig(app)}}
	return osvcbackend.AppS3MountContainerSection(cluster.openSVCSettings(), d, s3m, cluster.openSVCAppLog)
}

func (cluster *Cluster) GetOpenSVCDeploymentPathMapping(app *App) string {
	return osvcbackend.AppDeploymentPathMapping(app.Name, app.GetAppConfig(), cluster.openSVCAppLog)
}

func openSVCAppVolumeSection(vol *config.Volume, pathmap map[string][]string, shared bool) map[string]string {
	return osvcbackend.AppVolumeSection(vol, pathmap, shared)
}

func isFailoverPool(poolSet map[string]opensvc.PoolInfo, name string) bool {
	set := make(map[string]osvcbackend.PoolInfo, len(poolSet))
	for k, p := range poolSet {
		set[k] = osvcbackend.PoolInfo{Name: p.Name, Shared: p.Shared, Capabilities: p.Capabilities}
	}
	return osvcbackend.IsFailoverPool(set, name)
}

func appSecretsEnvironment(app *App) string {
	if app == nil {
		return ""
	}
	return osvcbackend.AppSecretsEnvironment(ServiceDescription{Name: app.Name, App: &orchestrators.AppService{Config: openSVCTestAppConfig(app)}})
}

func (cluster *Cluster) openSVCAddAppJobsSections(svcsection map[string]map[string]string, app *App, containernum *int) {
	osvcbackend.AddAppJobsSections(cluster.openSVCSettings(), osvcbackend.Sections(svcsection), cluster.describeApp(app), containernum, cluster.openSVCAppLog)
}

func (cluster *Cluster) openSVCAddAppReloadSection(svcsection map[string]map[string]string, app *App) {
	osvcbackend.AddAppReloadSection(cluster.openSVCSettings(), osvcbackend.Sections(svcsection), cluster.describeApp(app))
}

func (cluster *Cluster) openSVCAppIPv6ForwardSection(app *App) map[string]string {
	a := &orchestrators.AppService{Config: openSVCTestAppConfig(app)}
	if ports := cluster.appIPv6ForwardPorts(app); len(ports) > 0 {
		a.IPv6ForwardPorts, a.IPv6ForwardScript = ports, appIPv6ForwardScript(ports)
	}
	return osvcbackend.AppIPv6ForwardSection(cluster.openSVCSettings(), ServiceDescription{Name: app.Name, StartTimeout: app.GetStartTimeout(), App: a})
}

func (cluster *Cluster) applyAppDockerRuntime(svcsection map[string]map[string]string, app *App) error {
	d := cluster.describeApp(app)
	if d.App.RuntimeErr != nil {
		return d.App.RuntimeErr
	}
	osvcbackend.ApplyAppDockerRuntime(osvcbackend.Sections(svcsection), d)
	return nil
}

func (cluster *Cluster) OpenSVCGetAppSensorContainerSection(app *App, scriptKey string) map[string]string {
	d := ServiceDescription{Name: app.Name, Namespace: cluster.Name, StartTimeout: app.GetStartTimeout(),
		App: &orchestrators.AppService{Config: openSVCTestAppConfig(app), SensorScriptKey: scriptKey}}
	return osvcbackend.AppSensorContainerSection(cluster.openSVCSettings(), d)
}

func (cluster *Cluster) OpenSVCGetAppVolumeSections(basemap map[string]map[string]string, app *App) (map[string]map[string]string, error) {
	if app.AppConfig == nil {
		return basemap, nil
	}
	d := cluster.describeApp(app)
	var pools []osvcbackend.PoolInfo
	if len(app.AppConfig.Deployment.Storages.Volumes) > 0 {
		list, err := cluster.OpenSVCGetPoolInfoListFresh()
		d.App.PoolsErr = err
		pools = openSVCPools(list)
	}
	if err := osvcbackend.AppVolumeSections(osvcbackend.Sections(basemap), d, pools, cluster.openSVCLog); err != nil {
		return nil, err
	}
	return basemap, nil
}
