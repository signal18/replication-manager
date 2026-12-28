package server

import (
	"fmt"
	"path/filepath"
	"strconv"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/tty"
)

const (
	defaultServerServiceContainer = "container#db"
	defaultProxyServiceContainer  = "container#prx"
	defaultAppServiceContainer    = "container#app"

	// the targets are the cluster package's (cluster.TerminalTarget), which the orchestrator
	// interface routes on; this file keeps its string constants for its own switches
	terminalTargetServer = string(cluster.TerminalTargetServer)
	terminalTargetProxy  = string(cluster.TerminalTargetProxy)
	terminalTargetApp    = string(cluster.TerminalTargetApp)
)

// resolveOpenSVCTerminalContainerRID validates and resolves the target OpenSVC
// container resource for a terminal session.
//
// Caller contract: rid must be non-empty. Empty/default behavior is handled by
// resolveTerminalContainerRIDForSession.
func resolveOpenSVCTerminalContainerRID(rid string) (string, error) {
	switch rid {
	case defaultServerServiceContainer, cluster.RestartRidJobsContainer:
		return rid, nil
	default:
		return "", fmt.Errorf("invalid terminal rid: only '%s' or '%s' are allowed", defaultServerServiceContainer, cluster.RestartRidJobsContainer)
	}
}

func resolveOpenSVCAppTerminalContainerRID(rid string) (string, error) {
	switch rid {
	case defaultAppServiceContainer:
		return rid, nil
	default:
		return "", fmt.Errorf("invalid terminal rid: only '%s' is allowed", defaultAppServiceContainer)
	}
}

// resolveTerminalContainerRIDForSession validates whether rid is applicable for
// the requested terminal type and returns the effective service container name.
//
// rid is only accepted for OpenSVC server/app bash terminals.
func resolveTerminalContainerRIDForSession(targetKind string, cmdType tty.TerminalCommandType, orchestrator string, rid string) (string, bool, error) {
	if rid == "" {
		if cmdType == tty.TerminalBash && orchestrator == config.ConstOrchestratorOpenSVC {
			switch targetKind {
			case terminalTargetServer:
				return defaultServerServiceContainer, true, nil
			case terminalTargetApp:
				return defaultAppServiceContainer, true, nil
			}
		}
		return "", false, nil
	}

	if cmdType != tty.TerminalBash || orchestrator != config.ConstOrchestratorOpenSVC {
		return "", false, fmt.Errorf("rid is only supported for OpenSVC server/app bash terminals")
	}

	switch targetKind {
	case terminalTargetServer:
		selectedRID, err := resolveOpenSVCTerminalContainerRID(rid)
		if err != nil {
			return "", false, err
		}
		return selectedRID, true, nil
	case terminalTargetApp:
		selectedRID, err := resolveOpenSVCAppTerminalContainerRID(rid)
		if err != nil {
			return "", false, err
		}
		return selectedRID, true, nil
	default:
		return "", false, fmt.Errorf("rid is only supported for OpenSVC server/app bash terminals")
	}
}

func (repman *ReplicationManager) InitWebTTY() {
	// Initialize the session manager
	stateFile := filepath.Join(repman.Conf.WorkingDir, "tty.state.json")
	repman.SessionManager = tty.NewSessionManager(stateFile, repman.Logrus)
}

func (repman *ReplicationManager) GetTerminalManager() tty.TerminalManager {
	var terminalMgr tty.TerminalManager
	if repman.Conf.TerminalSessionManager == "tmux" {
		terminalMgr = &tty.TmuxManager{}
	} else if repman.Conf.TerminalSessionManager == "screen" {
		terminalMgr = &tty.ScreenManager{}
	}

	return terminalMgr
}

// ParseJWT is a reusable function that parses a JWT token and returns the claims
func (repman *ReplicationManager) ParseWebSocketJWT(tokenString string) (map[string]string, error) {

	// Parse the JWT token
	token, err := jwt.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
		// Check the signing method
		if _, ok := token.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}

		vk, _ := jwt.ParseRSAPublicKeyFromPEM(verificationKey)

		return vk, nil
	})

	if err != nil {
		return nil, fmt.Errorf("error parsing JWT: %v", err)
	}

	// Check if the token is valid and return claims
	if token.Valid {
		return repman.GetUserInfoMap(token)
	} else {
		return nil, fmt.Errorf("invalid token")
	}
}

func (repman *ReplicationManager) SetSessionValuesFromNode(session *tty.Session, node *cluster.ServerMonitor) error {
	session.Host = node.Host
	mycluster := node.ClusterGroup
	session.Orchestrator = mycluster.GetOrchestrator()
	session.ServiceName = node.ServiceName // the owning cluster's service (a child's server seen from its parent)
	session.ServiceContainerName = defaultServerServiceContainer
	if wa := node.GetWorkingAgent(); wa != "" {
		session.ServiceAgentName = wa
	} else {
		session.ServiceAgentName = node.Agent
	}
	apiUser, ok := mycluster.GetAPIUsers()[session.Owner]
	if !ok {
		return fmt.Errorf("user %s not found in cluster %s", session.Owner, mycluster.Name)
	}

	switch session.CmdType {
	case tty.TerminalBash:
		session.Port = strconv.Itoa(mycluster.Conf.OnPremiseSSHPort)
		session.Username = mycluster.GetOnPremiseSSHUser()
		session.Password = mycluster.GetOnPremiseSSHPass()
		session.AppendKey(mycluster.OnPremiseGetSSHKey())
	case tty.TerminalMySQL, tty.TerminalMyTop:
		session.Port = node.Port
		if apiUser.Roles[config.RoleSysOps] {
			// SysOps can connect to the database using the root user
			session.Username = mycluster.GetDbUser()
			session.Password = mycluster.GetDbPass()
			session.Arguments = mycluster.GetMySQLClientParams(node, config.RoleSysOps, true)
		} else if apiUser.Roles[config.RoleSponsor] {
			// Sponsor can connect to the database using the sponsor user
			session.Username = mycluster.GetSponsorUser()
			session.Password = mycluster.GetSponsorPass()

			if session.Username == "" || session.Password == "" {
				err := node.CreateDBUserFromConfig("sponsor")
				if err != nil {
					return fmt.Errorf("unable to create sponsor user: %v", err)
				}
				session.Username = mycluster.GetSponsorUser()
				session.Password = mycluster.GetSponsorPass()
			}
			session.Arguments = mycluster.GetMySQLClientParams(node, config.RoleSponsor, true)
		} else if apiUser.Roles[config.RoleDBOps] || apiUser.Roles[config.RoleExtSysOps] || apiUser.Roles[config.RoleExtDBOps] || apiUser.Grants[config.GrantTerminalDatabase] {
			// External SysOps, DBOps and the user has the grant can connect to the database using the dba user
			session.Username = mycluster.GetDbaUser()
			session.Password = mycluster.GetDbaPass()

			if session.Username == "" || session.Password == "" {
				err := node.CreateDBUserFromConfig("dba")
				if err != nil {
					return fmt.Errorf("unable to create dba user: %v", err)
				}
				session.Username = mycluster.GetDbaUser()
				session.Password = mycluster.GetDbaPass()
			}

			session.Arguments = mycluster.GetMySQLClientParams(node, config.RoleDBOps, true)
		} else {
			return fmt.Errorf("user %s does not have the required roles or grant to connect to the database", session.Owner)
		}
	default:
		return fmt.Errorf("unsupported command type: %s", session.CmdType)
	}

	return nil
}

func (repman *ReplicationManager) SetSessionValuesFromProxy(session *tty.Session, proxy cluster.DatabaseProxy) error {
	session.Host = proxy.GetHost()
	mycluster := cluster.ClusterOf(proxy.GetCluster())
	session.Orchestrator = mycluster.GetOrchestrator()
	session.ServiceName = mycluster.Name + "/svc/" + proxy.GetName()
	session.ServiceContainerName = defaultProxyServiceContainer
	if wa := proxy.GetWorkingAgent(); wa != "" {
		session.ServiceAgentName = wa
	} else {
		session.ServiceAgentName = proxy.GetAgent()
	}
	switch session.CmdType {
	case tty.TerminalBash:
		session.Port = strconv.Itoa(cluster.ClusterOf(proxy.GetCluster()).Conf.OnPremiseSSHPort)
		session.Username = cluster.ClusterOf(proxy.GetCluster()).GetOnPremiseSSHUser()
		session.Password = cluster.ClusterOf(proxy.GetCluster()).GetOnPremiseSSHPass()
		session.AppendKey(cluster.ClusterOf(proxy.GetCluster()).OnPremiseGetSSHKey())
	case tty.TerminalMySQL, tty.TerminalMyTop:
		session.Port = proxy.GetPort()
		session.Username = proxy.GetUser()
		session.Password = proxy.GetPass()
	default:
		return fmt.Errorf("unsupported command type: %s", session.CmdType)
	}
	return nil
}

func (repman *ReplicationManager) SetSessionValuesFromApp(session *tty.Session, app *cluster.App) error {
	session.Host = app.GetHost()
	mycluster := app.GetCluster()
	if _, ok := mycluster.GetAPIUsers()[session.Owner]; !ok {
		return fmt.Errorf("user %s not found in cluster %s", session.Owner, mycluster.Name)
	}
	session.Orchestrator = mycluster.GetOrchestrator()
	session.ServiceName = app.GetServiceName()
	session.ServiceContainerName = defaultAppServiceContainer
	session.ServiceAgentName = app.GetAgent()

	switch session.CmdType {
	case tty.TerminalBash:
		session.Port = strconv.Itoa(mycluster.Conf.OnPremiseSSHPort)
		session.Username = mycluster.GetOnPremiseSSHUser()
		session.Password = mycluster.GetOnPremiseSSHPass()
		session.AppendKey(mycluster.OnPremiseGetSSHKey())
	default:
		return fmt.Errorf("unsupported command type: %s", session.CmdType)
	}

	return nil
}
