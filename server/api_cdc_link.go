// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	repmanmcp "github.com/signal18/replication-manager/mcp"
	"github.com/signal18/replication-manager/peer"
)

// The actions on a CDC link's other side (monitor_cdc, MONITOR_PLUGIN.md): sent to the remote
// replication-manager through its own API, as the logged-in user's own Cloud18 identity (the token
// of audience replication-manager-api repman holds for the session), so the remote side's ACL
// decides; nothing is widened here. Never a password, never the CRM.

// CDCLinkActionResult is the remote replication-manager's answer to an action.
type CDCLinkActionResult struct {
	Link   string `json:"link"`
	Action string `json:"action"`
	Remote string `json:"remote"`
	Status int    `json:"status"`
	Answer string `json:"answer,omitempty"`
}

// cdcLinkActionTimeout bounds every call to the remote replication-manager.
const cdcLinkActionTimeout = 15 * time.Second

var errCDCLinkNoIdentity = errors.New("an action on a CDC link's other side runs as your own Cloud18 identity on the other instance: sign in with Cloud18")

// handlerMuxCDCLinkAction starts or stops the reader of a CDC link, or resets its stream, on the
// replication-manager of its destination.
// @Summary Act on the other side of a CDC link
// @Description Sends start (the reader's feed switched on), stop (switched off) or reset-stream (the stream restarted from zero, asked on the reader's cluster) to the replication-manager of the link's destination, through its API, as your own Cloud18 identity (your session's token, audience replication-manager-api): the remote side's ACL decides. Its answer is returned as it is.
// @Tags ClusterReplicationPlugins
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name (the source of the link)"
// @Param linkId path string true "The CDC link's id (cdcLinks[].id)"
// @Param action path string true "start, stop or reset-stream"
// @Success 200 {object} CDCLinkActionResult
// @Failure 400 {string} string "Unknown action, or no remote replication-manager"
// @Failure 403 {string} string "No valid ACL, or no Cloud18 identity of yours"
// @Failure 404 {string} string "No such link"
// @Failure 502 {string} string "The remote replication-manager refused or did not answer"
// @Router /api/clusters/{clusterName}/cdc-links/{linkId}/actions/{action} [post]
func (repman *ReplicationManager) handlerMuxCDCLinkAction(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		token := ""
		if claims, err := repman.GetJWTClaims(r); err == nil {
			token = repman.cloud18TokenFor(claims["Cloud18Token"], claims["Cloud18Login"])
		}
		res, status, err := repman.CDCLinkAction(mycluster, vars["linkId"], vars["action"], token)
		if err != nil {
			http.Error(w, err.Error(), status)
			return
		}
		writeArchiveJSON(w, res)
	})
}

// CDCLinkActionAs is CDCLinkAction for an MCP caller, as its own Cloud18 identity.
func (repman *ReplicationManager) CDCLinkActionAs(p *repmanmcp.Principal, mycluster *cluster.Cluster, linkID, action string) (any, error) {
	token := ""
	if p != nil {
		token = repman.cloud18TokenFor(p.Cloud18Token, p.Cloud18Login)
	}
	res, _, err := repman.CDCLinkAction(mycluster, linkID, action, token)
	return res, err
}

// CDCLinkAction sends the action on the link linkID of mycluster to its remote
// replication-manager, signed in with token (the caller's own Cloud18 token; "" refuses). The
// HTTP status of a refusal comes with its error.
func (repman *ReplicationManager) CDCLinkAction(mycluster *cluster.Cluster, linkID, action, token string) (CDCLinkActionResult, int, error) {
	if action != "start" && action != "stop" && action != "reset-stream" {
		return CDCLinkActionResult{}, http.StatusBadRequest, errors.New("action: start, stop or reset-stream")
	}
	var link *cluster.CDCLink
	for _, l := range mycluster.CDCLinks {
		if l.Id == linkID {
			link = l
			break
		}
	}
	if link == nil {
		return CDCLinkActionResult{}, http.StatusNotFound, fmt.Errorf("no CDC link %s on %s", linkID, mycluster.Name)
	}
	base := strings.TrimRight(link.Link.Link, "/")
	if base == "" || link.Link.Cluster == "" {
		return CDCLinkActionResult{}, http.StatusBadRequest, errors.New("this link has no remote replication-manager to act on")
	}
	if token == "" {
		return CDCLinkActionResult{}, http.StatusForbidden, errCDCLinkNoIdentity
	}
	res, err := cdcLinkRemoteAction(base, link.Link.Cluster, streamOfLink(link), action, token)
	if err != nil {
		return res, http.StatusBadGateway, err
	}
	res.Link = link.Id
	return res, http.StatusOK, nil
}

// streamOfLink is the index stream a link carries (all by default).
func streamOfLink(l *cluster.CDCLink) string {
	if l.CDCInfo != nil && l.CDCInfo.Index != "" {
		return l.CDCInfo.Index
	}
	return "all"
}

// cdcLinkRemoteAction signs in on the remote replication-manager at base with the user's token and
// sends the action for its cluster remoteCluster: the feed switched to the wanted state (read first:
// the setting is a switch), or the reset of the stream.
func cdcLinkRemoteAction(base, remoteCluster, stream, action, token string) (CDCLinkActionResult, error) {
	res := CDCLinkActionResult{Action: action, Remote: base + "/" + remoteCluster}
	pc := peer.NewPeerClient(base+"/", cdcLinkActionTimeout)
	if err := pc.PeerLoginWithBearer(token, "", ""); err != nil {
		return res, fmt.Errorf("login on %s as your Cloud18 identity: %w", base, err)
	}
	c := url.PathEscape(remoteCluster)
	var status int
	var body []byte
	var err error
	switch action {
	case "reset-stream":
		status, body, err = pc.Post("api/clusters/"+c+"/replication-plugin-actions/reset-stream/"+url.PathEscape(stream), nil)
	default:
		var streams []cluster.ReplicationStreamStatus
		st, b, gerr := pc.Get("api/clusters/" + c + "/replication-plugin-stream")
		if gerr != nil || st != http.StatusOK || json.Unmarshal(b, &streams) != nil {
			return res, fmt.Errorf("the feed of %s not read (HTTP %d): %v", remoteCluster, st, gerr)
		}
		enabled := false
		for _, s := range streams {
			if s.Side == "feed" {
				enabled = enabled || s.Enabled
			}
		}
		if enabled == (action == "start") {
			res.Status, res.Answer = http.StatusOK, "already "+map[bool]string{true: "started", false: "stopped"}[enabled]
			return res, nil
		}
		status, body, err = pc.Post("api/clusters/"+c+"/settings/actions/switch/replication-plugin-feed-enabled", nil)
	}
	if err != nil && status == 0 {
		return res, err
	}
	res.Status = status
	res.Answer = strings.TrimSpace(string(body))
	if len(res.Answer) > 2000 {
		res.Answer = res.Answer[:2000]
	}
	return res, nil
}
