package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func livePayments(t *testing.T) {
	t.Helper()
	t.Setenv("STRIPE_SECRET_KEY", "sk_live_x")
	t.Setenv("STRIPE_PRICE_ID", "price_1")
	t.Setenv("STRIPE_WEBHOOK_SECRET", "whsec_x")
	if err := startPaidLicenses(); err != nil {
		t.Fatal(err)
	}
}

// moveTo changes when an account was created.
func moveTo(t *testing.T, email string, created time.Time) {
	t.Helper()
	if _, err := pdb.Exec(rb(`UPDATE users SET created = ? WHERE email = ?`), created.Format(time.RFC3339), email); err != nil {
		t.Fatal(err)
	}
}

func subscription(t *testing.T, email, status string) {
	t.Helper()
	pdb.Exec(rb(`DELETE FROM payments WHERE email = ?`), email)
	if _, err := pdb.Exec(rb(`INSERT INTO payments (email, plan, status, created, updated) VALUES (?, 'pro', ?, '2026-12-27', '2026-12-27')`), email, status); err != nil {
		t.Fatal(err)
	}
}

func refresh(key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/license/refresh", nil)
	r.Header.Set("X-License-Key", key)
	w := httptest.NewRecorder()
	refreshHandler(w, r)
	return w
}

func download(t *testing.T, email string) string {
	t.Helper()
	tok, err := createSession(email)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/download/offline", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	w := httptest.NewRecorder()
	t.Setenv("GITHUB_RELEASES_TOKEN", "")
	downloadHandler(w, r)
	return w.Header().Get("Location")
}

func TestLicenseNeedsPaymentOnlyWithLiveKeys(t *testing.T) {
	testStore(t)
	t.Setenv("STRIPE_SECRET_KEY", "sk_test_x")
	t.Setenv("STRIPE_PRICE_ID", "price_1")
	t.Setenv("STRIPE_WEBHOOK_SECRET", "whsec_x")
	if err := startPaidLicenses(); err != nil {
		t.Fatal(err)
	}
	old, err := createUser("old@corp.example", "long-password", "Corp")
	if err != nil {
		t.Fatal(err)
	}
	if p := licenseOf(old.LicenseToken); p.Plan != "pro" || time.Until(time.Unix(p.Exp, 0)) < 360*24*time.Hour {
		t.Fatalf("with test keys everything stays as it was: %+v", p)
	}
	moveTo(t, old.Email, time.Now().Add(-time.Hour))

	livePayments(t)
	var first string
	pdb.QueryRow(rb(`SELECT value FROM meta WHERE key = ?`), metaPaidSince).Scan(&first)
	pdb.Exec(rb(`UPDATE meta SET value = ? WHERE key = ?`), time.Now().Add(-30*time.Minute).Format(time.RFC3339), metaPaidSince)
	if startPaidLicenses(); first == "" {
		t.Fatal("the start of the paid licenses was not remembered")
	}
	if since, on, err := paidSince(); err != nil || !on || time.Since(since) < 29*time.Minute {
		t.Fatalf("a restart moved the date: %v %v %v", since, on, err)
	}

	// An account from before: free, also after a subscription ended.
	subscription(t, old.Email, "canceled")
	if a, err := refreshLicense(old); err != nil || a.State != "free" {
		t.Fatalf("existing customer: %+v %v", a, err)
	}
	if _, err := verifyCustomerLicense(old.LicenseToken); err != nil {
		t.Fatalf("the key of an existing customer: %v", err)
	}

	// A new account: a trial whose key ends with it.
	u, err := createUser("new@corp.example", "long-password", "New")
	if err != nil {
		t.Fatal(err)
	}
	trial := u.LicenseToken
	if p := licenseOf(trial); p.Plan != "trial" || time.Until(time.Unix(p.Exp, 0)) > trialDays*24*time.Hour {
		t.Fatalf("trial key: %+v", p)
	}
	if a, err := refreshLicense(u); err != nil || a.State != "trial" || a.DaysLeft != trialDays || u.LicenseToken != trial {
		t.Fatalf("trial: %+v %v", a, err)
	}
	if loc := download(t, u.Email); loc == "/signup" {
		t.Fatal("no download during the trial")
	}
	// The button for a new key must not make the trial longer.
	reissued, err := revokeAndReissue(u.Email)
	if err != nil {
		t.Fatal(err)
	}
	if p := licenseOf(reissued); p.Plan != "trial" || p.Exp > licenseOf(trial).Exp+1 {
		t.Fatalf("a new key made the trial longer: %+v", p)
	}
	if w := refresh(trial); w.Code != 403 {
		t.Fatalf("a revoked key got a new one: %d %s", w.Code, w.Body)
	}

	// The trial is over.
	moveTo(t, u.Email, time.Now().Add(-time.Minute))
	pdb.Exec(rb(`UPDATE meta SET value = ? WHERE key = ?`), time.Now().AddDate(0, 0, -30).Format(time.RFC3339), metaPaidSince)
	moveTo(t, u.Email, time.Now().AddDate(0, 0, -trialDays).Add(-time.Hour))
	u, _ = userByEmail(u.Email)
	if j := accountJSON(u); j["licenseKey"] != "" || j["access"].(accessState).State != "ended" {
		t.Fatalf("after the trial: %v", j)
	}
	if loc := download(t, u.Email); loc != "/signup" {
		t.Fatalf("download after the trial: %q", loc)
	}
	if _, err := revokeAndReissue(u.Email); err == nil {
		t.Fatal("a new key after the trial")
	}
	if w := refresh(u.LicenseToken); w.Code != 403 {
		t.Fatalf("refresh after the trial: %d", w.Code)
	}

	// Paying: a year, and an engine with the trial key fetches it itself.
	subscription(t, u.Email, "active")
	w := refresh(reissued)
	var got struct{ LicenseKey string }
	json.Unmarshal(w.Body.Bytes(), &got)
	if p := licenseOf(got.LicenseKey); w.Code != 200 || p == nil || p.Plan != "pro" || time.Until(time.Unix(p.Exp, 0)) < 360*24*time.Hour {
		t.Fatalf("after paying: %d %+v", w.Code, p)
	}
	if again := refresh(reissued); !strings.Contains(again.Body.String(), got.LicenseKey) {
		t.Fatal("two engines of one customer got different keys")
	}

	// The subscription ends, and starts again: the same key stops and works again.
	subscription(t, u.Email, "canceled")
	u, _ = userByEmail(u.Email)
	if a, err := refreshLicense(u); err != nil || a.State != "ended" {
		t.Fatalf("ended: %+v %v", a, err)
	}
	if _, err := verifyCustomerLicense(got.LicenseKey); err == nil {
		t.Fatal("the key works after the subscription ended")
	}
	subscription(t, u.Email, "past_due")
	if a, err := refreshLicense(u); err != nil || a.State != "paid" || u.LicenseToken != got.LicenseKey {
		t.Fatalf("back: %+v %v", a, err)
	}
	if _, err := verifyCustomerLicense(got.LicenseKey); err != nil {
		t.Fatalf("the key after paying again: %v", err)
	}
	if _, err := verifyCustomerLicense(trial); err == nil {
		t.Fatal("a key that the customer revoked came back")
	}
}

func TestRefreshOfOldKeys(t *testing.T) {
	testStore(t)
	u, err := createUser("a@corp.example", "long-password", "Corp")
	if err != nil {
		t.Fatal(err)
	}
	key := func(issued, exp time.Time) string {
		return signForTest(t, LicensePayload{Org: "Corp", Email: u.Email, Plan: "pro", Issued: issued.Unix(), Exp: exp.Unix(), JTI: fmt.Sprint(exp.Unix())})
	}
	now := time.Now()
	if w := refresh(key(now.AddDate(-1, 0, 0), now.AddDate(0, 0, -20))); w.Code != 200 || !strings.Contains(w.Body.String(), u.LicenseToken) {
		t.Fatalf("expired 20 days ago: %d %s", w.Code, w.Body)
	}
	if w := refresh(key(now.AddDate(-1, 0, 0), now.AddDate(0, 0, -31))); w.Code != 403 {
		t.Fatalf("expired 31 days ago: %d", w.Code)
	}
	if w := refresh("not-a-key"); w.Code != 403 {
		t.Fatalf("no key: %d", w.Code)
	}
	// After "Revoke & Reissue" no older key gets the new one, not even one that is not on the list.
	stolen := key(now.AddDate(0, -1, 0), now.AddDate(0, 0, 5))
	if w := refresh(stolen); w.Code != 200 {
		t.Fatalf("before: %d", w.Code)
	}
	if _, err := revokeAndReissue(u.Email); err != nil {
		t.Fatal(err)
	}
	if w := refresh(stolen); w.Code != 403 {
		t.Fatalf("an old key got the new one: %d", w.Code)
	}
}

func TestPasswordReset(t *testing.T) {
	testStore(t)
	if _, err := createUser("a@corp.example", "long-password", "Corp"); err != nil {
		t.Fatal(err)
	}
	if w := post(forgotHandler, "/api/password/forgot", `{"email":"a@corp.example"}`); w.Code != 503 {
		t.Fatalf("without a mail service: %d", w.Code)
	}
	mails := make(chan string, 9)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			From, Subject, Text string
			To                  []string
		}
		json.NewDecoder(r.Body).Decode(&m)
		if r.Header.Get("Authorization") != "Bearer re_x" || r.Header.Get("User-Agent") == "" || m.From != "Lumina <no-reply@corp.example>" || len(m.To) != 1 || m.To[0] != "a@corp.example" {
			t.Errorf("mail: %v %+v", r.Header, m)
		}
		mails <- m.Text
		fmt.Fprint(w, `{"id":"1"}`)
	}))
	defer srv.Close()
	old := resendAPI
	resendAPI = srv.URL
	t.Cleanup(func() { resendAPI = old })
	t.Setenv("RESEND_API_KEY", "re_x")
	t.Setenv("MAIL_FROM", "Lumina <no-reply@corp.example>")
	t.Setenv("PORTAL_BASE_URL", "https://portal.example")
	t.Cleanup(func() { resets = newLimiter(time.Hour) })

	link := regexp.MustCompile(`https://portal\.example/signup#reset=([\w-]{43})\n`)
	ask := func() string {
		t.Helper()
		if w := post(forgotHandler, "/api/password/forgot", `{"email":" A@corp.example "}`); w.Code != 200 {
			t.Fatalf("forgot: %d %s", w.Code, w.Body)
		}
		select {
		case m := <-mails:
			if f := link.FindStringSubmatch(m); f != nil {
				return f[1]
			}
			t.Fatalf("no link in %q", m)
		case <-time.After(5 * time.Second):
			t.Fatal("no mail")
		}
		return ""
	}
	reset := func(token, password string) *httptest.ResponseRecorder {
		return post(resetHandler, "/api/password/reset", fmt.Sprintf(`{"token":%q,"password":%q}`, token, password))
	}

	first, second := ask(), ask()
	// An address without an account: the same answer, and no mail.
	known := post(forgotHandler, "/api/password/forgot", `{"email":"nobody@corp.example"}`)
	if known.Code != 200 || known.Body.String() != "{\"ok\":true}\n" {
		t.Fatalf("unknown address: %d %q", known.Code, known.Body)
	}
	var stored int
	pdb.QueryRow(rb(`SELECT COUNT(*) FROM password_resets WHERE token_hash = ?`), first).Scan(&stored)
	if stored != 0 {
		t.Fatal("the link itself is in the database")
	}
	sess, _ := createSession("a@corp.example")
	if w := reset(first, "short"); w.Code != 400 {
		t.Fatalf("short password: %d", w.Code)
	}
	w := reset(first, "a-brand-new-password")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "licenseKey") || w.Header().Get("Set-Cookie") == "" {
		t.Fatalf("reset: %d %s", w.Code, w.Body)
	}
	if _, err := sessionUser(sess); err == nil {
		t.Fatal("the old session still works")
	}
	for name, tok := range map[string]string{"used": first, "older": second, "empty": "", "wrong": "x"} {
		if w := reset(tok, "another-password"); w.Code != 400 {
			t.Errorf("%s link: %d", name, w.Code)
		}
	}
	if w := post(loginHandler, "/api/login", `{"email":"a@corp.example","password":"long-password"}`); w.Code != 401 {
		t.Errorf("old password: %d", w.Code)
	}
	if w := post(loginHandler, "/api/login", `{"email":"a@corp.example","password":"a-brand-new-password"}`); w.Code != 200 {
		t.Errorf("new password: %d", w.Code)
	}
	late := ask()
	pdb.Exec(rb(`UPDATE password_resets SET created = ?`), time.Now().Add(-61*time.Minute).Unix())
	if w := reset(late, "another-password"); w.Code != 400 {
		t.Errorf("after an hour: %d", w.Code)
	}
	if w := post(forgotHandler, "/api/password/forgot", `{"email":"a@corp.example"}`); w.Code != 429 {
		t.Errorf("fourth request in an hour: %d", w.Code)
	}
	if len(mails) != 0 {
		t.Error("a mail that nobody should get")
	}
}
