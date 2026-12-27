package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T) {
	t.Helper()
	if err := initStore(filepath.Join(t.TempDir(), "portal.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pdb.Close() })
	loginFailures, signups = newLimiter(15*time.Minute), newLimiter(time.Hour)
}

func post(h http.HandlerFunc, path, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	guard(h).ServeHTTP(w, r)
	return w
}

// Someone registers another person's address first. When the owner signs in with
// an identity provider, the stranger loses the account: password and sessions.
// The license key already in use stays valid.
func TestOAuthTakesOverPreRegisteredAccount(t *testing.T) {
	testStore(t)
	u, err := createUser("owner@corp.example", "attacker-pass", "Corp")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := createSession(u.Email)
	if err != nil {
		t.Fatal(err)
	}
	got, tookOver, err := findOrCreateOAuthUser("Owner@corp.example", "")
	if err != nil || !tookOver || got.LicenseToken != u.LicenseToken || got.OrgName != "Corp" {
		t.Fatalf("take-over: %+v %v %v", got, tookOver, err)
	}
	if _, err := authUser("owner@corp.example", "attacker-pass"); err == nil {
		t.Fatal("the pre-registered password still works")
	}
	if _, err := sessionUser(sess); err == nil {
		t.Fatal("the old session still works")
	}
	if _, err := verifyCustomerLicense(u.LicenseToken); err != nil {
		t.Fatalf("the license in use must stay valid: %v", err)
	}
	// The second sign-in is an ordinary one: it must not end sessions again.
	sess, _ = createSession(u.Email)
	if _, again, err := findOrCreateOAuthUser("owner@corp.example", ""); err != nil || again {
		t.Fatalf("second sign-in: %v %v", again, err)
	}
	if _, err := sessionUser(sess); err != nil {
		t.Fatal("an ordinary sign-in ended the session")
	}
}

func TestLicenseRenewedShortlyBeforeExpiry(t *testing.T) {
	testStore(t)
	u, err := createUser("a@corp.example", "long-password", "Corp")
	if err != nil {
		t.Fatal(err)
	}
	fresh := u.LicenseToken
	if _, err = refreshLicense(u); err != nil || u.LicenseToken != fresh {
		t.Fatal("a key with a year left was replaced")
	}
	old := signForTest(t, LicensePayload{Org: "Corp", Email: u.Email, Plan: "pro", Exp: time.Now().Add(10 * 24 * time.Hour).Unix(), JTI: "old"})
	if _, err := pdb.Exec(`UPDATE users SET license_token = ? WHERE email = ?`, old, u.Email); err != nil {
		t.Fatal(err)
	}
	u.LicenseToken = old
	second := *u // the same page open twice
	refreshLicense(u)
	refreshLicense(&second)
	if u.LicenseToken == old || second.LicenseToken != u.LicenseToken {
		t.Fatal("not renewed, or two different keys handed out")
	}
	if _, err := verifyCustomerLicense(old); err != nil {
		t.Fatalf("the old key must keep working until it expires: %v", err)
	}
}

func TestLoginGuessingIsLimited(t *testing.T) {
	testStore(t)
	if _, err := createUser("a@corp.example", "long-password", "Corp"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxFailuresPerIP; i++ {
		loginFailures.add("192.0.2.1") // httptest's client address
	}
	good := `{"email":"a@corp.example","password":"long-password"}`
	if w := post(loginHandler, "/api/login", good); w.Code != http.StatusTooManyRequests {
		t.Fatalf("got %d, want 429", w.Code)
	}
	loginFailures.forget("192.0.2.1")
	if w := post(loginHandler, "/api/login", `{"email":"a@corp.example","password":"wrong"}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", w.Code)
	}
	if w := post(loginHandler, "/api/login", good); w.Code != http.StatusOK {
		t.Fatalf("right password: %d %s", w.Code, w.Body)
	}
}

func TestCrossSiteAndMalformedRequestsRefused(t *testing.T) {
	testStore(t)
	good := `{"email":"x@corp.example","password":"long-password","org":"Corp"}`
	for name, c := range map[string]struct {
		body string
		hdr  []string
		want int
	}{
		"another site":     {good, []string{"Sec-Fetch-Site", "cross-site"}, http.StatusForbidden},
		"form content":     {good, []string{"Content-Type", "text/plain"}, http.StatusUnsupportedMediaType},
		"script in email":  {`{"email":"<img/src=x>@corp.example","password":"long-password","org":"Corp"}`, nil, http.StatusBadRequest},
		"not an email":     {`{"email":"corp","password":"long-password","org":"Corp"}`, nil, http.StatusBadRequest},
		"oversized":        {`{"email":"` + strings.Repeat("a", 70<<10) + `"}`, nil, http.StatusBadRequest},
		"the real sign-up": {good, []string{"Sec-Fetch-Site", "same-origin"}, http.StatusOK},
	} {
		w := post(registerHandler, "/api/register", c.body, c.hdr...)
		if w.Code != c.want {
			t.Errorf("%s: got %d, want %d (%s)", name, w.Code, c.want, w.Body)
		}
		if w.Header().Get("Access-Control-Allow-Origin") != "" || w.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("%s: wrong headers %v", name, w.Header())
		}
	}
}

// Values from the address bar or an account must never be placed as HTML.
func TestPagesDoNotInsertUserTextAsHTML(t *testing.T) {
	for _, bad := range []string{"'+t+'", "+u.email+"} {
		if strings.Contains(portalHTML, bad) || strings.Contains(authNavScript, bad) {
			t.Errorf("page builds HTML from user text: %s", bad)
		}
	}
}
