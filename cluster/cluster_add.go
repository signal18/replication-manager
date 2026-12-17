// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 Cloud SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"maps"
	"net/mail"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/router/proxysql"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/s18log"
)

func (cluster *Cluster) AddSeededServer(srv string) error {
	if existing := cluster.declaredDBServer(srv); existing != "" {
		return fmt.Errorf("server %s is already declared in the cluster as %s", srv, existing)
	}
	if host, port, ok := strings.Cut(srv, ":"); ok {
		if err := cluster.RunAddMonitorScript(cluster.monitorHookDatabase(host, port, nil)); err != nil {
			return err
		}
	}

	if err := cluster.canAddDatabaseServer(); err != nil {
		return err
	}
	hosts := strings.Split(cluster.Conf.Hosts, ",")

	//Remove empty slices
	n := 0
	for i := range hosts {
		if hosts[i] != "" {
			hosts[n] = hosts[i]
			n++
		}
	}
	hosts = hosts[:n]
	hosts = append(hosts, srv)

	newHosts := strings.Join(hosts, ",")

	cluster.StateMachine.SetFailoverState()
	cluster.SetDbServerHosts(newHosts)
	cluster.recordServerAdded(srv, newHosts)
	cluster.newServerList()
	wg := new(sync.WaitGroup)
	wg.Add(1)
	go cluster.TopologyDiscover(wg)
	wg.Wait()
	cluster.StateMachine.RemoveFailoverState()
	return nil
}

// declaredDBServer returns the entry of db-servers-hosts that names the same database as srv
// ("" when none): host and port compared exactly, a missing port being the default one, so
// "db1" and "db1:3306" are the same server and "db1" is not "db11". Adding a server twice
// under two spellings made it a replica of itself at the next bootstrap.
func (cluster *Cluster) declaredDBServer(srv string) string {
	host, port := misc.SplitHostPort(strings.TrimSpace(srv))
	for _, h := range strings.Split(cluster.Conf.Hosts, ",") {
		if h = strings.TrimSpace(h); h == "" {
			continue
		}
		if eh, ep := misc.SplitHostPort(h); strings.EqualFold(eh, host) && ep == port {
			return h
		}
	}
	return ""
}

func (cluster *Cluster) AddDBTagConfig(tag string) {
	if !cluster.Configurator.HaveTag(configurator.TypeDB, tag) {
		cluster.Configurator.AddTag(configurator.TypeDB, tag)
		cluster.Conf.ProvTags = cluster.Configurator.TagsString(configurator.TypeDB)
		cluster.SetClusterCredentialsFromConfig()
	}
}

// SetDBTagsConfig replaces the database tags of a cluster whose servers are not
// provisioned yet: a new child takes its parent's (#2013). Nothing to apply live and no
// restart: the provisioning renders them.
func (cluster *Cluster) SetDBTagsConfig(tags []string) {
	cluster.Configurator.SetTags(configurator.TypeDB, append([]string(nil), tags...))
	cluster.Conf.ProvTags = cluster.Configurator.TagsString(configurator.TypeDB)
	cluster.SetClusterCredentialsFromConfig()
}

// addColumnstoreTag: the columnstore topology's servers (the UM) run ColumnStore,
// whose configuration is the mcs tag's ruleset (#2002), and load the replication plugin's
// checkpoints with LOAD DATA LOCAL INFILE, which the localinfile tag allows (#2015; the
// default security configuration sets local_infile = 0)
func (cluster *Cluster) addColumnstoreTag() {
	if !cluster.HasConfigTopoColumnstore() {
		return
	}
	for _, tag := range []string{"mcs", "localinfile"} {
		if !cluster.Configurator.HaveTag(configurator.TypeDB, tag) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Adding database tag %s for topology %s", tag, config.TopoColumnstore)
			cluster.AddDBTagConfig(tag)
		}
	}
}

// ProvisionMySQLGTIDTag is the database tag whose ruleset turns GTID on for MySQL and
// Percona (gtid-mode=ON, enforce-gtid-consistency=ON).
const ProvisionMySQLGTIDTag = "mysqlgtid"

// provDbImageIsMySQL tells whether the provisioned database image is MySQL or Percona
// Server, by the last segment of its repository (any registry): mysql, mysql-server,
// percona, percona-server. Not a Percona XtraDB Cluster image (Galera), nor a name that
// only contains mysql.
func (cluster *Cluster) provDbImageIsMySQL() bool {
	switch path.Base(dockerImageRepository(cluster.Conf.ProvDbImg)) {
	case "mysql", "mysql-server", "percona", "percona-server":
		return true
	}
	return false
}

// addMySQLGTIDTag: a MySQL or Percona cluster provisioned by replication-manager
// replicates on GTID (#2226). Without it a failover is positional: the replicas wait in
// maintenance on the dead master and the rejoins have no GTID position. Group
// replication has GTID from its own tag. Only while no database server answers (a new
// cluster, or all of them down): ProvisionServices also runs from Bootstrap on an
// existing cluster, and turning GTID on for a running server is an operator procedure
// (gtid_mode through OFF_PERMISSIVE and ON_PERMISSIVE), never a tag rendered behind its
// back for its next restart.
func (cluster *Cluster) addMySQLGTIDTag() {
	if !cluster.provDbImageIsMySQL() || cluster.Conf.MultiMasterGrouprep || cluster.Conf.MultiMasterWsrep || cluster.Configurator.HaveTag(configurator.TypeDB, ProvisionMySQLGTIDTag) {
		return
	}
	if cluster.hasDatabaseServerUp() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Database tag %s not added: database servers of %s are running, turning GTID on for them is an operator procedure", ProvisionMySQLGTIDTag, cluster.Name)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Adding database tag %s: a MySQL cluster is provisioned with GTID", ProvisionMySQLGTIDTag)
	cluster.AddDBTagConfig(ProvisionMySQLGTIDTag)
}

// hasDatabaseServerUp tells whether a database server of the cluster runs, or may run:
// any state but Failed, and Suspect only once the server answered in this process
// (neverAnswered: its version is no longer the placeholder it is created with), as a
// running server goes Suspect on one failed ping. ErrorAuth runs: it refuses our login. Limit: right after a
// restart of replication-manager, before the first ping, a running server is Suspect with
// no version yet and counts as down.
func (cluster *Cluster) hasDatabaseServerUp() bool {
	for _, s := range cluster.Servers {
		if s == nil || s.State == stateFailed {
			continue
		}
		if s.State == stateSuspect && s.neverAnswered() {
			continue
		}
		return true
	}
	return false
}

// ErrColumnstoreNoDynamic: the columnstore topology turns down prov-db-dynamic-resource and
// prov-db-apply-dynamic-config, which size and tune InnoDB (buffer pool, thread pool, IO
// threads): a ColumnStore server keeps its plan's resources, its memory sized by ColumnStore
// from the container's cgroup (#2018), or by the columnstore share of
// prov-db-memory-shared-pct where the moduleset renders it (CONFIGURATOR_ENGINE_MEMORY.md)
var ErrColumnstoreNoDynamic = errors.New("the columnstore topology has no dynamic resource nor dynamic configuration: its servers keep the plan's resources")

// disableColumnstoreDynamic turns the dynamic resource and configuration off on the
// columnstore topology, at load and when the topology is chosen.
func (cluster *Cluster) disableColumnstoreDynamic() {
	if !cluster.HasConfigTopoColumnstore() || (!cluster.Conf.ProvDBDynamicResource && !cluster.Conf.ProvDBApplyDynamicConfig) {
		return
	}
	cluster.Conf.ProvDBDynamicResource = false
	cluster.Conf.ProvDBApplyDynamicConfig = false
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Topology %s: prov-db-dynamic-resource and prov-db-apply-dynamic-config off", config.TopoColumnstore)
}

// ColumnstoreMinDBU: a ColumnStore server runs both roles (#2021), 1 DBU for the UM side
// (the server, DML and DDL processing) and 1 for the PM side (PrimProc, WriteEngineServer).
const ColumnstoreMinDBU = 2

// raiseColumnstoreDBU raises prov-db-dbu to ColumnstoreMinDBU when the columnstore topology
// is chosen, through the plan change (its pot and script decide, the resources follow the
// ratio); before provisioning only, never the contract of a running cluster.
func (cluster *Cluster) raiseColumnstoreDBU() {
	if cluster.IsProvision || cluster.Conf.ProvDbDbu >= ColumnstoreMinDBU {
		return
	}
	if err := cluster.ChangePlanUnits(PlanUnitDBU, ColumnstoreMinDBU-cluster.Conf.ProvDbDbu); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Topology %s needs %d DBU per server, prov-db-dbu stays %d: %s", config.TopoColumnstore, ColumnstoreMinDBU, cluster.Conf.ProvDbDbu, err)
	}
}

func (cluster *Cluster) AddDBTag(tag string, dynamic bool) {

	if !cluster.Configurator.HaveTag(configurator.TypeDB, tag) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Adding database tag %s ", tag)
		cluster.AddDBTagConfig(tag)
		cluster.markTagChanged(tag)
		if cluster.Conf.ProvDBApplyDynamicConfig || dynamic {
			for _, srv := range cluster.Servers {
				cmd := "mariadb_command"
				if !srv.IsMariaDB() {
					cmd = "mysql_command"
				}
				srv.GetDatabaseConfig()
				_, needrestart := srv.ExecScriptSQL(strings.Split(srv.GetDatabaseDynamicConfig(tag, cmd), ";"))
				if needrestart {
					if tag == "nosplitpath" {
						srv.SetConfigPathCookie()
					} else {
						srv.SetRestartCookie()
					}
				}
			}
		} else {
			cluster.SetDBRestartCookie()
		}

		cluster.SetConfigChangeCookie()
	}

}

func (cluster *Cluster) AddProxyTag(tag string) {
	cluster.Configurator.AddTag(configurator.TypeProxy, tag)
	cluster.Conf.ProvProxTags = cluster.Configurator.TagsString(configurator.TypeProxy)
	cluster.SetClusterCredentialsFromConfig()
	cluster.SetProxiesRestartCookie()
}

func (cluster *Cluster) AddSeededProxy(prx string, srv string, port string, user string, password string) error {
	if err := cluster.RunAddMonitorScript(cluster.monitorHookProxy(prx, srv, port, nil)); err != nil {
		return err
	}
	switch prx {
	case config.ConstProxyHaproxy:
		cluster.Conf.HaproxyOn = true
		if strings.Contains(cluster.Conf.HaproxyHosts, srv) {
			return errors.New("Proxy already exists")
		}
		// The flag default "127.0.0.1" is the on-premise local proxy, a placeholder for a
		// cluster created through the API (it inherits the global configuration): the first
		// real proxy REPLACES it, else the orchestrator refuses the name ("invalid name
		// 127.0.0.1 (rfc952)") and the real one is never provisioned (tamarin, 2026-10-07).
		if strings.TrimSpace(cluster.Conf.HaproxyHosts) == "127.0.0.1" {
			cluster.Conf.HaproxyHosts = ""
		}
		if cluster.Conf.HaproxyHosts != "" {
			cluster.Conf.HaproxyHosts = cluster.Conf.HaproxyHosts + "," + srv
		} else {
			cluster.Conf.HaproxyHosts = srv
		}
	case config.ConstProxyMaxscale:
		cluster.Conf.MxsOn = true
		cluster.Conf.MxsPort = port
		if strings.Contains(cluster.Conf.MxsHost, srv) {
			return errors.New("Proxy already exists")
		}
		if user != "" || password != "" {
			cluster.Conf.MxsUser = user
			cluster.Conf.MxsPass = password
		}
		if cluster.Conf.MxsHost != "" {
			cluster.Conf.MxsHost = cluster.Conf.MxsHost + "," + srv
		} else {
			cluster.Conf.MxsHost = srv
		}
	case config.ConstProxySqlproxy:
		cluster.Conf.ProxysqlOn = true
		cluster.Conf.ProxysqlPort = port
		if strings.Contains(cluster.Conf.ProxysqlHosts, srv) {
			return errors.New("Proxy already exists")
		}
		if user != "" || password != "" {
			cluster.Conf.ProxysqlUser = user
			cluster.Conf.ProxysqlPassword = password
			cluster.setAddedProxysqlCredential(user, password)
		}

		if cluster.Conf.ProxysqlHosts != "" {
			cluster.Conf.ProxysqlHosts = cluster.Conf.ProxysqlHosts + "," + srv
		} else {
			cluster.Conf.ProxysqlHosts = srv
		}
	case config.ConstProxySpider:
		if strings.Contains(cluster.Conf.MdbsProxyHosts, srv+":"+port) {
			return errors.New("Proxy already exists")
		}
		if user != "" || password != "" {
			cluster.Conf.MdbsProxyCredential = user + ":" + password
		}
		cluster.Conf.MdbsProxyOn = true
		if cluster.Conf.MdbsProxyHosts != "" {
			cluster.Conf.MdbsProxyHosts = cluster.Conf.MdbsProxyHosts + "," + srv + ":" + port
		} else {
			cluster.Conf.MdbsProxyHosts = srv + ":" + port
		}
	}
	cluster.SetClusterProxyCredentialsFromConfig()
	cluster.StateMachine.SetFailoverState()
	cluster.Lock()
	cluster.newProxyList()
	cluster.Unlock()
	cluster.StateMachine.RemoveFailoverState()
	return nil
}

// setAddedProxysqlCredential keeps the login a ProxySQL is added with (service plan, proxies
// copied from a cluster head, gRPC) where the proxy reads it: the proxysql-user and
// proxysql-password secrets (GetProxysqlUser), written through the credential chain so they
// survive a restart. A chain that refuses the change leaves them set in memory only.
func (cluster *Cluster) setAddedProxysqlCredential(user string, password string) {
	var changes []credstore.Change
	if user != "" {
		changes = append(changes, credstore.Change{Key: "proxysql-user", Value: user})
	}
	if password != "" {
		changes = append(changes, credstore.Change{Key: "proxysql-password", Value: password})
	}
	if err := cluster.CredentialChain().SetAll(changes...); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxySQL, config.LvlWarn, "ProxySQL login of the added proxy kept in memory only, the credential chain refused it: %s", err)
		for _, ch := range changes {
			cluster.Conf.Secrets.Set(ch.Key, config.Secret{Value: ch.Value, OldValue: cluster.Conf.Secrets.Get(ch.Key).Value})
		}
		return
	}
	cluster.MarkSecretVersionStoreDirty()
}

type UserForm struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Roles    string `json:"roles"`
	Grants   string `json:"grants"`
}

func (cluster *Cluster) FilterGrants(grants string, delegator *APIUser) string {
	user := new(APIUser)
	cluster.SetUserGrants(user, grants)

	for grant, v := range delegator.Grants {
		if !v {
			user.Grants[grant] = false
		}
	}

	allow, _ := config.GetCompactGrants(user.Grants)

	return strings.Join(allow, " ")
}

// replaceUserDiscard returns the external discard list without the user's entries, plus the entry
// that records "no alert email" when the user's new grants do not hold alert-mail-receiver
// (alertMailDiscard).
func (cluster *Cluster) replaceUserDiscard(list, user, grants string) string {
	entries := make([]string, 0)
	for _, entry := range strings.Split(list, ",") {
		if entry == "" {
			continue
		}
		if useracl, _, _, _ := misc.SplitAcls(entry); useracl != user {
			entries = append(entries, entry)
		}
	}
	if discard := cluster.alertMailDiscard(user, grants); discard != "" {
		entries = append(entries, discard)
	}
	return strings.Join(entries, ",")
}

// alertedRoles are the roles whose defaults grant alert-mail-receiver (issue #2313).
var alertedRoles = []string{config.RoleSysOps, config.RoleDBOps, config.RoleExtSysOps, config.RoleExtDBOps, config.RoleSponsor}

// AppendGrants adds a role's grants to a user's. A user already holding one of the alerted roles
// keeps its alert-mail-receiver decision (issue #2313): re-applying role defaults (a subscription
// accepted again, a DbOps set again) must not undo a removal; a first alerted role brings the
// role's default.
func (cluster *Cluster) AppendGrants(grants string, user *APIUser) string {
	// the user may be an entry read from APIUsers: its map is the live one, readers check it
	user.Grants = maps.Clone(user.Grants)
	alertDecision, alerted := user.Grants[config.GrantAlertMailReceiver], slices.ContainsFunc(alertedRoles, func(r string) bool { return user.Roles[r] })
	cluster.SetUserGrants(user, grants)
	if alerted {
		user.Grants[config.GrantAlertMailReceiver] = alertDecision
	}
	allow, _ := config.GetCompactGrants(user.Grants)
	return strings.Join(allow, " ")
}

func (cluster *Cluster) AppendRoles(roles string, user *APIUser) string {
	// visitor is the default of a user without any other role (LoadAPIUsers):
	// kept next to a real role it would be saved in the entry and hide the
	// operator buttons (#1971). A real role drops it, and it is never added
	// next to one.
	// The user may be an entry read from APIUsers: its map is the live one, readers check it.
	if user.Roles = maps.Clone(user.Roles); user.Roles == nil {
		user.Roles = map[string]bool{}
	}
	for _, role := range strings.Fields(roles) {
		if role == config.RoleVisitor {
			continue
		}
		user.Roles[role] = true
		delete(user.Roles, config.RoleVisitor)
	}
	if len(user.Roles) == 0 && slices.Contains(strings.Fields(roles), config.RoleVisitor) {
		user.Roles[config.RoleVisitor] = true
	}

	return strings.Join(config.GetCompactRoles(user.Roles), " ")
}

func (cluster *Cluster) AddUser(userform UserForm, delegator string, reloadACL bool) error {
	return cluster.addUser(userform, delegator, reloadACL, true)
}

// AddAPIUser adds an account through the users/add API and the GUI (#2359). On a Cloud18
// instance, an email added without a password is a Cloud18 identity: it is added SSO-only
// (AddSSOOnlyUser), since a random password would make it local-only (IsLocalOnlyAccount) and
// every SSO session of it (a Cloud18 login, another instance's realm token) would be refused.
// Anything else gets AddUser's password: the given one, or a random one users/send-credentials
// sends.
func (cluster *Cluster) AddAPIUser(userform UserForm, delegator string, reloadACL bool) error {
	if cluster.isSSOOnlyAdd(userform) {
		return cluster.AddSSOOnlyUser(userform, delegator, reloadACL)
	}
	return cluster.AddUser(userform, delegator, reloadACL)
}

// isSSOOnlyAdd: no password given, a Cloud18 instance, and the user is an email (the check of
// the alert recipients, cluster_mail.go).
func (cluster *Cluster) isSSOOnlyAdd(userform UserForm) bool {
	if userform.Password != "" || !cluster.Conf.Cloud18 {
		return false
	}
	a, err := mail.ParseAddress(userform.Username)
	return err == nil && a.Address == userform.Username
}

// AddSSOOnlyUser adds an account with no password: it can only act through an
// SSO (GitLab) login, never with a local password (isValidACL,
// IsLocalOnlyAccount). Used for self-service sponsors (issue #1838).
func (cluster *Cluster) AddSSOOnlyUser(userform UserForm, delegator string, reloadACL bool) error {
	userform.Password = ""
	return cluster.addUser(userform, delegator, reloadACL, false)
}

func (cluster *Cluster) addUser(userform UserForm, delegator string, reloadACL bool, generatePassword bool) error {
	user := userform.Username
	roles := userform.Roles
	grants := userform.Grants
	// Honour an explicitly-provided password (e.g. the derived system API key, or the
	// password secretLoginHandler already passes); only generate one when none is given.
	// Backward-compatible: callers that leave Password empty still get a random password,
	// unless the caller asked for a passwordless (SSO-only) account.
	pass := userform.Password
	if cluster.IsCloud18Identity(user) {
		// the instance's Cloud18 identity signs in with Cloud18 only: never a local password
		pass, generatePassword = "", false
	}
	if pass == "" && generatePassword {
		pass, _ = cluster.GeneratePassword()
	}

	if delegator != "admin" {
		duser, dok := cluster.GetAPIUsers()[delegator]
		if !dok {
			return fmt.Errorf("Delegator %s is not exist in cluster", delegator)
		}

		r := duser.Roles[config.RoleSysOps]
		if !r {
			grants = cluster.FilterGrants(grants, &duser)
		}
	}

	if _, ok := cluster.GetAPIUsers()[user]; ok {
		return fmt.Errorf("User %s already exist ", user)
		// cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "User %s already exist ", user)
	} else {
		external := user + ":" + pass
		if current := cluster.stripCloud18IdentityPassword(cluster.Conf.GetDecryptedValue("api-credentials-external")); current != "" {
			external = current + "," + external
		}
		if err := cluster.CredentialChain().Set("api-credentials-external", external); err != nil {
			return err
		}
		cluster.Conf.APIUsersExternal = external
		// recorded by the save callback, so the next start reads the account back (#2358)
		cluster.MarkSecretVersionStoreDirty()

		// Assign ACL before reloading
		new_acl := user + ":" + grants + ":" + cluster.Name
		if roles != "" {
			new_acl = new_acl + ":" + roles
		}

		if cluster.Conf.APIUsersACLAllowExternal == "" {
			cluster.Conf.APIUsersACLAllowExternal = new_acl
		} else {
			cluster.Conf.APIUsersACLAllowExternal = cluster.Conf.APIUsersACLAllowExternal + "," + new_acl
		}
		// A discard entry left by an earlier account of the same name (DropUser keeps them) would
		// strip the new grants at the reload.
		cluster.Conf.APIUsersACLDiscardExternal = cluster.replaceUserDiscard(cluster.Conf.APIUsersACLDiscardExternal, user, grants)

		if reloadACL {
			cluster.LoadAPIUsers()
			cluster.SaveAcls()
			cluster.ConfigManager.SaveConfig(cluster, false)
		}

		msg := fmt.Sprintf("user %q added to cluster %q by delegator %q with grants [%s]", user, cluster.Name, delegator, grants)
		cluster.LogSecurity.Add(s18log.HttpMessage{
			Group:     cluster.Name,
			Level:     config.LvlInfo,
			Timestamp: time.Now().Format("2006/01/02 15:04:05"),
			Text:      msg,
			Module:    config.ConstLogModUncategorized,
		})
		if cluster.SecurityLogrus != nil {
			cluster.SecurityLogrus.WithField("user", user).WithField("delegator", delegator).Info(msg)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[security] %s", msg)
		}
	}

	return nil
}

// stripCloud18IdentityPassword returns the credential list (user:password,...) with the
// password of the instance's Cloud18 identity removed (user: kept, passwordless): an older
// release generated one for it at every cluster add.
func (cluster *Cluster) stripCloud18IdentityPassword(list string) string {
	if cluster.Conf == nil || cluster.Conf.Cloud18GitUser == "" || list == "" {
		return list
	}
	entries := strings.Split(list, ",")
	for i, e := range entries {
		if u, _, ok := strings.Cut(strings.TrimSpace(e), ":"); ok && cluster.IsCloud18Identity(u) {
			entries[i] = u + ":"
		}
	}
	return strings.Join(entries, ",")
}

func (cluster *Cluster) UpdateUser(userform UserForm, delegator string, reloadACL bool) error {
	list := cluster.Conf.APIUsersACLAllowExternal
	xlist := cluster.Conf.APIUsersACLDiscardExternal

	user := userform.Username
	roles := userform.Roles
	grants := userform.Grants

	auser, ok := cluster.GetAPIUsers()[user]

	if delegator != "admin" {
		duser, dok := cluster.GetAPIUsers()[delegator]
		if !dok {
			return fmt.Errorf("Delegator %s is not exist in cluster", delegator)
		}

		r := duser.Roles[config.RoleSysOps]
		if !r {
			// The entry below now persists (it is appended when missing), so a
			// delegator below sysops must not rewrite a sysops account (admin, the
			// Cloud18 git user): its change used to vanish at the next reload.
			if ok && auser.Roles[config.RoleSysOps] {
				return fmt.Errorf("Delegator %s is not sysops: unable to update sysops user %s", delegator, user)
			}
			grants = cluster.FilterGrants(grants, &duser)
		}
	}

	if !ok {
		return fmt.Errorf("User %s is not exist in cluster. Unable to update roles and grants", user)
		// cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "User %s is not exist in cluster. Unable to update roles and grants", user)
	} else {
		user_acl := user + ":" + grants + ":" + cluster.Name
		if roles != "" {
			user_acl = user_acl + ":" + roles
		}

		// A user holding credentials without an entry of its own (admin, from the
		// main api-credentials, once a new cluster blanked its external ACL) gets
		// one appended: rewriting only an existing entry left the update in memory,
		// and the next LoadAPIUsers rebuilt the user as a visitor.
		new_acls := make([]string, 0)
		found := false
		for _, acl := range strings.Split(list, ",") {
			if acl == "" {
				continue
			}
			useracl, _, _, _ := misc.SplitAcls(acl)
			if useracl == user {
				acl = user_acl
				found = true
			}
			new_acls = append(new_acls, acl)
		}
		if !found {
			new_acls = append(new_acls, user_acl)
		}

		cluster.Conf.APIUsersACLAllowExternal = strings.Join(new_acls, ",")

		cluster.Conf.APIUsersACLDiscardExternal = cluster.replaceUserDiscard(xlist, user, grants)

		// the entry's maps are the live map's: readers check them, so they are copied first
		auser.Grants, auser.Roles = maps.Clone(auser.Grants), maps.Clone(auser.Roles)
		cluster.SetUserGrants(&auser, grants)
		cluster.SetUserRoles(&auser, roles)
		cluster.setAPIUser(user, auser)

		if reloadACL {
			cluster.LoadAPIUsers()
			cluster.SaveAcls()
			cluster.ConfigManager.SaveConfig(cluster, false)
		}

		msg := fmt.Sprintf("user %q updated in cluster %q by delegator %q with grants [%s]", user, cluster.Name, delegator, grants)
		cluster.LogSecurity.Add(s18log.HttpMessage{
			Group:     cluster.Name,
			Level:     config.LvlInfo,
			Timestamp: time.Now().Format("2006/01/02 15:04:05"),
			Text:      msg,
			Module:    config.ConstLogModUncategorized,
		})
		if cluster.SecurityLogrus != nil {
			cluster.SecurityLogrus.WithField("user", user).WithField("delegator", delegator).Info(msg)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[security] %s", msg)
		}
	}

	return nil
}

func (cluster *Cluster) DropUser(userform UserForm, reloadACL bool) error {
	user := userform.Username

	if _, ok := cluster.GetAPIUsers()[user]; !ok {
		return fmt.Errorf("User %s is not exist in cluster", user)
		// cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "User %s is not exist in cluster. Unable to update roles and grants", user)
	} else {
		// the credentials as the chain holds them (what LoadAPIUsers and the next start read),
		// not only the config field: kept there, a removed account came back at the next start
		// (#2358)
		new_cred := make([]string, 0)
		for _, cred := range strings.Split(cluster.Conf.GetDecryptedValue("api-credentials-external"), ",") {
			if cred == "" {
				continue
			}
			auser, _ := misc.SplitPair(cred)
			if auser != user {
				new_cred = append(new_cred, cluster.stripCloud18IdentityPassword(cred))
			}
		}
		if err := cluster.CredentialChain().Set("api-credentials-external", strings.Join(new_cred, ",")); err != nil {
			return err
		}

		cluster.deleteAPIUser(user)
		cluster.Conf.APIUsersExternal = strings.Join(new_cred, ",")
		cluster.MarkSecretVersionStoreDirty()
		if reloadACL {
			cluster.SaveAcls()
			cluster.ConfigManager.SaveConfig(cluster, false)
		}

		msg := fmt.Sprintf("user %q removed from cluster %q", user, cluster.Name)
		cluster.LogSecurity.Add(s18log.HttpMessage{
			Group:     cluster.Name,
			Level:     config.LvlInfo,
			Timestamp: time.Now().Format("2006/01/02 15:04:05"),
			Text:      msg,
			Module:    config.ConstLogModUncategorized,
		})
		if cluster.SecurityLogrus != nil {
			cluster.SecurityLogrus.WithField("user", user).Info(msg)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[security] %s", msg)
		}
	}

	return nil
}

func (cluster *Cluster) AddShardingHostGroup(proxy *MariadbShardProxy) error {
	if cluster.Conf.ClusterHead != "" {
		return nil
	}
	for _, pri := range cluster.Proxies {
		if pr, ok := pri.(*ProxySQLProxy); ok {
			cluster.AddShardProxy(pr, proxy)
		}
	}
	return nil
}

func (cluster *Cluster) AddShardingQueryRules(schema string, table string) error {
	if cluster.Conf.ClusterHead != "" {
		return nil
	}
	for _, pri := range cluster.Proxies {
		if pr, ok := pri.(*ProxySQLProxy); ok {
			var qr proxysql.QueryRule
			var qrs []proxysql.QueryRule
			qr.Id = misc.Hash("dml." + schema + "." + table)
			qr.Active = 1
			qr.Match_Pattern.String = "SELECT|DELETE|UPDATE|INSERT|REPLACE .* " + table + " .*"
			qr.Apply = 1
			qr.DestinationHostgroup.Int64 = 999
			qrs = append(qrs, qr)
			pr.AddQueryRulesProxysql(qrs)
		}
	}
	return nil
}

// InheritAPIUsers gives the cluster the API accounts of from (a child cluster those of its
// parent): every account from has and the cluster has not, with the same roles and grants and the
// same credential (a password-less, SSO-only account stays one), never the instance's own
// accounts (admin, system), which every cluster already has. The owners of a parent see and run
// its children; without it a child created by the API (as admin) was invisible to them in the GUI.
// It returns the accounts added.
func (cluster *Cluster) InheritAPIUsers(from *Cluster) ([]string, error) {
	if from == nil {
		return nil, nil
	}
	var added []string
	for name := range from.GetAPIUsers() {
		if name == "admin" || name == "system" {
			continue
		}
		ok, err := cluster.copyAPIUser(from, name)
		if err != nil {
			return added, err
		}
		if ok {
			added = append(added, name)
		}
	}
	if len(added) > 0 {
		cluster.LoadAPIUsers()
		cluster.SaveAcls()
	}
	return added, nil
}

// CopyAPIUser gives the cluster the account name of from, with the same roles and grants and the
// same credential (a password-less, SSO-only account stays one), when from has it and the cluster
// has not; it returns whether the account was added. The ACL is reloaded and saved.
func (cluster *Cluster) CopyAPIUser(from *Cluster, name string) (bool, error) {
	ok, err := cluster.copyAPIUser(from, name)
	if ok {
		cluster.LoadAPIUsers()
		cluster.SaveAcls()
	}
	return ok, err
}

// copyAPIUser is CopyAPIUser without the ACL reload, for a caller that copies several accounts.
func (cluster *Cluster) copyAPIUser(from *Cluster, name string) (bool, error) {
	if from == nil {
		return false, nil
	}
	u, ok := from.GetAPIUsers()[name]
	if !ok {
		return false, nil
	}
	if _, have := cluster.GetAPIUsers()[name]; have {
		return false, nil
	}
	form := UserForm{Username: name, Password: u.Password, Roles: enabledKeys(u.Roles), Grants: enabledKeys(u.Grants)}
	if err := cluster.addUser(form, "admin", false, false); err != nil {
		return false, fmt.Errorf("account %s of %s: %w", name, from.Name, err)
	}
	return true, nil
}

// enabledKeys is the set keys of m, sorted, space separated (the form of a grant or role list).
func enabledKeys(m map[string]bool) string {
	var out []string
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}
