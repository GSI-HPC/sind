// SPDX-License-Identifier: LGPL-3.0-or-later

package ui

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// visit is a request of a browser that opens target, from a page of
// site (a Sec-Fetch-Site value).
func visit(target, site string) *http.Request {
	r := request("GET", target)
	r.Header.Set("Sec-Fetch-Site", site)
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	r.Header.Set("Sec-Fetch-Dest", "document")
	return r
}

// TestLandOnSignIn_FromAnotherSite checks that the token exchange of a
// navigation that another site started, as the file of sind ui --open
// does, answers with a page of sind ui that goes on to the address: a
// browser sends no SameSite=Strict cookie on the redirect of such a
// navigation, and the first page asked it to sign in.
func TestLandOnSignIn_FromAnotherSite(t *testing.T) {
	for _, site := range []string{"cross-site", "same-site"} {
		ts := newTestServer(t)
		w := ts.do(visit("/clusters?realm=a&b=1&token=the-token", site))
		require.Equal(t, http.StatusOK, w.Code, site)
		assert.Empty(t, w.Header().Get("Location"))
		assert.Equal(t, "no-referrer", w.Header().Get("Referrer-Policy"))
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		body := w.Body.String()
		assert.Contains(t, body, `<meta http-equiv="refresh" content="0;url=/clusters?b=1&amp;realm=a">`)
		assert.Contains(t, body, `<a href="/clusters?b=1&amp;realm=a">Open sind ui</a>`)
		assert.NotContains(t, body, "the-token")
		assert.NotContains(t, body, "See Other", "the body of the redirect is dropped")
		cookies := w.Result().Cookies()
		require.Len(t, cookies, 1)

		// The next page of the session opens.
		ts.cookie = cookies[0]
		assert.Equal(t, http.StatusOK, ts.get(csrfPath).Code)
	}

	// A typed address and a client without Fetch metadata get the redirect.
	for _, r := range []*http.Request{visit("/?token=the-token", "none"), request("GET", "/?token=the-token")} {
		w := newTestServer(t).do(r)
		assert.Equal(t, http.StatusSeeOther, w.Code)
		assert.Equal(t, "/", w.Header().Get("Location"))
	}
}

// TestLandOnSignIn_KeepsTheSession checks that a second visit with the
// token keeps the session of a browser that has one: a new one replaced
// its cookie, and the tabs that it had open sent the CSRF token of the old
// one, which the server refused.
func TestLandOnSignIn_KeepsTheSession(t *testing.T) {
	ts := newTestServer(t).login()
	for site, want := range map[string]int{"none": http.StatusSeeOther, "cross-site": http.StatusOK} {
		r := visit("/nodes?token=the-token", site)
		r.AddCookie(ts.cookie)
		w := ts.do(r)
		assert.Equal(t, want, w.Code, site)
		assert.Empty(t, w.Result().Cookies(), "%s: no new session", site)
		if want == http.StatusSeeOther {
			assert.Equal(t, "/nodes", w.Header().Get("Location"))
		} else {
			assert.Contains(t, w.Body.String(), "url=/nodes")
		}
	}
	assert.Equal(t, ts.csrf, ts.get(csrfPath).Body.String(), "the session's CSRF token stays")

	// A wrong token is refused, also with a session.
	r := visit("/?token=wrong", "none")
	r.AddCookie(ts.cookie)
	w := ts.do(r)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.True(t, strings.Contains(w.Body.String(), "old or wrong token"), w.Body.String())

	// A cookie of no session of this run starts a new one.
	r = visit("/?token=the-token", "none")
	r.AddCookie(&http.Cookie{Name: ts.cookie.Name, Value: "other"})
	w = ts.do(r)
	assert.Equal(t, http.StatusSeeOther, w.Code)
	assert.Len(t, w.Result().Cookies(), 1)

	// A host without a port names no cookie.
	r = visit("/?token=the-token", "none")
	r.Host = "127.0.0.1"
	assert.False(t, ts.srv.hasLanding(r))
}
