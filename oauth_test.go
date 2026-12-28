package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// OAuth results must land on /signup — the only page that consumes ?claim= /
// ?oauth_error=. Redirecting to / (the landing page) silently broke sign-in.
func TestOAuthRedirectsLandOnSignup(t *testing.T) {
	t.Setenv("GOOGLE_CLIENT_ID", "")
	t.Setenv("GOOGLE_CLIENT_SECRET", "")
	rec := httptest.NewRecorder()
	startOAuth(googleProvider())(rec, httptest.NewRequest("GET", "/auth/google", nil))
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/signup?oauth_error=") {
		t.Fatalf("unconfigured provider redirect = %q, want /signup?oauth_error=...", loc)
	}
}

func TestOAuthStartSetsStateCookie(t *testing.T) {
	t.Setenv("GOOGLE_CLIENT_ID", "id")
	t.Setenv("GOOGLE_CLIENT_SECRET", "secret")
	t.Setenv("PORTAL_BASE_URL", "http://example.com") // httptest's default request host
	rec := httptest.NewRecorder()
	startOAuth(googleProvider())(rec, httptest.NewRequest("GET", "/auth/google", nil))
	var state string
	for _, c := range rec.Result().Cookies() {
		if c.Name == stateCookie {
			state = c.Value
		}
	}
	if state == "" || !strings.Contains(rec.Header().Get("Location"), "state="+state) {
		t.Fatalf("state cookie %q not matching the authorize URL %q", state, rec.Header().Get("Location"))
	}
}

// The state cookie is host-only, so a flow started on a non-canonical host must
// first bounce to PORTAL_BASE_URL's host — otherwise the callback (which the
// provider sends to PORTAL_BASE_URL) never sees the cookie.
func TestOAuthStartBouncesToCanonicalHost(t *testing.T) {
	t.Setenv("GOOGLE_CLIENT_ID", "id")
	t.Setenv("GOOGLE_CLIENT_SECRET", "secret")
	t.Setenv("PORTAL_BASE_URL", "https://portal.example.org")
	req := httptest.NewRequest("GET", "http://lumina-portal.onrender.com/auth/google", nil)
	rec := httptest.NewRecorder()
	startOAuth(googleProvider())(rec, req)
	if loc := rec.Header().Get("Location"); loc != "https://portal.example.org/auth/google" {
		t.Fatalf("redirect = %q, want the canonical host", loc)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("no state cookie should be set on the non-canonical host")
	}
}

// A callback whose state wasn't started in THIS browser (no/mismatched cookie)
// must be rejected before any token exchange — this blocks OAuth login CSRF.
func TestOAuthCallbackRejectsStateFromAnotherBrowser(t *testing.T) {
	for name, cookie := range map[string]string{"no cookie": "", "mismatched cookie": "someone-elses-state"} {
		t.Run(name, func(t *testing.T) {
			state := putState("google")
			req := httptest.NewRequest("GET", "/auth/google/callback?code=abc&state="+state, nil)
			if cookie != "" {
				req.AddCookie(&http.Cookie{Name: stateCookie, Value: cookie})
			}
			rec := httptest.NewRecorder()
			callbackOAuth(googleProvider())(rec, req)
			if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/signup?oauth_error=") {
				t.Fatalf("redirect = %q, want /signup?oauth_error=...", loc)
			}
			if _, ok := takeState(state); ok {
				t.Fatal("state should be consumed even on rejection")
			}
		})
	}
}

// Behind a TLS-terminating proxy (Render/Fly) r.TLS is nil; the session cookie
// must still be Secure.
func TestIsHTTPSBehindProxy(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	if isHTTPS(r) {
		t.Fatal("plain HTTP request reported as HTTPS")
	}
	r.Header.Set("X-Forwarded-Proto", "https")
	if !isHTTPS(r) {
		t.Fatal("X-Forwarded-Proto: https not honoured")
	}
}

func TestSweepOAuthDropsExpiredOnly(t *testing.T) {
	oauthMu.Lock()
	stateStore["old"] = expiring{"google", time.Now().Add(-time.Minute)}
	stateStore["new"] = expiring{"google", time.Now().Add(time.Minute)}
	oauthMu.Unlock()
	sweepOAuth()
	oauthMu.Lock()
	defer oauthMu.Unlock()
	_, oldState := stateStore["old"]
	_, newState := stateStore["new"]
	if oldState || !newState {
		t.Fatalf("sweep wrong: old state kept=%v, fresh state kept=%v", oldState, newState)
	}
	delete(stateStore, "new")
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The whole way through both providers, with made-up answers of Google and GitHub.
func TestOAuthSignInEndToEnd(t *testing.T) {
	if err := initStore(filepath.Join(t.TempDir(), "portal.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pdb.Close() })
	t.Setenv("PORTAL_BASE_URL", "https://portal.example")
	for _, k := range []string{"GOOGLE", "GITHUB"} {
		t.Setenv(k+"_CLIENT_ID", "id-"+k)
		t.Setenv(k+"_CLIENT_SECRET", "secret-"+k)
	}
	googleUser := `{"email":"ann@corp.example","email_verified":true}`
	githubMails := `[{"email":"wrong@corp.example","primary":true,"verified":false},{"email":"bob@corp.example","primary":false,"verified":true}]`
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		body := ""
		switch r.URL.Host + r.URL.Path {
		case "oauth2.googleapis.com/token", "github.com/login/oauth/access_token":
			r.ParseForm()
			if r.PostForm.Get("code") != "the-code" || !strings.HasPrefix(r.PostForm.Get("client_secret"), "secret-") ||
				!strings.HasPrefix(r.PostForm.Get("redirect_uri"), "https://portal.example/auth/") {
				t.Errorf("token request: %v", r.PostForm)
			}
			body = `{"access_token":"tok"}`
		case "openidconnect.googleapis.com/v1/userinfo":
			body = googleUser
		case "api.github.com/user/emails":
			body = githubMails
		default:
			t.Errorf("unexpected request to %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	signIn := func(p oauthProvider) (location, email string) {
		w := httptest.NewRecorder()
		startOAuth(p)(w, httptest.NewRequest("GET", "https://portal.example/auth/"+p.name, nil))
		to, _ := url.Parse(w.Header().Get("Location"))
		r := httptest.NewRequest("GET", "https://portal.example/auth/"+p.name+"/callback?code=the-code&state="+url.QueryEscape(to.Query().Get("state")), nil)
		for _, c := range w.Result().Cookies() {
			r.AddCookie(c)
		}
		w = httptest.NewRecorder()
		callbackOAuth(p)(w, r)
		for _, c := range w.Result().Cookies() {
			if c.Name == sessionCookie && c.Value != "" {
				if u, err := sessionUser(c.Value); err == nil {
					email = u.Email
				}
			}
		}
		return w.Header().Get("Location"), email
	}
	if to, mail := signIn(googleProvider()); to != "/signup" || mail != "ann@corp.example" {
		t.Errorf("google: %s %s", to, mail)
	}
	if to, mail := signIn(githubProvider()); to != "/signup" || mail != "bob@corp.example" {
		t.Errorf("github: %s %s", to, mail)
	}
	googleUser = `{"email":"boss@corp.example","email_verified":false}`
	if to, mail := signIn(googleProvider()); !strings.Contains(to, "oauth_error") || mail != "" {
		t.Errorf("an unverified address was accepted: %s %s", to, mail)
	}

	// Public addresses get no new account, whoever vouches for them.
	googleUser = `{"email":"Someone@Gmail.com","email_verified":true}`
	if to, mail := signIn(googleProvider()); !strings.Contains(to, "company+email") || mail != "" {
		t.Errorf("a new account for a Gmail address: %s %s", to, mail)
	}
	githubMails = `[{"email":"dev@gmail.com","primary":true,"verified":true},{"email":"fake@corp.example","verified":false}]`
	if to, mail := signIn(githubProvider()); !strings.Contains(to, "company+email") || mail != "" {
		t.Errorf("a new account for a private GitHub address: %s %s", to, mail)
	}
	githubMails = `[{"email":"dev@gmail.com","primary":true,"verified":true},{"email":"dev@corp.example","verified":true}]`
	if _, mail := signIn(githubProvider()); mail != "dev@corp.example" {
		t.Errorf("the company address at GitHub was not used: %q", mail)
	}
	// Accounts from before the rule go on as they were.
	for _, m := range []string{"someone@gmail.com", "dev@gmail.com"} {
		if _, err := pdb.Exec(`INSERT INTO users (email, pass_hash, org_name, license_token, created, email_verified) VALUES (?, 'x', 'Old', 'k', '2026-09-29T00:00:00Z', 1)`, m); err != nil {
			t.Fatal(err)
		}
	}
	if to, mail := signIn(googleProvider()); to != "/signup" || mail != "someone@gmail.com" {
		t.Errorf("an old Gmail account at Google: %s %s", to, mail)
	}
	if to, mail := signIn(githubProvider()); to != "/signup" || mail != "dev@gmail.com" {
		t.Errorf("an old Gmail account at GitHub: %s %s", to, mail)
	}
}
