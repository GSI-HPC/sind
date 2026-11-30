// SPDX-License-Identifier: LGPL-3.0-or-later

package ui

import (
	"crypto/subtle"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/GSI-HPC/go-clikit/localweb"
	"github.com/GSI-HPC/go-clikit/localweb/session"
)

// landingPage takes the browser from the address with the token to the
// address without it. It is a page of sind ui's own origin, so that the
// navigation to the address starts there: a browser does not send a
// SameSite=Strict cookie on a redirect of a navigation that began on
// another site, such as the file that `sind ui --open` opens, and the
// session's first page would ask it to sign in. The meta refresh needs no
// script, which the Content-Security-Policy allows only from a file.
var landingPage = template.Must(template.New("landing").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta http-equiv="refresh" content="0;url={{.}}">
<title>sind ui</title>
</head>
<body><p><a href="{{.}}">Open sind ui</a></p></body>
</html>
`))

// landings holds the IDs of the sessions that the token exchange started.
type landings struct {
	mu  sync.Mutex
	ids map[string]bool
}

func (l *landings) add(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ids == nil {
		l.ids = map[string]bool{}
	}
	l.ids[id] = true
}

func (l *landings) has(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ids[id]
}

// landOnSignIn wraps the session middleware next for a visit with the
// launch token:
//
//   - A browser that has a session of this run keeps it: a new one would
//     replace its cookie, and the tabs that it has open would send the CSRF
//     token of the old session, which the server then refuses.
//   - For a navigation that another site started (Sec-Fetch-Site
//     cross-site or same-site), the exchange of next answers with
//     landingPage, not with its redirect (303), so that the browser sends
//     the new cookie with the next page. A typed address (none) and a
//     client without Fetch metadata get the redirect.
func (s *Server) landOnSignIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !localweb.SafeMethod(r.Method) || !r.URL.Query().Has(session.TokenParam) {
			next.ServeHTTP(w, r)
			return
		}
		if s.hasLanding(r) && subtle.ConstantTimeCompare([]byte(r.URL.Query().Get(session.TokenParam)), []byte(s.token)) == 1 {
			q := r.URL.Query()
			q.Del(session.TokenParam)
			to := url.URL{Path: "/" + strings.TrimLeft(r.URL.Path, "/"), RawQuery: q.Encode()}
			if fromElsewhere(r) {
				land(w, to.String())
			} else {
				http.Redirect(w, r, to.String(), http.StatusSeeOther)
			}
			return
		}
		next.ServeHTTP(&landingWriter{ResponseWriter: w, landings: &s.landings, land: fromElsewhere(r)}, r)
	})
}

// fromElsewhere reports whether a page of another site started the
// navigation r.
func fromElsewhere(r *http.Request) bool {
	site := r.Header.Get("Sec-Fetch-Site")
	return site == "cross-site" || site == "same-site"
}

// hasLanding reports whether r carries the cookie of a session that the
// exchange of this run started.
func (s *Server) hasLanding(r *http.Request) bool {
	_, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		return false
	}
	c, err := r.Cookie(cookiePrefix + port)
	return err == nil && s.landings.has(c.Value)
}

// landingWriter keeps the ID of the session that the token exchange
// started and, with land, turns its redirect into landingPage.
type landingWriter struct {
	http.ResponseWriter
	landings *landings
	land     bool
	landed   bool
}

func (lw *landingWriter) WriteHeader(code int) {
	if code != http.StatusSeeOther {
		lw.ResponseWriter.WriteHeader(code)
		return
	}
	h := lw.Header()
	for _, line := range h.Values("Set-Cookie") {
		if c, err := http.ParseSetCookie(line); err == nil && strings.HasPrefix(c.Name, cookiePrefix) {
			lw.landings.add(c.Value)
		}
	}
	if !lw.land {
		lw.ResponseWriter.WriteHeader(code)
		return
	}
	to := h.Get("Location")
	h.Del("Location")
	lw.landed = true
	land(lw.ResponseWriter, to)
}

// Write drops the body of the redirect, which landingPage replaces.
func (lw *landingWriter) Write(b []byte) (int, error) {
	if lw.landed {
		return len(b), nil
	}
	return lw.ResponseWriter.Write(b)
}

// land answers with landingPage to the address to.
func land(w http.ResponseWriter, to string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = landingPage.Execute(w, to)
}
