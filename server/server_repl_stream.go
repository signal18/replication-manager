// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	repmanmcp "github.com/signal18/replication-manager/mcp"
)

// The account an S3 CDC link runs as (#2473), recorded on the link (replication-plugin-publish-
// cloud18-user on the source, replication-plugin-feed-cloud18-user on the destination) with who
// started it (replication-plugin-*-started-by), both in the link's state (CINF0042):
//   - a Cloud18 user who starts it: the link runs as that account (the registered user is not
//     asked to type its credential again: repman holds it);
//   - an instance admin (the global-admin grant), or an agent through the admin API: the link
//     runs as the account this replication-manager is registered with, repman signing in on the
//     server side with that account's credential it keeps in its versioned secret store
//     (cloud18-gitlab-password, its kept login), never another user's identity;
//   - any other user: refused, as before.
// A link recorded for one account is not started by another (its folder would change silently):
// the record is cleared first. A provider with its own keys has no account.

// replStreamCaller is who starts a link: the account and whether it is a Cloud18 one.
type replStreamCaller struct {
	User    string
	Cloud18 bool
	// Admin: an instance admin (the global-admin grant), who starts a link as the registered account
	Admin bool
}

// requestCloud18Account is the caller of a REST request.
func (repman *ReplicationManager) requestCloud18Account(r *http.Request) replStreamCaller {
	claims, err := repman.GetJWTClaims(r)
	if err != nil {
		return replStreamCaller{}
	}
	c := replStreamCaller{User: claims["User"], Admin: repman.isAdminUser(claims["User"])}
	switch claims["AuthType"] {
	case "SSO":
		c.Cloud18 = true
	case "Token":
		if t, ok := repman.lookupVerifiedAPIToken(r); ok {
			c.Cloud18 = repman.apiTokenOwnerIsSSO(t)
		}
	}
	return c
}

// mcpCloud18Account is the caller of an MCP tool.
func (repman *ReplicationManager) mcpCloud18Account(p *repmanmcp.Principal) replStreamCaller {
	if p == nil {
		return replStreamCaller{}
	}
	c := replStreamCaller{User: p.User, Admin: repman.isAdminUser(p.User)}
	if t, ok := p.Auth.(*APIToken); ok && t != nil {
		c.Cloud18 = repman.apiTokenOwnerIsSSO(t)
	} else {
		c.Cloud18 = p.AuthMethod == "oidc" || p.Cloud18Login != "" || p.Cloud18Token != ""
	}
	return c
}

// replStreamStart says which side a setting change starts ("" none): a provider set, or the
// link switched on (value "on", or a toggle while off).
func replStreamStart(cl *cluster.Cluster, setting, value string, switching bool) (side, provider string) {
	on := func(cur bool) bool { return value == "on" || (value == "" && !cur) }
	switch {
	case !switching && setting == "replication-plugin-publish-s3-provider" && strings.TrimSpace(value) != "":
		return "publish", value
	case !switching && setting == "replication-plugin-feed-s3-provider" && strings.TrimSpace(value) != "":
		return "feed", value
	case switching && setting == "replication-plugin-publish-enabled" && on(cl.Conf.ReplicationPluginPublishEnabled):
		return "publish", cl.Conf.ReplicationPluginPublishS3Provider
	case switching && setting == "replication-plugin-feed-enabled" && on(cl.Conf.ReplicationPluginFeedEnabled):
		return "feed", cl.Conf.ReplicationPluginFeedS3Provider
	}
	return "", ""
}

// recordReplStreamAccount records the account a starting S3 link runs as, or refuses the change.
func (repman *ReplicationManager) recordReplStreamAccount(cl *cluster.Cluster, setting, value string, switching bool, caller replStreamCaller) error {
	side, provider := replStreamStart(cl, setting, value, switching)
	if side == "" || strings.TrimSpace(provider) == "" {
		return nil
	}
	p, ok := cl.S3ProviderNamed(provider)
	if !ok || !p.Cloud18SSO {
		return nil // a provider with its own keys: no account (the setter refuses an unknown one)
	}
	account, err := replStreamAccountOf(cl, caller)
	if err != nil {
		return err
	}
	cur, by := &cl.Conf.ReplicationPluginFeedCloud18User, &cl.Conf.ReplicationPluginFeedStartedBy
	key := "replication-plugin-feed-cloud18-user"
	if side == "publish" {
		cur, by, key = &cl.Conf.ReplicationPluginPublishCloud18User, &cl.Conf.ReplicationPluginPublishStartedBy, "replication-plugin-publish-cloud18-user"
	}
	if *cur != "" && !strings.EqualFold(*cur, account) {
		return fmt.Errorf("the link runs as the Cloud18 account %s (its folder in the bucket): %s does not start it in another one; clear %s first", *cur, account, key)
	}
	if *cur == "" {
		*cur = account
	}
	*by = caller.User
	cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "S3 CDC %s of %s runs as the Cloud18 account %s, started by %s", side, cl.Name, account, caller.User)
	return nil
}

// replStreamAccountOf is the Cloud18 account a caller starts a link as: its own when it is a
// Cloud18 login; the account this replication-manager is registered with when it is an instance
// admin, provided repman holds that account's credential (its versioned secret store, or its kept
// login: Cloud18SSOReady); refused for anyone else.
func replStreamAccountOf(cl *cluster.Cluster, caller replStreamCaller) (string, error) {
	if caller.User == "" {
		return "", fmt.Errorf("an S3 CDC link on the Cloud18 storage is started by a signed-in user")
	}
	if caller.Cloud18 {
		return caller.User, nil
	}
	if !caller.Admin {
		return "", fmt.Errorf("an S3 CDC link on the Cloud18 storage runs as the Cloud18 account who starts it: %q is not a Cloud18 account nor an instance admin, sign in with Cloud18", caller.User)
	}
	registered := cl.Conf.Cloud18RegisteredUser()
	if registered == "" {
		return "", fmt.Errorf("an instance admin starts an S3 CDC link as the Cloud18 account this replication-manager is registered with: it is not registered to Cloud18")
	}
	if err := cl.Cloud18SSOReady(); err != nil {
		return "", fmt.Errorf("an instance admin starts an S3 CDC link as %s, the account this replication-manager is registered with, with the credential it keeps for it: %w", registered, err)
	}
	return registered, nil
}

// SetClusterSettingAs is SetClusterSetting for an MCP caller: an S3 link records its account.
func (repman *ReplicationManager) SetClusterSettingAs(p *repmanmcp.Principal, cl *cluster.Cluster, key, value string) error {
	if err := repman.recordReplStreamAccount(cl, key, value, false, repman.mcpCloud18Account(p)); err != nil {
		return err
	}
	return repman.SetClusterSetting(cl, key, value)
}

// SwitchClusterSettingAs is SwitchClusterSetting for an MCP caller.
func (repman *ReplicationManager) SwitchClusterSettingAs(p *repmanmcp.Principal, cl *cluster.Cluster, key string) error {
	if err := repman.recordReplStreamAccount(cl, key, "", true, repman.mcpCloud18Account(p)); err != nil {
		return err
	}
	return repman.SwitchClusterSetting(cl, key)
}
