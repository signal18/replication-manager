// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package meethelper

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/signal18/replication-manager/utils/misc"
)

const meetUrl string = "https://meet.signal18.io"

// MeetURL exposes the Meet/support service base URL for health probing.
const MeetURL = meetUrl

var meetToken string = ""

var meetClients []*MeetChatClient

var meetUsers []MeetUser

type MeetUser struct {
	UserName string
	Password string
	UserID   string
	Token    string
}

type MeetChatClient struct {
	Client                  *model.Client4
	UserID                  string
	TeamIds                 []string
	ChannelIdsOpen          map[string]string //public channel
	ChannelIdsPrivate       map[string]string //private channel
	ChannelIdsDirect        map[string]string //direct channel (to talk to other users)
	ChannelIdsOpenJoin      map[string]string //public channel to join
	URL                     string
	Token                   string
	AllUser                 map[string]string //to store id and name of all users (for direct chat)
	StatusUsers             map[string]string //to store status of users in direct chat
	UnReadMessagesByChannel map[string]int
}

type MeetChannelMessages struct {
	ChannelId      string
	ChannelType    string // O:Open, P:Private, D:Direct
	Messages       []MeetMessage
	UnReadMessages int
}

type MeetMessage struct {
	ID               string
	UserId           string
	OverriveUserName string
	ChannelID        string
	Message          string
	CreateAt         int64
	FileIds          []string
	FileMetadata     []MeetFile
	AlertMetadata    []MeetAlert
	MeetingMetadata  []MeetingData
}

type MeetFile struct {
	ID        string
	UserId    string
	ChannelID string
	Name      string
	CreateAt  int64
	Extension string
	Size      int
	MimeType  string
}

type MeetAlert struct {
	ID       string
	Color    string
	Text     string
	Fields   []MeetAlertField
	UserName string
}

type MeetingData struct {
	ID       string
	MeetLink string
	MeetName string
	Text     string
}

type MeetAlertField struct {
	Title string
	Value string
}

func CreateMeetUserClient(userName string, password string, isLogSupport bool) (string, error) {
	return createMeetUserClient(userName, password, func() (string, error) { return GetMeetToken(userName, password, isLogSupport) })
}

// CreateMeetUserClientWeb is CreateMeetUserClient for a person logged in to GitLab by the Cloud18
// login (#2182): web is that login's session, no password.
func CreateMeetUserClientWeb(userName string, web *http.Client, isLogSupport bool) (string, error) {
	return createMeetUserClient(userName, "", func() (string, error) { return meetTokenWith(web, isLogSupport) })
}

func createMeetUserClient(userName string, password string, getToken func() (string, error)) (string, error) {
	if IsMeetUserExist(userName) {
		if IsMeetClientExist(GetUserID(userName)) {
			return GetUserID(userName), nil
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tokenChan := make(chan string, 1)
	errChan := make(chan error, 1)

	go func() {
		meetTok, err := getToken()
		if err != nil {
			errChan <- err
			return
		}
		tokenChan <- meetTok
	}()

	select {
	case meetTok := <-tokenChan:
		client := CreateMeetClient(meetTok)
		if client == nil {
			return "", fmt.Errorf("Can't create meet client")
		}
		userID, err := client.GetMeetUserInfo()
		if err != nil {
			return "", err
		}

		client.UserID = userID

		meetUser := MeetUser{
			UserName: userName,
			Password: password,
			Token:    meetTok,
			UserID:   userID,
		}

		meetUsers = append(meetUsers, meetUser)
		meetClients = append(meetClients, client)
		return userID, nil

	case err := <-errChan:
		var authErr *MeetAuthRequiredError
		if errors.As(err, &authErr) {
			authErr.User = userName
		}
		return "", fmt.Errorf("error while getting MeetToken: %w", err)

	case <-ctx.Done():
		return "", fmt.Errorf("timeout while getting MeetToken: %w", ctx.Err())
	}
}

func IsMeetUserExist(userName string) bool {
	for _, user := range meetUsers {
		if user.UserName == userName {
			return true
		}
	}
	return false
}

func IsMeetClientExist(userID string) bool {
	for _, client := range meetClients {
		if client.UserID == userID {
			return true
		}
	}
	return false
}

func GetUserClient(userID string) (*MeetChatClient, error) {
	for _, client := range meetClients {
		if client.UserID == userID {
			return client, nil
		}
	}
	return nil, fmt.Errorf("Meet client not found")
}

func GetUserID(userName string) string {
	for _, user := range meetUsers {
		if user.UserName == userName {
			return user.UserID
		}
	}
	return ""
}

func RefreshUserClient(userID string, isLogSupport bool) (*MeetChatClient, error) {
	for _, user := range meetUsers {
		if user.UserID == userID {
			for _, client := range meetClients {
				if client.UserID == userID {
					newTok, err := GetMeetToken(user.UserName, user.Password, isLogSupport)
					if err != nil {
						return nil, err
					}
					user.Token = newTok
					client = CreateMeetClient(newTok)
					return client, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("Meet user not found")
}

// create a client for mattermost and set user info
func GetMeetClient(userID string, isLogSupport bool) (*MeetChatClient, error) {
	meetClient, err := GetUserClient(userID)

	//to recreate the client if undefined or if the user session is expired
	if meetClient == nil || meetClient.Client == nil || meetClient.UserID == "" || err != nil {
		meetClient, err = RefreshUserClient(userID, isLogSupport)
		if err != nil || meetClient == nil {
			return nil, err
		}
	}

	meetClient.UserID, err = meetClient.GetMeetUserInfo() //to get user info from mattermost serv
	if err != nil || meetClient.UserID == "" {
		if isLogSupport {
			fmt.Printf("GetMeetClient Error: failed to get user info : %e", err)
		}
		return meetClient, err
	}
	meetClient.TeamIds, err = meetClient.GetTeamIDs()
	if err != nil {
		if isLogSupport {
			fmt.Printf("GetMeetClient Error: failed to get user team : %e", err)
		}
		return meetClient, err
	}
	meetClient.AllUser, err = meetClient.GetAllUsers()
	if err != nil {
		if isLogSupport {
			fmt.Printf("GetMeetClient Error: failed to get all users : %e", err)
		}
		return meetClient, err
	}
	err = meetClient.UpdateChannels()
	if err != nil {
		if isLogSupport {
			fmt.Printf("GetMeetClient Error: failed to get all channels : %e", err)
		}
		return meetClient, err
	}
	meetClient.StatusUsers, err = meetClient.GetStatusUsers()
	if err != nil {
		if isLogSupport {
			fmt.Printf("GetMeetClient Error: failed to get users status : %e", err)
		}
		return meetClient, err
	}
	err = meetClient.SetUserStatusOnline()
	if err != nil {
		if isLogSupport {
			fmt.Printf("GetMeetClient Error: failed to set user as online : %e", err)
		}
		return meetClient, err
	}
	return meetClient, err
}

func CreateMeetClient(meetToken string) *MeetChatClient {
	//to recreate the client if undefined or if the user session is expired
	if meetToken != "" {
		client := model.NewAPIv4Client(meetUrl)
		// Bound the Mattermost API client: NewAPIv4Client defaults its HTTPClient
		// to no timeout, so a slow/hung meet server blocks the caller indefinitely.
		client.HTTPClient.Timeout = 30 * time.Second
		client.SetOAuthToken(meetToken)
		meetClient := &MeetChatClient{
			Client: client,
			URL:    meetUrl,
			Token:  meetToken,
		}
		return meetClient
	}
	return nil
}

// Follow the flow of the browser: log to mm using your gitlab account
func GetMeetToken(gitlabUser string, gitlabPassword string, isLogSupport bool) (string, error) {
	gitlabHost := "https://gitlab.signal18.io"

	//cookie jar
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 30 * time.Second}

	// 1. Login gitlab
	// 1.1 get the csrf from login page
	gitlabLoginPageURL := fmt.Sprintf("%s/users/sign_in", gitlabHost)

	body, err := misc.GetRequest(client, gitlabLoginPageURL)
	if err != nil {
		return "", err
	}

	gitCsrfToken, err := misc.ExtractValue(body, "name=\"authenticity_token\" value=\"([^\"]+)\"")
	if err != nil {
		if isLogSupport {
			fmt.Println("GetMeetToken: cannot extract CSFR token from gitlab:", err)
		}
		return "", err
	}

	//1.2 Send login credentials
	form := url.Values{
		"user[login]":        {gitlabUser},
		"user[password]":     {gitlabPassword},
		"authenticity_token": {gitCsrfToken},
	}
	_, err = misc.PostRequest(client, gitlabLoginPageURL, form, nil)
	if err != nil {
		if isLogSupport {
			fmt.Println("GetMeetToken: cannot post gitlab login credentials:", err)
		}
		return "", err
	}

	return meetTokenWith(client, isLogSupport)
}

// meetTokenWith logs in to meet with a client already logged in to GitLab (its cookies): meet
// uses GitLab as its login, so no password is needed here.
func meetTokenWith(client *http.Client, isLogSupport bool) (string, error) {
	return meetTokenAt(client, meetUrl, isLogSupport)
}

// MeetAuthRequiredError is returned when GitLab, instead of sending the login back to meet, shows
// a page that only the person can answer: its OAuth consent page ("Authorize Meet to use your
// account?") or its sign-in page (no GitLab session). repman never submits that page for them:
// the caller turns it into a support state (GWARN028).
type MeetAuthRequiredError struct {
	User   string // the GitLab account, filled by createMeetUserClient
	Reason string // MeetAuthConsent, MeetAuthSignIn or MeetAuthRefused
	Detail string // MeetAuthRefused: GitLab's reason
}

const (
	// MeetAuthConsent: GitLab asks the person to authorize the Meet application.
	MeetAuthConsent = "consent"
	// MeetAuthSignIn: GitLab has no session for the person and shows its sign-in page.
	MeetAuthSignIn = "signin"
	// MeetAuthRefused: GitLab refused the Meet application's request (its OAuth error page): a GitLab
	// setting of that application, which neither the person nor repman can answer.
	MeetAuthRefused = "refused"
)

func (e *MeetAuthRequiredError) Error() string {
	user := e.User
	if user == "" {
		user = "this account"
	}
	if e.Reason == MeetAuthRefused {
		return fmt.Sprintf("GitLab refused Meet's sign-in for %s: %s (a setting of the Meet application in GitLab)", user, e.Detail)
	}
	if e.Reason == MeetAuthConsent {
		return fmt.Sprintf("GitLab asks to authorize Meet for %s; an admin can mark the Meet application trusted in GitLab", user)
	}
	return fmt.Sprintf("GitLab asks %s to sign in before Meet; sign in to GitLab again", user)
}

// meetLoginMaxBody bounds what is read of a login page (the GitLab pages are a few hundred KB).
const meetLoginMaxBody = 2 << 20

// meetLoginMaxHops bounds the redirect pages (an HTML "you are being redirected" link) followed
// by hand, on top of the HTTP redirects the client follows itself.
const meetLoginMaxHops = 3

// meetRedirectLink matches the link of a redirect page only: a meta refresh, or the
// "You are being <a href=...>redirected</a>" body of a Rails or Go redirect. Never the first href
// of any page: on a full GitLab page that is a CSS asset.
var meetRedirectLink = []*regexp.Regexp{
	regexp.MustCompile(`(?i)<meta[^>]+http-equiv=["']?refresh["']?[^>]+content=["'][^"']*url=([^"'>]+)`),
	regexp.MustCompile(`(?i)<a\s+href="([^"]+)"[^>]*>\s*(?:redirected|found|see other|moved permanently|temporary redirect)\s*</a>`),
	// GitLab 18's "Redirecting" page of a trusted application (the authorization granted, the code
	// in the link, followed by a script in a browser): "<a href=...>Click here to redirect to ...</a>".
	// Unmatched, it was taken for the consent page (fresh-install test 2026-12-13).
	regexp.MustCompile(`(?i)<a\s+href="([^"]+)"[^>]*>\s*Click here to redirect to\b`),
}

// meetTokenAt walks meet's GitLab login from meetBase: the HTTP client follows the redirects
// (meet -> GitLab /oauth/authorize -> meet /signup/gitlab/complete -> redirect_to), and the page it
// ends on tells what happened: meet with its MMAUTHTOKEN cookie (logged in), GitLab's consent page
// or GitLab's sign-in page (MeetAuthRequiredError), or a redirect page whose link is followed,
// resolved against the URL of the response that carried it.
func meetTokenAt(client *http.Client, meetBase string, isLogSupport bool) (string, error) {
	if client == nil || client.Jar == nil {
		return "", fmt.Errorf("no GitLab session to log in to meet with")
	}
	meetParsedUrl, err := url.Parse(meetBase)
	if err != nil {
		return "", fmt.Errorf("meet URL %q: %w", meetBase, err)
	}
	next := fmt.Sprintf("%s/oauth/gitlab/login?redirect_to=%s", meetBase, url.QueryEscape(meetBase+"/signal18/channels/meetlogin"))

	for hop := 0; hop <= meetLoginMaxHops; hop++ {
		final, body, err := meetGet(client, next)
		if err != nil {
			if isLogSupport {
				fmt.Println("GetMeetToken: meet login request failed:", err)
			}
			return "", err
		}
		if tok := meetCookie(client.Jar, meetParsedUrl); tok != "" {
			return tok, nil
		}
		link := meetRedirectTarget(body)
		if msg := gitlabOAuthError(final, body); msg != "" {
			// held like a consent (GWARN028, retried after the hold), never retried at each API login
			return "", &MeetAuthRequiredError{Reason: MeetAuthRefused, Detail: msg}
		}
		if reason := meetLoginPage(final, body, link != ""); reason != "" {
			return "", &MeetAuthRequiredError{Reason: reason}
		}
		if link == "" {
			break
		}
		target, err := final.Parse(link)
		if err != nil || (target.Scheme != "http" && target.Scheme != "https") {
			return "", fmt.Errorf("meet login: bad redirect link %q on %s", link, final.Redacted())
		}
		next = target.String()
	}
	if isLogSupport {
		fmt.Println("GetMeetToken: Failed to retrieve meet token")
	}
	return "", fmt.Errorf("Failed to retrieve meet token")
}

// meetGet GETs u, following the HTTP redirects, and returns the URL of the final response with
// its body (bounded).
func meetGet(client *http.Client, u string) (*url.URL, string, error) {
	resp, err := client.Get(u)
	if err != nil {
		return nil, "", fmt.Errorf("failed GET request to %s: %v", u, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, meetLoginMaxBody))
	if err != nil {
		return nil, "", fmt.Errorf("failed to read response body: %v", err)
	}
	return resp.Request.URL, string(b), nil
}

// meetCookie is the MMAUTHTOKEN meet set in this login's jar, "" when none.
func meetCookie(jar http.CookieJar, meet *url.URL) string {
	for _, cookie := range jar.Cookies(meet) {
		if cookie.Name == "MMAUTHTOKEN" && cookie.Value != "" {
			return cookie.Value
		}
	}
	return ""
}

// meetLoginPage recognizes the GitLab page a login ended on: MeetAuthConsent for the OAuth
// authorize page (its form posts to /oauth/authorize), MeetAuthSignIn for the sign-in page, ""
// for anything else. The form decides first; the URL path alone decides only for a page that is
// no redirect page (redirect: the page carries a redirect link to follow).
func meetLoginPage(final *url.URL, body string, redirect bool) string {
	switch {
	case strings.Contains(body, `action="/oauth/authorize"`):
		return MeetAuthConsent
	case strings.Contains(body, `action="/users/sign_in"`):
		return MeetAuthSignIn
	case redirect:
		return ""
	}
	path := strings.TrimRight(final.Path, "/")
	switch {
	case strings.HasSuffix(path, "/oauth/authorize"):
		return MeetAuthConsent
	case strings.HasSuffix(path, "/users/sign_in"):
		return MeetAuthSignIn
	}
	return ""
}

// gitlabOAuthErrorText finds the message (GitLab's English text, deliberately: a localized or reworded
// page falls back to "an OAuth error page" below, or to meetLoginPage as before) of GitLab's OAuth error page ("An error has occurred" then
// the reason, e.g. "The requested scope is invalid, unknown, or malformed.").
var gitlabOAuthErrorText = regexp.MustCompile(`(?s)An error has occurred\s*(?:<[^>]+>\s*)*([^<]{1,300})`)

// gitlabOAuthError is the reason of GitLab's OAuth error page, "" for any other page. The error page
// is served at /oauth/authorize like the consent page but has no form: it was reported as "GitLab asks
// to authorize Meet" (fresh-install test 2026-12-13), while GitLab had refused the Meet application's
// request (invalid scope), something no person and no trusted-application setting can answer.
func gitlabOAuthError(final *url.URL, body string) string {
	if !strings.HasSuffix(strings.TrimRight(final.Path, "/"), "/oauth/authorize") || strings.Contains(body, `action="/oauth/authorize"`) {
		return ""
	}
	if m := gitlabOAuthErrorText.FindStringSubmatch(body); len(m) == 2 {
		return strings.TrimSpace(html.UnescapeString(m[1]))
	}
	if strings.Contains(body, "An error has occurred") {
		return "an OAuth error page"
	}
	return ""
}

// meetRedirectTarget is the link of a redirect page, unescaped, "" when the page is no redirect page.
func meetRedirectTarget(body string) string {
	for _, re := range meetRedirectLink {
		if m := re.FindStringSubmatch(body); len(m) == 2 {
			return html.UnescapeString(strings.TrimSpace(m[1]))
		}
	}
	return ""
}

func (c *MeetChatClient) GetMeetUserInfo() (string, error) {
	user, _, err := c.Client.GetMe(context.Background(), "")
	if err != nil {
		return "", err
	}

	return user.Id, err
}

func (c *MeetChatClient) GetTeamIDs() ([]string, error) {
	teams, _, err := c.Client.GetTeamsForUser(context.Background(), c.UserID, "")
	if len(teams) == 0 {
		err := c.JoinSignal18Team()
		if err != nil {
			return nil, err
		}
		teams, _, err = c.Client.GetTeamsForUser(context.Background(), c.UserID, "")
	}

	teamIDs := make([]string, len(teams))
	if err != nil {
		return teamIDs, err
	}

	for i, team := range teams {
		teamIDs[i] = team.Id
	}

	return teamIDs, nil
}

func (c *MeetChatClient) JoinSignal18Team() error {
	_, _, err := c.Client.AddTeamMember(context.Background(), "ugnppqx3jjribmik881k4pi1bh", c.UserID)
	return err
}

func (c *MeetChatClient) GetChannels() (map[string]string, map[string]string, map[string]string, map[string]string, map[string]int, error) {
	channels, _, err := c.Client.GetChannelsForUserWithLastDeleteAt(context.Background(), c.UserID, 0)
	channelsMapO := make(map[string]string)
	channelsMapP := make(map[string]string)
	channelsMapD := make(map[string]string)
	channelsMapOJoin := make(map[string]string)
	unReadMessagesByChannel := make(map[string]int)

	if err != nil {
		return channelsMapO, channelsMapP, channelsMapD, channelsMapOJoin, unReadMessagesByChannel, err
	}

	for _, channel := range channels {
		if channel.Type == "O" {
			channelsMapO[channel.Name] = channel.Id
		}
		if channel.Type == "P" {
			channelsMapP[channel.Name] = channel.Id
		}
		if channel.Type == "D" && channel.DeleteAt == 0 {
			directChannelId := strings.Replace(channel.Name, "__", "", 1)
			directChannelId = strings.Replace(directChannelId, c.UserID, "", 1)
			channelName := c.AllUser[directChannelId]
			if channelName != "" {
				channelsMapD[channelName] = channel.Id
			}
		}
		unReadMessages, err := c.GetUnReadMessages(channel.Id)
		if err == nil {
			unReadMessagesByChannel[channel.Id] = unReadMessages
		}

	}

	for _, team := range c.TeamIds {
		channels, _, err = c.Client.GetPublicChannelsForTeam(context.Background(), team, 0, 50, "")
		if err != nil {
			return channelsMapO, channelsMapP, channelsMapD, channelsMapOJoin, unReadMessagesByChannel, err
		}
		for _, channel := range channels {
			if !containsValue(channelsMapO, channel.Id) {
				channelsMapOJoin[channel.Name] = channel.Id
			}
		}
	}

	return channelsMapO, channelsMapP, channelsMapD, channelsMapOJoin, unReadMessagesByChannel, nil
}

// to set file and meta data
func (c *MeetChatClient) GetFilesMessagesMetadata(metadata []MeetFile, fileId string) []MeetFile {
	fileInfo, _, err := c.Client.GetFileInfo(context.Background(), fileId)

	if err == nil {
		fileInfo := MeetFile{
			ID:        fileInfo.Id,
			UserId:    fileInfo.CreatorId,
			ChannelID: fileInfo.ChannelId,
			Name:      fileInfo.Name,
			CreateAt:  fileInfo.CreateAt,
			Extension: fileInfo.Extension,
			MimeType:  fileInfo.MimeType,
			Size:      int(fileInfo.Size),
		}
		metadata = append(metadata, fileInfo)
	}
	return metadata
}

func (c *MeetChatClient) ReadMessages(channelID string, page int) (*MeetChannelMessages, error) {
	posts, _, err := c.Client.GetPostsForChannel(context.Background(), channelID, page, 30, "", true, false)
	if err != nil {
		return nil, err
	}

	messages := make([]MeetMessage, 0)
	for _, post := range posts.ToSlice() {
		message := MeetMessage{
			UserId:    post.UserId,
			ChannelID: post.ChannelId,
			Message:   post.Message,
			ID:        post.Id,
			CreateAt:  post.CreateAt,
		}
		if len(post.FileIds) > 0 {
			for _, fileId := range post.FileIds {
				message.FileMetadata = c.GetFilesMessagesMetadata(message.FileMetadata, fileId)
			}
		}
		if post.Type == "slack_attachment" {
			attachments := post.Attachments()
			props := post.GetProps()

			for _, attachment := range attachments {
				alert := MeetAlert{
					ID:       post.Id,
					Color:    attachment.Color,
					Text:     attachment.Fallback,
					UserName: props["override_username"].(string),
				}
				fields := attachment.Fields
				for _, field := range fields {
					alertField := MeetAlertField{
						Title: field.Title,
						Value: field.Value.(string),
					}
					alert.Fields = append(alert.Fields, alertField)
				}
				message.OverriveUserName = props["override_username"].(string)
				message.AlertMetadata = append(message.AlertMetadata, alert)
			}

		}
		if post.Type == "custom_jitsi" {
			attachments := post.Attachments()
			props := post.GetProps()

			for _, attachment := range attachments {
				meetingData := MeetingData{
					ID:       props["meeting_id"].(string),
					Text:     attachment.Fallback,
					MeetLink: props["meeting_link"].(string),
					MeetName: props["default_meeting_topic"].(string),
				}

				message.MeetingMetadata = append(message.MeetingMetadata, meetingData)
			}
		}
		messages = append(messages, message)

	}

	//A modifier, peut être inverser key et value dans les map des channels ???
	var channelType string
	if containsValue(c.ChannelIdsOpen, channelID) {
		channelType = "O"
	} else if containsValue(c.ChannelIdsPrivate, channelID) {
		channelType = "P"
	} else if containsValue(c.ChannelIdsDirect, channelID) {
		channelType = "D"
	} else {
		channelType = "Unknown"
	}

	channelMessages := &MeetChannelMessages{
		ChannelId:   channelID,
		ChannelType: channelType,
		Messages:    messages,
	}

	return channelMessages, nil
}

func containsValue(m map[string]string, value string) bool {
	for _, v := range m {
		if v == value {
			return true
		}
	}
	return false
}

func getValue(m map[string]string, value string) string {
	for k, v := range m {
		if v == value {
			return k
		}
	}
	return ""
}

func (c *MeetChatClient) PostMessage(channelID, message string) (string, error) {

	post := &model.Post{
		ChannelId: channelID,
		Message:   message,
	}

	post_mod, _, err := c.Client.CreatePost(context.Background(), post)
	if err != nil {
		return "", err
	}

	//fmt.Println("Message posted successfully on Mattermost", post_mod.Id)

	//if a user post a message, it means he read the channel
	err = c.ViewMessages(channelID)

	return post_mod.Id, err
}

func (c *MeetChatClient) PostAdvancedMessage(post *model.Post, markAsRead bool) (string, error) {

	post_mod, resp, err := c.Client.CreatePost(context.Background(), post)
	if err != nil {
		fmt.Println("PostMessage Mattermost Error:", err, resp.StatusCode)
		return "", err
	}

	if markAsRead {
		err = c.ViewMessages(post.ChannelId)
	}

	return post_mod.Id, err
}

func (c *MeetChatClient) PostMeetingLink(channelID, meetingId string) (string, error) {

	fallback := c.AllUser[c.UserID] + " has started a meeting"
	meetingLink := "https://jitsi.opensvc.com/" + meetingId + "#config.callDisplayName=%22Jitsi%20Meeting%22"

	post := &model.Post{
		ChannelId: channelID,
		UserId:    c.UserID,
		Type:      "custom_jitsi",
		Props: map[string]interface{}{
			"meeting_link":          meetingLink,
			"meeting_id":            meetingId,
			"default_meeting_topic": "Jitsi Meeting",
			"attachments": []model.SlackAttachment{
				{Fallback: fallback},
			},
		},
	}

	post_mod, _, err := c.Client.CreatePost(context.Background(), post)
	if err != nil {
		return "", err
	}

	//fmt.Println("Message posted successfully on Mattermost", post_mod.Id)

	//if a user post a message, it means he read the channel
	err = c.ViewMessages(channelID)

	return post_mod.Id, err
}

func (c *MeetChatClient) GetAllUsers() (map[string]string, error) {
	if len(c.TeamIds) == 0 {
		return nil, fmt.Errorf("GetAllUsers Mattermost Error: No team for user")
	}
	users, _, err := c.Client.GetUsersInTeam(context.Background(), c.TeamIds[0], 0, 100, "")

	usersMap := make(map[string]string)

	if err != nil {
		return usersMap, err
	}

	for _, user := range users {
		usersMap[user.Id] = user.Username
	}

	return usersMap, nil
}

func (c *MeetChatClient) GetUnReadMessages(channelID string) (int, error) {

	channelUnread, _, err := c.Client.GetChannelUnread(context.Background(), channelID, c.UserID)
	if err != nil {
		return 0, err
	}

	return int(channelUnread.MsgCount), nil
}

// to update the channels to load unread messages
func (c *MeetChatClient) UpdateChannels() error {
	var err error
	c.ChannelIdsOpen, c.ChannelIdsPrivate, c.ChannelIdsDirect, c.ChannelIdsOpenJoin, c.UnReadMessagesByChannel, err = c.GetChannels()
	return err
}

// to set message as read when a user see it, delete the channel from the map of unread messages
func (c *MeetChatClient) ViewMessages(channelID string) error {
	_, _, err := c.Client.ViewChannel(context.Background(), c.UserID, &model.ChannelView{
		ChannelId:                 channelID,
		CollapsedThreadsSupported: true,
	})

	if err != nil {
		return err
	}

	c.UnReadMessagesByChannel[channelID] = 0
	return nil
}

// to create direct channel with a user
func (c *MeetChatClient) CreateDirectChannel(userID string) (string, string, error) {
	channel, _, err := c.Client.CreateDirectChannel(context.Background(), c.UserID, userID)
	if err != nil {
		return "", "", err
	}

	//update the direct channels
	err = c.UpdateChannels()

	return channel.Id, getValue(c.ChannelIdsDirect, channel.Id), err
}

func (c *MeetChatClient) CreateOpenChannel(channelName string) (string, string, error) {
	channel, _, err := c.Client.CreateChannel(context.Background(), &model.Channel{
		CreatorId:   c.UserID,
		Name:        channelName,
		DisplayName: channelName,
		Type:        model.ChannelTypeOpen,
		TeamId:      c.TeamIds[0],
	})

	if err != nil {
		return "", "", err
	}

	//update the direct channels
	err = c.UpdateChannels()

	return channel.Id, getValue(c.ChannelIdsOpen, channel.Id), err
}

func (c *MeetChatClient) CreatePrivateChannel(channelName string) (string, string, error) {
	channel, _, err := c.Client.CreateChannel(context.Background(), &model.Channel{
		CreatorId:   c.UserID,
		Name:        channelName,
		DisplayName: channelName,
		Type:        model.ChannelTypePrivate,
		TeamId:      c.TeamIds[0],
	})

	if err != nil {
		return "", "", err
	}

	//update the direct channels
	err = c.UpdateChannels()

	return channel.Id, getValue(c.ChannelIdsPrivate, channel.Id), err
}

func (c *MeetChatClient) DeleteChannel(channelID string) error {
	_, err := c.Client.DeleteChannel(context.Background(), channelID)
	if err != nil {
		return err
	}

	//update the direct channels
	err = c.UpdateChannels()

	return err
}

func (c *MeetChatClient) LeaveChannel(channelID string) error {
	_, err := c.Client.RemoveUserFromChannel(context.Background(), channelID, c.UserID)
	if err != nil {
		return err
	}

	//update the direct channels
	err = c.UpdateChannels()

	return err
}

func (c *MeetChatClient) AddUserChannel(channelID string, userID string) error {
	_, _, err := c.Client.AddChannelMember(context.Background(), channelID, userID)
	if err != nil {
		return err
	}

	//update the direct channels
	err = c.UpdateChannels()
	return err
}

// to set user as online
func (c *MeetChatClient) SetUserStatusOnline() error {
	_, _, err := c.Client.UpdateUserStatus(context.Background(), c.UserID, &model.Status{UserId: c.UserID, Status: "online"})
	return err
}

// to set user as offline
func (c *MeetChatClient) SetUserStatusOffline() error {
	_, _, err := c.Client.UpdateUserStatus(context.Background(), c.UserID, &model.Status{UserId: c.UserID, Status: "offline"})
	return err
}

// to set user as away
func (c *MeetChatClient) SetUserStatusAway() error {
	_, _, err := c.Client.UpdateUserStatus(context.Background(), c.UserID, &model.Status{UserId: c.UserID, Status: "away"})
	return err
}

// to get status of users from direct channel
func (c *MeetChatClient) GetStatusUsers() (map[string]string, error) {
	statusUsers := make(map[string]string)
	for userName, _ := range c.ChannelIdsDirect {
		userId := getValue(c.AllUser, userName)
		status, _, err := c.Client.GetUserStatus(context.Background(), userId, "")
		if err != nil {
			return statusUsers, err
		}
		if status != nil {
			statusUsers[userName] = status.Status
		}
	}
	return statusUsers, nil
}

func ClearMeetClient(userID string, isSupportLog bool) {
	/*client, err := GetMeetClient(userID, isSupportLog)
	if err != nil {
		return
	}
	client.Client = nil
	client.Token = ""*/
	return
}

// to upload a file on a channel
func (c *MeetChatClient) UploadFileOnChannel(channelID string, fileBytes []byte, fileName string, message string) error {
	fileRes, _, err := c.Client.UploadFile(context.Background(), fileBytes, channelID, fileName)

	if fileRes == nil || err != nil {
		return err
	}

	// Create a post with the file attached
	post := &model.Post{
		ChannelId: channelID,
		Message:   message,
		FileIds:   []string{fileRes.FileInfos[0].Id}, // Attach the uploaded file to the post
	}

	// Post the message with the file attachment
	if _, _, err := c.Client.CreatePost(context.Background(), post); err != nil {
		return err
	}

	return nil
}

// to download a file with the fileId
func (c *MeetChatClient) DownloadFileFromChannel(fileId string) ([]byte, string, error) {
	fileBytes, _, err := c.Client.GetFile(context.Background(), fileId)

	if err != nil {
		return nil, "", err
	}

	fileInfo, _, err := c.Client.GetFileInfo(context.Background(), fileId)

	if err != nil {
		return nil, "", err
	}

	return fileBytes, fileInfo.Name, nil
}
