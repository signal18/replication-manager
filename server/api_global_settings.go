// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Guillaume Lefranc <guillaume@signal18.io>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

// api_global_settings.go
// Global (server-scoped) settings API: handlers and appliers for
// /api/clusters/settings/actions/{switch|set|clear}. These settings carry the
// scope:"server" struct tag in config.Config and apply to the whole server.
package server

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/netguard"
	"github.com/signal18/replication-manager/utils/s18log"
)

// handlerMuxSwitchGlobalSettings handles the switching of global settings for the server.
// @Summary Switch global settings for the server
// @Description This endpoint switches the global settings for the server.
// @Tags GlobalSetting
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param settingName path string true "Setting Name"
// @Param state path string false "Toggle state (on/off)"
// @Success 200 {string} string "Successfully switched setting"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/settings/actions/switch/{settingName} [post]
// @Router /api/clusters/settings/actions/switch/{settingName}/{state} [post]
// writeStandbyPersistenceWarning emits a JSON warning when a scope:server setting is
// changed on a Standby ("S") node. The config-save gate (server.go) is active-gated, so
// a standby NEVER writes default.toml — the change lives in memory only, is lost on
// restart, and is overwritten when the standby converges to the active's config by
// pull/replay. Returning this to the UI stops the silent "successful" lie. Returns true
// when a warning body was written (so callers leave the response as-is).
func (repman *ReplicationManager) writeStandbyPersistenceWarning(w http.ResponseWriter) bool {
	if repman.Status == ConstMonitorActif {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"warning":"This instance is a standby (DR): the change was applied in memory only and will NOT persist across restart — it may be overwritten when the standby syncs from the active instance. Change server settings on the active instance to make them stick."}`))
	return true
}

// adminRequiredHeader marks a refusal for want of the local admin: the GUI's admin mode answers it.
const adminRequiredHeader = "X-Repman-Admin-Required"

// isGlobalSettingsAdmin: a global (scope server) setting is changed by the local admin account
// only (#2262), never by a Cloud18 login, an API token or another local account, whatever their
// grants: the terminal, the logins, the API and the MCP are global settings. A refusal answers 403
// and goes to the security log.
func (repman *ReplicationManager) isGlobalSettingsAdmin(w http.ResponseWriter, r *http.Request, setting string) bool {
	claims, err := repman.GetJWTClaims(r)
	if err == nil && repman.isInstanceAdminSession(claims) {
		return true
	}
	repman.logSecurityEvent("global_setting_denied", claims["User"], r.RemoteAddr, "Global setting "+setting+" refused: only the local admin account changes global settings")
	// the GUI's admin mode asks the local admin login and sends the request again (adminMode.js)
	w.Header().Set(adminRequiredHeader, "true")
	http.Error(w, "Only the local admin account changes global settings", http.StatusForbidden)
	return false
}

// refuseImmutableGlobalSetting answers 403 to a change of an immutable setting, logged in the
// security log; false for any other outcome.
func (repman *ReplicationManager) refuseImmutableGlobalSetting(w http.ResponseWriter, r *http.Request, user string, err error) bool {
	if !errors.Is(err, errImmutableGlobalSetting) {
		return false
	}
	repman.logSecurityEvent("global_setting_denied", user, r.RemoteAddr, "Global setting refused: "+err.Error())
	http.Error(w, err.Error(), http.StatusForbidden)
	return true
}

func (repman *ReplicationManager) handlerMuxSwitchGlobalSettings(w http.ResponseWriter, r *http.Request) {
	var value string
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	setting := vars["settingName"]
	serverScope := config.IsScope(setting, "server")
	if !serverScope {
		http.Error(w, "setting is not in global scope", http.StatusNotImplemented)
		return
	}
	if !repman.isGlobalSettingsAdmin(w, r, setting) {
		return
	}

	var mycluster *cluster.Cluster
	if cName, ok := vars["clusterName"]; ok {
		mycluster = repman.getClusterByName(cName)
	} else {
		for _, v := range repman.Clusters {
			if v != nil {
				mycluster = v
				break
			}
		}
	}

	if v, ok := vars["state"]; ok {
		value = strings.ToLower(v)
		if value != "on" && value != "off" {
			http.Error(w, "Invalid state. Only accept on/off", http.StatusBadRequest)
			return
		}
	}

	if mycluster != nil {
		valid, user := repman.IsValidClusterACL(r, mycluster)
		if valid {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "API receive switch global setting %s", setting)
			err := repman.switchServerSetting(user, r.URL.Path, setting, value)
			if repman.refuseImmutableGlobalSetting(w, r, user, err) {
				return
			}
			if err != nil {
				http.Error(w, fmt.Sprintf("Failed to set value for %s: %s", setting, err.Error()), http.StatusBadRequest)
				return
			}
			repman.writeStandbyPersistenceWarning(w)
		} else {
			http.Error(w, fmt.Sprintf("User doesn't have required ACL for global setting: %s", setting), http.StatusForbidden)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxSetGlobalSettings handles the setting of global settings for the server.
// @Summary Set global settings for the server
// @Description This endpoint sets the global settings for the server.
// @Tags GlobalSetting
// @Accept json
// @Produce json
// @Param settingName path string true "Setting Name"
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string false "Cluster Name"
// @Param settingValue path string true "Setting Value"
// @Success 200 {string} string "Successfully set setting"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/settings/actions/set/{settingName}/{settingValue} [post]
func (repman *ReplicationManager) handlerMuxSetGlobalSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	setting := vars["settingName"]
	serverScope := config.IsScope(setting, "server")
	if !serverScope && !isNewClusterDefaultSetting(setting) {
		http.Error(w, "Setting Not Found", http.StatusNotImplemented)
		return
	}
	if !repman.isGlobalSettingsAdmin(w, r, setting) {
		return
	}
	value := ""
	if settingValue, ok := vars["settingValue"]; ok {
		// The GUI clears a text setting with the literal "{undefined}".
		if settingValue == "{undefined}" {
			settingValue = ""
		}
		value = settingValue
	}

	var mycluster *cluster.Cluster
	// path := r.URL.Path
	if cName, ok := vars["clusterName"]; ok {
		mycluster = repman.getClusterByName(cName)
		r.URL.Path = strings.Replace(r.URL.Path, "/api/clusters/"+vars["clusterName"], "/api/clusters", 1)
	} else {
		for _, v := range repman.Clusters {
			if v != nil {
				mycluster = v
				break
			}
		}
	}

	if mycluster != nil {
		valid, user := repman.IsValidClusterACL(r, mycluster)
		if valid {
			// || (user != "" && mycluster.IsURLPassACL(user, path, false)) {
			//Set server scope
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Option '%s' is a shared values between clusters", setting)
			err := repman.setServerSetting(user, r.URL.Path, setting, value)
			if repman.refuseImmutableGlobalSetting(w, r, user, err) {
				return
			}
			if err != nil {
				code := http.StatusNotImplemented
				switch {
				case errors.Is(err, errNoServerCredentials):
					code = http.StatusForbidden
				case errors.Is(err, errServerSecretNotPersisted):
					// the new value is in force, not on disk: the message says so
					code = http.StatusInternalServerError
				}
				http.Error(w, err.Error(), code)
				return
			}
			repman.writeStandbyPersistenceWarning(w)
		} else {
			http.Error(w, fmt.Sprintf("User doesn't have required ACL for global setting: %s. path: %s", setting, r.URL.Path), http.StatusForbidden)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// parseLogHistoryBound parses a log-history-max-* setting value. Per T18
// (see utils/s18log/history.go's HistoryQuery doc comment), 0 is a
// meaningful "use the package default bound" value, not an error — but
// strconv.Atoi silently maps any unparseable string to 0 too, which would
// let a typo'd request (e.g. "not-a-number") report success while actually
// resetting the bound to its default instead of applying what was asked.
// An empty value is treated as that same 0/default sentinel rather than
// rejected: /api/clusters/settings/actions/clear/{settingName} routes to
// this same handler with no settingValue var, so value is "" here on clear
// (handlerMuxSetGlobalSettings) — clearing one of these settings must still
// work, not start failing because "" doesn't parse as an int.
func parseLogHistoryBound(name, value string) (int, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0, nil
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, fmt.Errorf("invalid integer value for %s: %q", name, value)
	}
	if parsed < 0 {
		return 0, fmt.Errorf("%s must be >= 0 (0 = use default)", name)
	}
	return parsed, nil
}

func (repman *ReplicationManager) setRepmanSetting(name string, value string) error {
	var isactive = strings.ToLower(value) == "on"
	var v int

	fmtLog, logArgs := GetApiChangeLogFormat(name, value)

	//not immutable
	if !repman.Conf.IsVariableImmutable(name) {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, "INFO", fmtLog, logArgs...)
	} else {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Overwriting an immutable parameter defined in config , please use config-merge command to preserve them between restart")
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, "INFO", fmtLog, logArgs...)
	}

	switch name {
	case "cloud18-hide-new-partners":
		// the switch with an explicit state (on/off); partner plan only (refused above otherwise)
		repman.setHiddenPartnersSetting(name, value, isactive)
	case "api-credentials":
		// the instance's accounts, on every cluster: the edited list (base64) names the accounts,
		// a password is never sent back (MergeAPIUserList); setServerSetting holds the server
		// secrets' lock and has every cluster reload its users (applyServerSecret)
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		list, err := config.MergeAPIUserList(repman.Conf.GetDecryptedValue("api-credentials"), string(val))
		if err != nil {
			return err
		}
		if err := repman.CredentialChain().Set("api-credentials", list); err != nil {
			return err
		}
		repman.Conf.APIUsers = list
	case "api-credentials-acl-allow", "api-credentials-acl-discard":
		// the instance's ACL (user:grants[:clusters[:roles]], user:grants::roles on every
		// cluster): every cluster reads it, from the next request
		if err := validInstanceACL(name, value); err != nil {
			return err
		}
		if name == "api-credentials-acl-allow" {
			repman.Conf.APIUsersACLAllow = value
		} else {
			repman.Conf.APIUsersACLDiscard = value
		}
		for _, cl := range repman.clustersSnapshot() {
			if name == "api-credentials-acl-allow" {
				cl.Conf.APIUsersACLAllow = value
			} else {
				cl.Conf.APIUsersACLDiscard = value
			}
			cl.ReloadAPIUsers()
		}
	case "api-token-timeout":
		val, _ := strconv.Atoi(value)
		repman.Conf.SetApiTokenTimeout(val)
	case "api-secret-reveal-expire-hours":
		val, _ := strconv.Atoi(value)
		repman.Conf.APISecretRevealExpireHours = val
	case "api-secret-reveal-admin-login-expire-minutes":
		val, _ := strconv.Atoi(value)
		repman.Conf.APISecretRevealAdminLoginExpireMinutes = val
	case "api-secret-reveal-admin-login-max-per-hour":
		val, _ := strconv.Atoi(value)
		repman.Conf.APISecretRevealAdminLoginMaxPerHour = val
	case "cloud18":
		if value == "true" {
			// Set Cloud18=true optimistically so the UI sees the state change immediately.
			// InitGitConfig makes 5+ sequential HTTP calls to GitLab (OAuth token, user
			// lookup, group access, PAT rotation/creation) and takes several seconds.
			// Running it synchronously would block the HTTP handler and serialize all
			// other browser requests during that time. Run it in a background goroutine
			// so the response returns immediately. If it fails, Cloud18 is reverted to
			// false and the UI will reflect that on the next monitor poll.
			repman.Conf.Cloud18 = true
			go func() {
				if err := repman.InitGitConfig(repman.Conf); err != nil {
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
						"Cloud18 connect failed: %s", err.Error())
					repman.Conf.Cloud18 = false
				} else {
					// Best-effort: pick up the CRM's current plan for this URI so a
					// node connecting to an already-subscribed URI doesn't stay on
					// its local default. See syncSubscriptionPlanFromCRM.
					repman.syncSubscriptionPlanFromCRM()
				}
				// Save final state (Cloud18 + any PAT/GitUrl set by InitGitConfig).
				repman.ConfigManager.SaveConfig(repman, false)
			}()
		} else {
			repman.Conf.Cloud18 = false
		}
	case "cloud18-domain":
		if repman.Conf.Cloud18 {
			return errors.New("Unable to change setting when cloud18 is ON")
		}
		repman.Conf.Cloud18Domain = value
	case "cloud18-sub-domain":
		if repman.Conf.Cloud18 {
			return errors.New("Unable to change setting when cloud18 is ON")
		}
		repman.Conf.Cloud18SubDomain = value
	case "cloud18-sub-domain-zone":
		if repman.Conf.Cloud18 {
			return errors.New("Unable to change setting when cloud18 is ON")
		}
		repman.Conf.Cloud18SubDomainZone = value
	case "cloud18-gitlab-user":
		if repman.Conf.Cloud18 {
			return errors.New("Unable to change setting when cloud18 is ON")
		}
		repman.Conf.Cloud18GitUser = value
	case "cloud18-gitlab-password":
		if repman.Conf.Cloud18 {
			return errors.New("Unable to change setting when cloud18 is ON")
		}
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := repman.CredentialChain().Set("cloud18-gitlab-password", string(val)); err != nil {
			return err
		}
		repman.Conf.Cloud18GitPassword = string(val)
	case "cloud18-identity-url":
		repman.Conf.Cloud18IdentityURL = value
	case "cloud18-login-idp":
		// scope:"server" — persisted to default.toml by SaveDynamic (value != default); the back
		// office may deliver it in the pull repository's cloud18.toml too. Read at each login page and
		// sign-in (Cloud18LoginIdpAlias), so the partner's button appears or goes at once.
		alias := strings.TrimSpace(value)
		if err := config.ValidCloud18LoginIdp(alias); err != nil {
			return err
		}
		repman.Conf.Cloud18LoginIdp = alias
	case "cloud18-login-idp-label":
		// scope:"server", as cloud18-login-idp: the text of its button
		repman.Conf.Cloud18LoginIdpLabel = strings.TrimSpace(value)
	case "cloud18-gateway-domain-name":
		repman.Conf.Cloud18GatewayDomainName = value
	case "cloud18-gateway-service":
		repman.Conf.Cloud18GatewayService = value
	case "cloud18-domain-add-script":
		repman.Conf.Cloud18DomainAddScript = value
	case "cloud18-domain-drop-script":
		repman.Conf.Cloud18DomainDropScript = value
	case "cloud18-domain-user":
		repman.Conf.Cloud18DomainUser = value
	case "cloud18-domain-secret":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := repman.CredentialChain().Set("cloud18-domain-secret", string(val)); err != nil {
			return err
		}
		repman.Conf.Cloud18DomainSecret = string(val)
	case "cloud18-marketplace-pricing-mode":
		if value != config.ConstMarketplacePricingModeCsvServicePlan && value != config.ConstMarketplacePricingModeGlobalUnitPricing {
			return fmt.Errorf("invalid marketplace pricing mode %q, expected %q or %q", value, config.ConstMarketplacePricingModeCsvServicePlan, config.ConstMarketplacePricingModeGlobalUnitPricing)
		}
		repman.Conf.Cloud18MarketplacePricingMode = value
	case "cloud18-marketplace-dbu-price":
		price, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return fmt.Errorf("invalid Eur price for %s: %w", name, err)
		}
		if price < 0 {
			return fmt.Errorf("invalid Eur price for %s: must not be negative", name)
		}
		repman.Conf.Cloud18MarketplaceDBUPrice = price
	case "cloud18-marketplace-apu-price":
		price, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return fmt.Errorf("invalid Eur price for %s: %w", name, err)
		}
		if price < 0 {
			return fmt.Errorf("invalid Eur price for %s: must not be negative", name)
		}
		repman.Conf.Cloud18MarketplaceAPUPrice = price
	case "resource-manager-smt-gain":
		// SMT gain (#1958): the capacity follows at the next tick, and the clusters read it
		// from the ResourceManager for the quota they render (no per-cluster copy written
		// here while their monitor reads it). No upper bound: Agent.smtGain clamps it to the
		// node's threads per core (SMT2, SMT4...).
		f, err := parseSmtGain(value)
		if err != nil {
			return err
		}
		repman.Conf.ResourceManagerSmtGain = f
		if repman.resourceManager != nil {
			repman.resourceManager.SetSmtGain(f)
		}
	case "resource-manager-infra-quota-pct", "resource-manager-infra-cpu-cores", "resource-manager-infra-memory-mb",
		"resource-manager-infra-disk-gb", "resource-manager-infra-iops", "resource-manager-infra-network-mbps":
		// scope:"server", persisted to default.toml by SaveConfig. The capacity is reassembled
		// from the configuration every tick (ProduceContractedCapacityState), so the ledger
		// follows without a restart: an admin changed the metal or the quota in the system
		// config and had to restart replication-manager for it (preprod 2026-10-07, #1906).
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || f < 0 {
			return fmt.Errorf("invalid value for %s: %q (a number, 0 = unset)", name, value)
		}
		switch name {
		case "resource-manager-infra-quota-pct":
			if f > 100 {
				return fmt.Errorf("invalid value for %s: %q (0-100)", name, value)
			}
			repman.Conf.ResourceManagerInfraQuotaPct = f
			if repman.resourceManager != nil {
				repman.resourceManager.SetQuotaPct(f)
			}
		case "resource-manager-infra-cpu-cores":
			repman.Conf.ResourceManagerInfraCpuCores = f
		case "resource-manager-infra-memory-mb":
			repman.Conf.ResourceManagerInfraMemoryMB = f
		case "resource-manager-infra-disk-gb":
			repman.Conf.ResourceManagerInfraDiskGB = f
		case "resource-manager-infra-iops":
			repman.Conf.ResourceManagerInfraIops = f
		case "resource-manager-infra-network-mbps":
			repman.Conf.ResourceManagerInfraNetworkMbps = f
		}
	case "api-bind":
		repman.Conf.APIBind = value
	case "api-port":
		repman.Conf.APIPort = value
	case "api-public-url":
		// scope:"server" — persisted to default.toml by SaveDynamic (value != default).
		// Do NOT put it in ImmuableFlagMap: that file (immutable.toml) is never read at
		// startup, and immutable keys are deleted from default.toml, so it reverts on restart.
		repman.Conf.APIPublicURL = value
	case "arbitration-external-hosts":
		repman.Conf.ArbitrationSasHosts = value
	case "arbitration-external-secret":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := repman.CredentialChain().Set("arbitration-external-secret", string(val)); err != nil {
			return err
		}
		repman.Conf.ArbitrationSasSecret = string(val)
	case "arbitration-external-unique-id":
		v, _ = strconv.Atoi(value)
		repman.Conf.ArbitrationSasUniqueId = v
	case "arbitration-failed-master-script":
		repman.Conf.ArbitrationFailedMasterScript = value
	case "arbitration-peer-hosts":
		repman.Conf.ArbitrationPeerHosts = value
	case "arbitration-read-timeout":
		v, _ = strconv.Atoi(value)
		repman.Conf.ArbitrationReadTimout = v
	case "arbitration-verdict-streak":
		v, _ = strconv.Atoi(value)
		if v < 1 {
			return fmt.Errorf("arbitration-verdict-streak: %q is not a count of ticks (1 or more)", value)
		}
		repman.Conf.ArbitrationVerdictStreak = v
	case "git-acces-token":
		repman.Conf.GitAccesToken = value
	case "git-monitoring-ticker":
		v, _ = strconv.Atoi(value)
		repman.Conf.GitMonitoringTicker = v
	case "git-url":
		repman.Conf.GitUrl = value
	case "git-username":
		repman.Conf.GitUsername = value
	case "graphite-carbon-api-port":
		v, _ = strconv.Atoi(value)
		repman.Conf.GraphiteCarbonApiPort = v
	case "graphite-carbon-link-port":
		v, _ = strconv.Atoi(value)
		repman.Conf.GraphiteCarbonLinkPort = v
	case "graphite-carbon-host":
		repman.Conf.GraphiteCarbonHost = value
	case "graphite-carbon-pickle-port":
		v, _ = strconv.Atoi(value)
		repman.Conf.GraphiteCarbonPicklePort = v
	case "graphite-carbon-port":
		v, _ = strconv.Atoi(value)
		repman.Conf.GraphiteCarbonPort = v
	case "graphite-carbon-pprof-port":
		v, _ = strconv.Atoi(value)
		repman.Conf.GraphiteCarbonPprofPort = v
	case "graphite-carbon-server-port":
		v, _ = strconv.Atoi(value)
		repman.Conf.GraphiteCarbonServerPort = v
	case "http-bind-address":
		repman.Conf.BindAddr = value
	case "http-port":
		repman.Conf.HttpPort = value
	case "http-session-lifetime":
		v, _ = strconv.Atoi(value)
		repman.Conf.SessionLifeTime = v
	case "monitoring-address":
		repman.Conf.MonitorAddress = value
	case "prov-service-plan-registry":
		repman.Conf.ProvServicePlanRegistry = value
	case "prov-service-plan":
		repman.Conf.ProvServicePlan = value
	case "prov-app-template-repo":
		repman.Conf.ProvAppTemplateRepo = value
	case "prov-app-template-repo-branch":
		repman.Conf.ProvAppTemplateRepoBranch = value
	case "prov-app-template-repo-user":
		repman.Conf.ProvAppTemplateRepoUser = value
	case "prov-app-template-repo-password":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return fmt.Errorf("unable to base64-decode value: %w", err)
		}
		if err := repman.CredentialChain().Set("prov-app-template-repo-password", string(val)); err != nil {
			return err
		}
		repman.Conf.ProvAppTemplateRepoPassword = string(val)
	case "prov-app-template-repo-timeout":
		parsedTimeout, err := parseProvAppTemplateRepoTimeout(value)
		if err != nil {
			return err
		}
		repman.Conf.ProvAppTemplateRepoTimeout = parsedTimeout
	case "prov-app-template-repo-allow-override":
		trimmed := strings.TrimSpace(strings.ToLower(value))
		if trimmed == "on" {
			trimmed = "true"
		} else if trimmed == "off" {
			trimmed = "false"
		}
		parsed, err := strconv.ParseBool(trimmed)
		if err != nil {
			return fmt.Errorf("invalid boolean value for %s: %q", name, value)
		}
		repman.Conf.ProvAppTemplateRepoAllowOverride = parsed
	case "prov-app-docker-runtime":
		// the sandbox of the client app containers: the instance admin's, never a cluster's
		// (scope server); applied at the next provisioning of each app
		value = strings.TrimSpace(value)
		if err := config.ValidateAppDockerRuntime(value); err != nil {
			return err
		}
		repman.Conf.ProvAppDockerRuntime = value
	case "prov-app-docker-nofile":
		// the open files of a database or storage app's containers: the instance admin's
		// (scope server); applied at the next provisioning or definition refresh of each app
		val, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || val < 0 || val > 1048576 {
			return fmt.Errorf("prov-app-docker-nofile must be 0 (the node's) to 1048576 open files, got %q", value)
		}
		repman.Conf.ProvAppDockerNofile = val
	case "prov-app-docker-trusted":
		// the apps exempted from the sandbox: the instance admin's, never a cluster's (scope
		// server, the cluster routes hand it to the global handler, the MCP refuses it);
		// applied at the next provisioning or definition refresh of each app
		value = strings.Join(config.AppDockerTrustedIDs(value), ",")
		if err := config.ValidateAppDockerTrusted(value); err != nil {
			return err
		}
		repman.Conf.ProvAppDockerTrusted = value
	case "sysbench-binary-path":
		_, storeValue, err := resolveExecutablePath(value, "sysbench-binary-path")
		if err != nil {
			return err
		}
		repman.Conf.SysbenchBinaryPath = storeValue
	case "backup-mydumper-path":
		_, storeValue, err := resolveExecutablePath(value, "backup-mydumper-path")
		if err != nil {
			return err
		}
		repman.Conf.BackupMyDumperPath = storeValue
	case "backup-myloader-path":
		_, storeValue, err := resolveExecutablePath(value, "backup-myloader-path")
		if err != nil {
			return err
		}
		repman.Conf.BackupMyLoaderPath = storeValue
	case "backup-mysqlbinlog-path":
		_, storeValue, err := resolveExecutablePath(value, "backup-mysqlbinlog-path")
		if err != nil {
			return err
		}
		repman.Conf.BackupMysqlbinlogPath = storeValue
	case "backup-mysqlclient-path":
		_, storeValue, err := resolveExecutablePath(value, "backup-mysqlclient-path")
		if err != nil {
			return err
		}
		repman.Conf.BackupMysqlclientPath = storeValue
	case "backup-mysqldump-path":
		_, storeValue, err := resolveExecutablePath(value, "backup-mysqldump-path")
		if err != nil {
			return err
		}
		repman.Conf.BackupMysqldumpPath = storeValue
	case "backup-restic-binary-path":
		_, storeValue, err := resolveExecutablePath(value, "backup-restic-binary-path")
		if err != nil {
			return err
		}
		repman.Conf.BackupResticBinaryPath = storeValue
	case "haproxy-binary-path":
		_, storeValue, err := resolveExecutablePath(value, "haproxy-binary-path")
		if err != nil {
			return err
		}
		repman.Conf.HaproxyBinaryPath = storeValue
	case "maxscale-binary-path":
		_, storeValue, err := resolveExecutablePath(value, "maxscale-binary-path")
		if err != nil {
			return err
		}
		repman.Conf.MxsBinaryPath = storeValue
	case "log-file-level", "log-level-file":
		val, _ := strconv.Atoi(value)
		repman.Conf.LogFileLevel = val
		repman.UpdateFileHookLogLevel(repman.fileHook.(*s18log.RotateFileHook), val)
	case "log-git-level", "log-level-git":
		val, _ := strconv.Atoi(value)
		repman.Conf.SetLogGitLevel(val)
	case "log-support-level", "log-level-support":
		val, _ := strconv.Atoi(value)
		repman.Conf.SetLogSupportLevel(val)
	case "log-stats-level", "log-level-stats":
		val, _ := strconv.Atoi(value)
		repman.Conf.LogStatsLevel = val
	case "log-heartbeat-level", "log-level-heartbeat":
		val, _ := strconv.Atoi(value)
		repman.Conf.LogHeartbeatLevel = val
		repman.Conf.SetImmuableFlag("log-level-heartbeat", val)
	case "log-history-enable":
		if value == "" {
			// Clearing (/actions/clear/{settingName} routes here with no
			// settingValue, so value is "") must revert to the flag's actual
			// default — server_cmd.go: log-history-enable defaults to true —
			// not to isactive's "on" check, which reads "" as false and would
			// make "clear" mean "disable" instead of "restore the default".
			repman.Conf.LogHistoryEnable = true
		} else {
			repman.Conf.LogHistoryEnable = isactive
		}
	case "log-history-max-scan-bytes":
		val, err := parseLogHistoryBound(name, value)
		if err != nil {
			return err
		}
		repman.Conf.LogHistoryMaxScanBytes = val
	case "log-history-max-lines":
		val, err := parseLogHistoryBound(name, value)
		if err != nil {
			return err
		}
		repman.Conf.LogHistoryMaxLines = val
	case "log-history-max-files":
		val, err := parseLogHistoryBound(name, value)
		if err != nil {
			return err
		}
		repman.Conf.LogHistoryMaxFiles = val
	case "mail-smtp-addr":
		repman.Conf.SetMailSmtpAddr(value)
		repman.Mailer.UpdateAddress(value)
	case "mail-smtp-password":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := repman.CredentialChain().Set("mail-smtp-password", string(val)); err != nil {
			return err
		}
		repman.Conf.MailSMTPPassword = string(val)
		if repman.Mailer != nil {
			repman.Mailer.UpdateAuth(repman.Conf.MailSMTPUser, repman.Conf.MailSMTPPassword)
		}
	case "mail-smtp-user":
		repman.Conf.SetMailSmtpUser(value)
		repman.Mailer.UpdateAuth(repman.Conf.MailSMTPUser, repman.Conf.GetDecryptedValue("mail-smtp-password"))
	case "mail-to":
		repman.Conf.SetMailTo(value)
	case "mail-from":
		repman.Conf.SetMailFrom(value)
		repman.Mailer.SetFrom(value)
	case "cloud18-shared":
		if repman.Conf.Cloud18 {
			repman.Conf.Cloud18Shared = isactive
		}
	case "api-https-bind":
		repman.Conf.APIHttpsBind = isactive
	case "api-server":
		repman.Conf.ApiServ = isactive
	case "api-swagger-enabled":
		repman.Conf.ApiSwaggerEnabled = isactive
	case "api-secret-reveal":
		repman.Conf.APISecretReveal = isactive
	case "api-secret-reveal-admin-login":
		repman.Conf.APISecretRevealAdminLogin = isactive
	case "news":
		// scope:"server": the News panel of the cluster list, read at each request of /api/news
		repman.Conf.News = isactive
	case "mcp-server":
		repman.Conf.MCPServ = isactive
		repman.restartMCPServer()
	case "api-v3-server":
		repman.Conf.ApiV3Serv = isactive
	case "cloud18-self-service-clusters":
		repman.Conf.Cloud18SelfServiceClusters = isactive
	case "mcp-auth-enabled":
		repman.Conf.MCPAuthEnabled = isactive
		repman.restartMCPServer()
	case "assistant-enabled":
		repman.Conf.AssistantEnabled = isactive
		repman.assistantSettingsChanged()
	case "assistant-llm-provider":
		if value == "" {
			value = assistantwire.WriterLocal
		}
		if !assistantwire.IsWriter(value) {
			return fmt.Errorf("assistant-llm-provider %q: one of %s", value, strings.Join(assistantwire.Writers, ", "))
		}
		repman.Conf.AssistantLLMProvider = value
		repman.assistantSettingsChanged()
	case "assistant-llm-endpoint":
		repman.Conf.AssistantLLMEndpoint = value
		repman.assistantSettingsChanged()
	case "assistant-llm-model":
		repman.Conf.AssistantLLMModel = value
		repman.assistantSettingsChanged()
	case "assistant-llm-api-key":
		// base64 from the GUI, as every secret; empty clears it
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := repman.CredentialChain().Set("assistant-llm-api-key", string(val)); err != nil {
			return err
		}
		repman.Conf.AssistantLLMAPIKey = string(val)
		repman.assistantSettingsChanged()
	case "arbitration-external":
		if isactive && !repman.Conf.IsEligibleForArbitration() {
			return errors.New("arbitration requires a registered Cloud18 account with a support or partner subscription plan")
		}
		repman.Conf.Arbitration = isactive
	case "graphite-embedded":
		repman.Conf.GraphiteEmbedded = isactive
	case "graphite-blacklist":
		repman.Conf.GraphiteBlacklist = isactive
	case "graphite-metrics":
		repman.Conf.GraphiteMetrics = isactive
	case "http-server":
		repman.Conf.HttpServ = isactive
	case "http-use-react":
		repman.Conf.HttpUseReact = isactive
	case "monitoring-save-config":
		repman.Conf.ConfRewrite = isactive
	case "sysbench-v1":
		repman.Conf.SysbenchV1 = isactive
	case "scheduler-db-servers-receiver-use-ssl":
		repman.Conf.SchedulerReceiverUseSSL = isactive
	case "mail-smtp-tls-skip-verify":
		repman.Conf.MailSMTPTLSSkipVerify = isactive
		repman.Mailer.UpdateTLSConfig(repman.Conf.MailSMTPTLSSkipVerify)
	case "monitoring-log-api-login":
		repman.Conf.MonitoringLogAPILogin = isactive
	case "monitoring-log-api-login-silent-users":
		repman.Conf.MonitoringLogAPILoginSilentUsers = value
	case "alert-webhook-allowed-networks":
		if _, err := netguard.ParseNetworks(value); err != nil {
			return fmt.Errorf("invalid value for %s: %s", name, err)
		}
		repman.Conf.AlertWebhookAllowedNetworks = value
		repman.applyWebhookPolicy()
	case "log-security-length", "log-api-access-length":
		// 0 or empty = the default size; the ring is resized at once, keeping its newest entries
		size, err := parseLogHistoryBound(name, value)
		if err != nil {
			return err
		}
		if name == "log-security-length" {
			repman.Conf.LogSecurityLength = size
			repman.SecurityLogs.resize(size, DefaultSecurityLogLength)
		} else {
			repman.Conf.LogAPIAccessLength = size
			repman.APIAccessLogs.resize(size, DefaultAPIAccessLogLength)
		}
	case "cloud18-self-service-clusters-enabled-script":
		repman.Conf.Cloud18SelfServiceClustersEnabledScript = strings.TrimSpace(value)
	case "cloud18-self-service-clusters-can-borrow":
		repman.Conf.Cloud18SelfServiceClustersCanBorrow = isactive
	case "cloud18-self-service-clusters-can-consume-for-sale":
		repman.Conf.Cloud18SelfServiceClustersCanConsumeForSale = isactive
		if repman.resourceManager != nil {
			repman.resourceManager.SetConsumeForSale(isactive) // the ledger's gates follow at once
		}
	case "prov-orchestrator":
		// the default orchestrator of the clusters created without a choice (#2657): a block or an
		// enabled type, marked by the admin in Global settings, Orchestrators. Never fanned out to
		// the clusters (setServerSetting): a cluster keeps the orchestrator it has
		if err := repman.validOrchestratorChoice(value); err != nil {
			return err
		}
		repman.Conf.ProvOrchestrator = strings.TrimSpace(value)
		// marked: explicit from now on, also when it equals the setting's default (a single
		// block is then no longer the default), and saved so (SaveDynamic keeps it)
		repman.Conf.SetDynamicFlag("prov-orchestrator", repman.Conf.ProvOrchestrator)
		repman.Lock()
		repman.DefaultOrchestrator = repman.defaultOrchestrator()
		repman.Unlock()
	case "cloud18-self-service-max-clusters-per-user":
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 {
			return fmt.Errorf("cloud18-self-service-max-clusters-per-user must be a positive integer, got %q", value)
		}
		repman.Conf.Cloud18SelfServiceMaxClustersPerUser = n
	case "cloud18-self-service-cache-seconds":
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 {
			return fmt.Errorf("cloud18-self-service-cache-seconds must be 0 (no cache) or a number of seconds, got %q", value)
		}
		repman.Conf.Cloud18SelfServiceCacheSeconds = n
	case "resource-manager-ratio-dbu", "resource-manager-ratio-apu", "resource-manager-ratio-bku":
		if _, err := cluster.ParseUnitRatios(value); err != nil {
			return fmt.Errorf("%s: %w (format cores=1,mem=4g,disk=20g,iops=1000)", name, err)
		}
		switch name {
		case "resource-manager-ratio-dbu":
			repman.Conf.ResourceManagerRatioDBU = value
		case "resource-manager-ratio-apu":
			repman.Conf.ResourceManagerRatioAPU = value
		default:
			repman.Conf.ResourceManagerRatioBKU = value
		}
		if repman.resourceManager != nil {
			if err := repman.resourceManager.ApplyRatioSettings(repman.Conf.ResourceManagerRatioDBU, repman.Conf.ResourceManagerRatioAPU, repman.Conf.ResourceManagerRatioBKU); err != nil {
				return err
			}
		}
	case "cloud18-marketplace-bku-price":
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || f < 0 {
			return fmt.Errorf("cloud18-marketplace-bku-price must be a positive number of Eur per BKU, got %q", value)
		}
		repman.Conf.Cloud18MarketplaceBKUPrice = f
	case "cloud18-marketplace-bau-price":
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || f < 0 {
			return fmt.Errorf("cloud18-marketplace-bau-price must be a positive number of Eur per BAU, got %q", value)
		}
		repman.Conf.Cloud18MarketplaceBAUPrice = f
	case "cloud18-marketplace-gwu-price":
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || f < 0 {
			return fmt.Errorf("cloud18-marketplace-gwu-price must be a positive number of Eur per GWU, got %q", value)
		}
		repman.Conf.Cloud18MarketplaceGWUPrice = f
		if repman.resourceManager != nil {
			repman.resourceManager.SetPrices(repman.billingPrices())
		}
	case "cloud18-hidden-partners":
		// scope:"server", partner plan only (refused above otherwise): persisted by SaveDynamic,
		// applied at once. An identifier no catalogue cluster carries hides nothing.
		repman.setHiddenPartnersSetting(name, value, false)
	case "cloud18-known-partners":
		// kept by replication-manager for cloud18-hide-new-partners; clearing it makes the next
		// catalogue read the baseline again (nothing hidden for it)
		repman.setHiddenPartnersSetting(name, value, false)
	case "cloud18-gateway-bandwidth-mbit":
		for i, p := range config.SplitGatewayList(value) {
			if f, err := strconv.ParseFloat(p, 64); err != nil || f <= 0 {
				return fmt.Errorf("cloud18-gateway-bandwidth-mbit: entry %d %q must be a positive number of Mb/s", i+1, p)
			}
		}
		repman.Conf.Cloud18GatewayBandwidthMbit = strings.Join(config.SplitGatewayList(value), ",")
	case "cloud18-marketplace-gwu-free-units":
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 {
			return fmt.Errorf("cloud18-marketplace-gwu-free-units must be a whole number of GWU, got %q", value)
		}
		repman.Conf.Cloud18MarketplaceGWUFreeUnits = n
	case "cloud18-marketplace-gwu-unit-mbit":
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || f <= 0 {
			return fmt.Errorf("cloud18-marketplace-gwu-unit-mbit must be a positive number of Mb/s per GWU, got %q", value)
		}
		repman.Conf.Cloud18MarketplaceGWUUnitMbit = f
	case "cloud18-marketplace-overcommit-price-pct", "cloud18-marketplace-undercommit-price-pct":
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 {
			return fmt.Errorf("%s must be a positive percent of the unit price, got %q", name, value)
		}
		if name == "cloud18-marketplace-overcommit-price-pct" {
			repman.Conf.Cloud18MarketplaceOvercommitPricePct = n
		} else {
			repman.Conf.Cloud18MarketplaceUndercommitPricePct = n
		}
	case "mcp-transport":
		if value != "api" && value != "sse" && value != "stdio" && value != "both" {
			return errors.New("mcp-transport must be api, sse, stdio or both")
		}
		repman.Conf.MCPTransport = value
		repman.restartMCPServer()
	case "mcp-port":
		repman.Conf.MCPPort = value
		repman.restartMCPServer()
	case "mcp-keep-alive-interval":
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 {
			return fmt.Errorf("mcp-keep-alive-interval must be a number of seconds, 0 for no ping, got %q", value)
		}
		repman.Conf.MCPKeepAliveInterval = n
		repman.restartMCPServer()
	case "mcp-bind-address":
		repman.Conf.MCPBindAddr = value
		repman.restartMCPServer()
	case "mcp-advertise-address":
		repman.Conf.MCPAdvertiseAddr = value
		repman.restartMCPServer()
	case "plugin-upgrade":
		switch value {
		case config.PluginUpgradeAuto, config.PluginUpgradeRestart:
			// an instance setting: every cluster's supervisor reads it from its own Conf
			repman.Conf.PluginUpgrade = value
			for _, cl := range repman.Clusters {
				cl.Conf.PluginUpgrade = value
			}
		case config.PluginUpgradeRequest:
			return fmt.Errorf("%s = %s is not available yet: the upgrade on the operator's request is planned; use auto or restart", name, value)
		default:
			return fmt.Errorf("invalid value for %s: %q, expected auto or restart", name, value)
		}
	case "cloud18-peer-health-mode":
		if value == "peering" || value == "smart" || value == "pulling" {
			// scope:"server" — persisted to default.toml by SaveDynamic (value != default).
			repman.Conf.Cloud18PeerHealthMode = value
			if repman.PeerManager != nil {
				repman.PeerManager.SetHealthMode(value)
			}
		}
	case "mail-max-pool":
		v, _ = strconv.Atoi(value)
		repman.Conf.MailMaxPool = v
		repman.Mailer.UpdateMaxPool(v)
	case "mail-timeout":
		v, _ = strconv.Atoi(value)
		repman.Conf.MailTimeout = v
		repman.Mailer.UpdateTimeout(v)
	default:
		return errors.New("setting not found")
	}

	repman.ConfigManager.SaveConfig(repman, false)
	return nil
}

func (repman *ReplicationManager) switchRepmanSetting(name string) error {
	//not immutable
	if !repman.Conf.IsVariableImmutable(name) {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, "INFO", "API receive switch setting %s", name)
	} else {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Overwriting an immutable parameter defined in config , please use config-merge command to preserve them between restart")
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, "INFO", "API receive switch setting %s", name)
	}

	switch name {
	case "cloud18-shared":
		repman.Conf.SwitchCloud18Shared()
	case "api-https-bind":
		repman.Conf.APIHttpsBind = !repman.Conf.APIHttpsBind
	case "api-server":
		repman.Conf.ApiServ = !repman.Conf.ApiServ
	case "api-swagger-enabled":
		repman.Conf.ApiSwaggerEnabled = !repman.Conf.ApiSwaggerEnabled
	case "api-secret-reveal":
		repman.Conf.APISecretReveal = !repman.Conf.APISecretReveal
	case "api-secret-reveal-admin-login":
		repman.Conf.APISecretRevealAdminLogin = !repman.Conf.APISecretRevealAdminLogin
	case "news":
		// scope:"server": the News panel of the cluster list, read at each request of /api/news
		repman.Conf.News = !repman.Conf.News
	case "mcp-server":
		repman.Conf.MCPServ = !repman.Conf.MCPServ
		repman.restartMCPServer()
	case "api-v3-server":
		repman.Conf.ApiV3Serv = !repman.Conf.ApiV3Serv
	case "cloud18-self-service-clusters":
		repman.Conf.Cloud18SelfServiceClusters = !repman.Conf.Cloud18SelfServiceClusters
	case "cloud18-self-service-clusters-can-borrow":
		repman.Conf.Cloud18SelfServiceClustersCanBorrow = !repman.Conf.Cloud18SelfServiceClustersCanBorrow
	case "cloud18-self-service-clusters-can-consume-for-sale":
		repman.Conf.Cloud18SelfServiceClustersCanConsumeForSale = !repman.Conf.Cloud18SelfServiceClustersCanConsumeForSale
		if repman.resourceManager != nil {
			repman.resourceManager.SetConsumeForSale(repman.Conf.Cloud18SelfServiceClustersCanConsumeForSale)
		}
	case "assistant-enabled":
		repman.Conf.AssistantEnabled = !repman.Conf.AssistantEnabled
		repman.assistantSettingsChanged()
	case "mcp-auth-enabled":
		repman.Conf.MCPAuthEnabled = !repman.Conf.MCPAuthEnabled
		repman.restartMCPServer()
	case "arbitration-external":
		if !repman.Conf.Arbitration && !repman.Conf.IsEligibleForArbitration() {
			return errors.New("arbitration requires a registered Cloud18 account with a support or partner subscription plan")
		}
		repman.Conf.Arbitration = !repman.Conf.Arbitration
	case "graphite-embedded":
		repman.Conf.GraphiteEmbedded = !repman.Conf.GraphiteEmbedded
	case "graphite-blacklist":
		repman.Conf.GraphiteBlacklist = !repman.Conf.GraphiteBlacklist
	case "graphite-metrics":
		repman.Conf.GraphiteMetrics = !repman.Conf.GraphiteMetrics
	case "http-server":
		repman.Conf.HttpServ = !repman.Conf.HttpServ
	case "http-use-react":
		repman.Conf.HttpUseReact = !repman.Conf.HttpUseReact
	case "monitoring-save-config":
		repman.Conf.ConfRewrite = !repman.Conf.ConfRewrite
	case "sysbench-v1":
		repman.Conf.SysbenchV1 = !repman.Conf.SysbenchV1
	case "scheduler-db-servers-receiver-use-ssl":
		repman.Conf.SchedulerReceiverUseSSL = !repman.Conf.SchedulerReceiverUseSSL
	case "mail-smtp-tls-skip-verify":
		repman.Conf.SwitchMailSmtpTlsSkipVerify()
		repman.Mailer.UpdateTLSConfig(repman.Conf.MailSMTPTLSSkipVerify)
	case "log-support":
		repman.Conf.LogSupport = !repman.Conf.LogSupport
	case "log-heartbeat":
		repman.Conf.LogHeartbeat = !repman.Conf.LogHeartbeat
		repman.Conf.SetImmuableFlag("log-heartbeat", repman.Conf.LogHeartbeat)
	case "monitoring-log-api-login":
		repman.Conf.MonitoringLogAPILogin = !repman.Conf.MonitoringLogAPILogin
	case "log-api-access":
		repman.Conf.LogAPIAccess = !repman.Conf.LogAPIAccess
	case "log-history-enable":
		repman.Conf.LogHistoryEnable = !repman.Conf.LogHistoryEnable
	case "cloud18-sso-login":
		// scope:"server": the admin's, in the global settings, persisted by SaveDynamic; refused
		// above when set in the configuration file (#2262). Cloud18SSO() reads it at each login, so
		// the Sign in with Cloud18 button appears or goes at once (#2367).
		repman.Conf.Cloud18SSOLogin = !repman.Conf.Cloud18SSOLogin
	case "cloud18-auto-reregister":
		// scope:"server": the admin's, in the global settings, persisted by SaveDynamic; read at
		// each refused git token (cloud18Reregister), so it applies at once
		repman.Conf.Cloud18AutoReregister = !repman.Conf.Cloud18AutoReregister
	case "cloud18-login-resume":
		// scope:"server" — persisted to default.toml by SaveDynamic (value != default). Applied at
		// once: off removes the kept logins, on keeps them from now on (#2341).
		repman.Conf.Cloud18LoginResume = !repman.Conf.Cloud18LoginResume
		if _, err := repman.Conf.LoadCloud18Logins(); err != nil {
			repman.Logrus.Warnf("cloud18-login-resume: %s", err)
		}
	case "monitoring-etc-credential-writer":
		// scope:"server": the child is started at the start only, so on takes effect at the
		// next start when repman runs as root; off stops the writes at once
		repman.Conf.MonitoringEtcCredentialWriter = !repman.Conf.MonitoringEtcCredentialWriter
	case "cloud18-disable-peers":
		// scope:"server" — persisted to default.toml by SaveDynamic (value != default),
		// which is merged back at startup. NOT ImmuableFlagMap (immutable.toml is never read).
		repman.Conf.Cloud18DisablePeers = !repman.Conf.Cloud18DisablePeers
	case "cloud18-disable-for-sale":
		// a paying customer only (a Support plan or a licence): said, not silently ignored
		if !repman.Conf.Cloud18ForSaleOptOutAllowed() {
			return errors.New("cloud18-disable-for-sale needs a Developer or Support plan, or a licence")
		}
		// scope:"server" — persisted to default.toml by SaveDynamic (value != default).
		repman.Conf.Cloud18DisableForSale = !repman.Conf.Cloud18DisableForSale
	case "cloud18-hide-new-partners":
		// scope:"server", partner plan only (refused above otherwise). Switched on, the partners
		// of the catalogue are recorded first: only those that appear afterwards are hidden.
		repman.setHiddenPartnersSetting(name, "", !repman.Conf.Cloud18HideNewPartners)
	default:
		return errors.New("setting not found")
	}
	repman.ConfigManager.SaveConfig(repman, false)
	return nil
}

// errImmutableGlobalSetting: the setting is set in the configuration file, on the command line or in
// the environment (#2262). Those are the operator's, on the host: no API call changes them, not even
// in memory until the next restart (where they would win anyway).
var errImmutableGlobalSetting = errors.New("set in the configuration file, the command line or the environment (immutable): change it there, not through the API")

// immutableGlobalSetting refuses a change of a setting the immutable configuration sets.
func (repman *ReplicationManager) immutableGlobalSetting(name string) error {
	if _, ok := repman.Conf.GetImmuableFlag(name); ok {
		return fmt.Errorf("%s: %w", name, errImmutableGlobalSetting)
	}
	return nil
}

func (repman *ReplicationManager) setServerSetting(user string, URL string, name string, value string) error {
	if err := repman.immutableGlobalSetting(name); err != nil {
		return err
	}
	if isHiddenPartnersSetting(name) && !repman.cloud18PartnerPlanActive() {
		return fmt.Errorf("%s: %w", name, errHiddenPartnersNeedPartnerPlan)
	}
	if config.IsInstanceNameSetting(name) {
		// the instance's name is where every server secret goes in a shared store: a change moves
		// them all (server_secret_kv_move.go), so the server secrets' owners only
		if err := repman.holdsServerCredentials(user); err != nil {
			return err
		}
	}
	if isServerSecretKey(name) {
		// a server secret: its owners only, then every cluster reads it from the server
		if err := repman.holdsServerCredentials(user); err != nil {
			return err
		}
		repman.serverSecrets.setMu.Lock()
		defer repman.serverSecrets.setMu.Unlock()
		if err := repman.setRepmanSetting(name, value); err != nil {
			return err
		}
		return repman.applyServerSecret(name)
	}
	err := repman.setRepmanSetting(name, value)
	if err != nil {
		return err
	}
	if isNewClusterDefaultSetting(name) {
		// Intentionally do not fan out to clusters: these are global defaults
		// that clusters may inherit/override independently (the default orchestrator:
		// a change of default never moves a cluster, #2657).
		return nil
	}
	if name == "api-credentials-acl-allow" || name == "api-credentials-acl-discard" {
		// setRepmanSetting gave it to every cluster already
		return nil
	}

	for _, cl := range repman.Clusters {
		//Don't print error with no valid ACL
		if cl.IsURLPassACL(user, URL, false) {
			repman.setClusterSetting(cl, name, value)
		}
	}

	return nil
}

func (repman *ReplicationManager) switchServerSetting(user string, URL string, name string, value string) error {
	if err := repman.immutableGlobalSetting(name); err != nil {
		return err
	}
	if isHiddenPartnersSetting(name) && !repman.cloud18PartnerPlanActive() {
		return fmt.Errorf("%s: %w", name, errHiddenPartnersNeedPartnerPlan)
	}
	if name == "monitoring-etc-credential-writer" {
		// off, a ban leaves the old password in the file under /etc: the server secrets' owners only
		if err := repman.holdsServerCredentials(user); err != nil {
			return err
		}
	}
	if value == "" {

		err := repman.switchRepmanSetting(name)
		if err != nil {
			return err
		}
		for cname, cl := range repman.Clusters {
			//Don't print error with no valid ACL
			if cl.IsURLPassACL(user, fmt.Sprintf(URL, cname), false) {
				repman.switchClusterSettings(cl, name)
			}
		}
	} else {
		err := repman.setRepmanSetting(name, value)
		if err != nil {
			return err
		}
		if isProvAppTemplateRepoSetting(name) {
			// Intentionally do not fan out to clusters: these are global defaults
			// that clusters may inherit/override independently.
			return nil
		}

		for _, cl := range repman.Clusters {
			//Don't print error with no valid ACL
			if cl.IsURLPassACL(user, URL, false) {
				repman.setClusterSetting(cl, name, value)
			}
		}
	}

	return nil
}

// validInstanceACL checks an instance ACL list before it reaches every cluster: entries
// user:grants[:clusters[:roles]], known role names in user:grants::roles, for
// api-credentials-acl-allow an entry for admin that keeps the global grant and for
// api-credentials-acl-discard no entry for admin: either would lock the instance's own
// administration out.
func validInstanceACL(name, value string) error {
	adminGlobal := false
	for _, e := range strings.Split(value, ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		user, grants, clusters, roles := misc.SplitAcls(e)
		if strings.TrimSpace(user) == "" || !strings.Contains(e, ":") {
			return fmt.Errorf("%s: invalid entry %q, expected user:grants[:clusters[:roles]]", name, e)
		}
		if name == "api-credentials-acl-discard" && user == "admin" {
			// a discard of admin's grants on every cluster would remove the way to undo it
			return fmt.Errorf("%s: admin's grants are never discarded at the instance level", name)
		}
		if name == "api-credentials-acl-allow" && clusters == "" && strings.TrimSpace(roles) != "" {
			// user:grants::roles: a word that is no role would drop the whole entry on every cluster
			known := config.GetRoleType()
			for _, r := range strings.Fields(roles) {
				if _, ok := known[r]; !ok {
					return fmt.Errorf("%s: entry of %s: %q is not a role (user:grants::roles gives roles on every cluster)", name, user, r)
				}
			}
		}
		if user == "admin" && slices.ContainsFunc(strings.Fields(grants), func(g string) bool { return strings.HasPrefix(g, "global") }) {
			adminGlobal = true
		}
	}
	if name == "api-credentials-acl-allow" && !adminGlobal {
		return fmt.Errorf("%s: admin must keep its entry with the global grant", name)
	}
	return nil
}

// parseSmtGain validates resource-manager-smt-gain: a finite number >= 0. NaN would pass a
// range check and poison the pool, the ledger and the rendered CPU quota.
func parseSmtGain(value string) (float64, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, fmt.Errorf("invalid resource-manager-smt-gain %q: a finite number >= 0 (1 or less = SMT not accounted)", value)
	}
	return f, nil
}
