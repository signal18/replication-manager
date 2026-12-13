// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package meethelper

import (
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeLogin is a meet server and a GitLab server: meet's /oauth/gitlab/login sends to GitLab's
// /oauth/authorize, whose answer is set by the test; meet's /signup/gitlab/complete sets the
// MMAUTHTOKEN cookie.
type fakeLogin struct {
	meet, gitlab *httptest.Server
	authorize    func(w http.ResponseWriter, r *http.Request, meet string)
	cssGets      int
}

func newFakeLogin(t *testing.T) *fakeLogin {
	f := &fakeLogin{}
	f.gitlab = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/authorize":
			f.authorize(w, r, f.meet.URL)
		case "/users/sign_in":
			w.Write([]byte(`<html><head><link rel="stylesheet" href="/assets/application-abc.css"></head>` +
				`<body><form action="/users/sign_in" method="post"><input name="authenticity_token" value="x"></form></body></html>`))
		case "/assets/application-abc.css":
			f.cssGets++
			w.Write([]byte("body{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	f.meet = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/gitlab/login":
			http.Redirect(w, r, f.gitlab.URL+"/oauth/authorize?client_id=meet", http.StatusFound)
		case "/signup/gitlab/complete":
			http.SetCookie(w, &http.Cookie{Name: "MMAUTHTOKEN", Value: "tok-" + r.URL.Query().Get("code"), Path: "/"})
			http.Redirect(w, r, "/signal18/channels/meetlogin", http.StatusFound)
		case "/signal18/channels/meetlogin":
			w.Write([]byte(`<html><head><link href="/static/main.css"></head><body>meet</body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() { f.meet.Close(); f.gitlab.Close() })
	return f
}

func jarClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

// GitLab knows the person and trusts Meet: the HTTP redirects land on meet with its cookie.
func TestMeetTokenAtRedirectsToMeet(t *testing.T) {
	f := newFakeLogin(t)
	f.authorize = func(w http.ResponseWriter, r *http.Request, meet string) {
		http.Redirect(w, r, meet+"/signup/gitlab/complete?code=c1", http.StatusFound)
	}
	tok, err := meetTokenAt(jarClient(), f.meet.URL, false)
	if err != nil || tok != "tok-c1" {
		t.Fatalf("token %q, err %v; want tok-c1", tok, err)
	}
}

// GitLab shows its consent page (a full page whose first href is a relative CSS asset): a typed
// consent error, the form is not submitted, and the asset is never fetched.
func TestMeetTokenAtConsentPage(t *testing.T) {
	f := newFakeLogin(t)
	posted := false
	f.authorize = func(w http.ResponseWriter, r *http.Request, meet string) {
		if r.Method == http.MethodPost {
			posted = true
		}
		w.Write([]byte(`<html><head><link rel="stylesheet" href="/assets/application-abc.css"></head><body>` +
			`<h3>Authorize Meet to use your account?</h3><form action="/oauth/authorize" method="post">` +
			`<input type="submit" value="Authorize"></form></body></html>`))
	}
	_, err := meetTokenAt(jarClient(), f.meet.URL, false)
	var authErr *MeetAuthRequiredError
	if !errors.As(err, &authErr) || authErr.Reason != MeetAuthConsent {
		t.Fatalf("err %v; want a consent MeetAuthRequiredError", err)
	}
	if posted || f.cssGets != 0 {
		t.Fatalf("consent posted %v, css fetched %d times: want neither", posted, f.cssGets)
	}
}

// No GitLab session: GitLab sends to its sign-in page, a typed sign-in error.
func TestMeetTokenAtSignInPage(t *testing.T) {
	f := newFakeLogin(t)
	f.authorize = func(w http.ResponseWriter, r *http.Request, meet string) {
		http.Redirect(w, r, "/users/sign_in", http.StatusFound)
	}
	_, err := meetTokenAt(jarClient(), f.meet.URL, false)
	var authErr *MeetAuthRequiredError
	if !errors.As(err, &authErr) || authErr.Reason != MeetAuthSignIn {
		t.Fatalf("err %v; want a sign-in MeetAuthRequiredError", err)
	}
	if f.cssGets != 0 {
		t.Fatalf("css fetched %d times, want 0", f.cssGets)
	}
}

// A redirect page with a relative link (no HTTP redirect): the link is resolved against the URL of
// the page that carried it, here on the meet host.
func TestMeetTokenAtRelativeRedirectLink(t *testing.T) {
	f := newFakeLogin(t)
	f.authorize = func(w http.ResponseWriter, r *http.Request, meet string) {
		// Back on meet by an absolute link, then meet answers with a relative one.
		w.Write([]byte(`<html><body>You are being <a href="` + meet + `/relay">redirected</a>.</body></html>`))
	}
	meetMux := f.meet.Config.Handler
	f.meet.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/relay" {
			w.Write([]byte(`<html><head><meta http-equiv="refresh" content="0; url=/signup/gitlab/complete?code=c2&amp;state=s"></head></html>`))
			return
		}
		meetMux.ServeHTTP(w, r)
	})
	tok, err := meetTokenAt(jarClient(), f.meet.URL, false)
	if err != nil || tok != "tok-c2" {
		t.Fatalf("token %q, err %v; want tok-c2", tok, err)
	}
}

// The user is named in the error the caller turns into the support state.
func TestMeetAuthRequiredErrorMessage(t *testing.T) {
	e := &MeetAuthRequiredError{User: "ops@example.com", Reason: MeetAuthConsent}
	want := "GitLab asks to authorize Meet for ops@example.com; an admin can mark the Meet application trusted in GitLab"
	if e.Error() != want {
		t.Fatalf("got %q", e.Error())
	}
}

// GitLab refuses the Meet application's request itself (its OAuth error page at /oauth/authorize, no
// form): a refused error naming GitLab's reason, held like a consent, never taken for a consent.
func TestMeetTokenAtOAuthErrorPage(t *testing.T) {
	f := newFakeLogin(t)
	f.authorize = func(w http.ResponseWriter, r *http.Request, meet string) {
		// GitLab 18.11's page, as served for the Meet application on 2026-12-13
		w.Write([]byte("<html><body><header><div><h1 class=\"gl-heading-1\" data-testid=\"page-heading\">\nAn error has occurred\n</h1>\n</div>\n</header>\n" +
			"<main role=\"main\">\n<pre>The requested scope is invalid, unknown, or malformed.</pre>\n</main></body></html>"))
	}
	_, err := meetTokenAt(jarClient(), f.meet.URL, false)
	var authErr *MeetAuthRequiredError
	if !errors.As(err, &authErr) || authErr.Reason != MeetAuthRefused {
		t.Fatalf("err %v; want a refused MeetAuthRequiredError (held like a consent)", err)
	}
	if !strings.Contains(err.Error(), "The requested scope is invalid, unknown, or malformed.") {
		t.Fatalf("err %v; want GitLab's reason", err)
	}
}

// GitLab 18 grants a trusted application on its "Redirecting" page (served at /oauth/authorize, the
// code in a "Click here to redirect to" link, then a script): the link is followed to meet's cookie,
// never taken for the consent page.
func TestMeetTokenAtGitLabRedirectingPage(t *testing.T) {
	f := newFakeLogin(t)
	f.authorize = func(w http.ResponseWriter, r *http.Request, meet string) {
		u := meet + "/signup/gitlab/complete?code=c9&amp;state=s"
		w.Write([]byte("<html><body><header><h1 class=\"gl-heading-1\" data-testid=\"page-heading\">\nRedirecting\n</h1></header>\n<div>\n" +
			"<a href=\"" + u + "\">Click here to redirect to " + u + "</a></div><script>const redirectUri = \"" + u + "\";</script></body></html>"))
	}
	tok, err := meetTokenAt(jarClient(), f.meet.URL, false)
	if err != nil || tok != "tok-c9" {
		t.Fatalf("token %q, err %v; want tok-c9", tok, err)
	}
}
