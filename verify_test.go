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

// fakeMail answers like Resend and returns the texts it was sent; fail makes it refuse.
func fakeMail(t *testing.T) (mails *[]string, fail *bool) {
	t.Helper()
	mails, fail = &[]string{}, new(bool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if *fail {
			w.WriteHeader(403)
			return
		}
		var m struct{ Text string }
		json.NewDecoder(r.Body).Decode(&m)
		*mails = append(*mails, m.Text)
		fmt.Fprint(w, `{"id":"1"}`)
	}))
	old := resendAPI
	resendAPI = srv.URL
	verifies = newLimiter(time.Hour)
	t.Cleanup(func() { srv.Close(); resendAPI = old; verifies = newLimiter(time.Hour) })
	t.Setenv("RESEND_API_KEY", "re_x")
	t.Setenv("MAIL_FROM", "Lumina <no-reply@corp.example>")
	t.Setenv("PORTAL_BASE_URL", "https://portal.example")
	return mails, fail
}

type account struct {
	Email, LicenseKey, Error string
	MailFailed               bool
	Access                   accessState
	session                  string
}

func call(t *testing.T, h http.HandlerFunc, path, session, body string) (int, account) {
	t.Helper()
	w := post(h, path, body, "Cookie", sessionCookie+"="+session)
	var a account
	json.Unmarshal(w.Body.Bytes(), &a)
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			a.session = c.Value
		}
	}
	return w.Code, a
}

func TestAddressMustBeConfirmed(t *testing.T) {
	testStore(t)
	// Made before the portal could send mail: never asked.
	if _, err := createUser("old@corp.example", "long-password", "Corp"); err != nil {
		t.Fatal(err)
	}
	mails, fail := fakeMail(t)
	if code, a := call(t, loginHandler, "/api/login", "", `{"email":"old@corp.example","password":"long-password"}`); code != 200 || a.LicenseKey == "" {
		t.Fatalf("an account from before: %d %+v", code, a)
	}

	reg := func(mail string) account {
		t.Helper()
		code, a := call(t, registerHandler, "/api/register", "", `{"email":"`+mail+`","password":"long-password","org":"Corp"}`)
		if code != 200 || a.LicenseKey != "" || a.Access.State != "unverified" || a.session == "" {
			t.Fatalf("register: %d %+v", code, a)
		}
		return a
	}
	link := func() string {
		t.Helper()
		m := regexp.MustCompile(`https://portal\.example/signup#verify=([\w-]{43})\n`).FindStringSubmatch((*mails)[len(*mails)-1])
		if m == nil {
			t.Fatalf("no link in %q", *mails)
		}
		return m[1]
	}
	confirm := func(session, token string) (int, account) {
		return call(t, verifyHandler, "/api/verify", session, `{"token":"`+token+`"}`)
	}

	ann := reg("ann@corp.example")
	first := link()
	var stored int
	if pdb.QueryRow(rb(`SELECT COUNT(*) FROM email_checks WHERE token_hash = ?`), first).Scan(&stored); stored != 0 {
		t.Error("the database holds a link that works")
	}
	// Nothing gets out before: no key, no file, no new key, no payment, no refresh.
	if to := download(t, "ann@corp.example"); to != "/signup" {
		t.Errorf("download: %q", to)
	}
	if code, a := call(t, revokeKeyHandler, "/api/revoke-key", ann.session, `{}`); code != 403 || a.LicenseKey != "" {
		t.Errorf("reissue: %d %+v", code, a)
	}
	if _, a := call(t, loginHandler, "/api/login", "", `{"email":"ann@corp.example","password":"long-password"}`); a.LicenseKey != "" {
		t.Error("signing in again gives the key")
	}
	u, _ := userByEmail("ann@corp.example")
	if w := refresh(u.LicenseToken); w.Code != 403 {
		t.Errorf("refresh: %d", w.Code)
	}
	livePayments(t)
	if code, _ := call(t, checkoutHandler, "/api/billing/checkout", ann.session, `{}`); code != 403 {
		t.Errorf("payment page: %d", code)
	}
	t.Setenv("STRIPE_SECRET_KEY", "")

	// The link needs the right account: a stranger who registered the address of someone
	// else gains nothing from the click of that person, or from a link of their own.
	bob := reg("bob@corp.example")
	bobs := link()
	for name, c := range map[string]struct{ session, token string }{
		"signed out": {"", first}, "another account": {bob.session, first}, "invented": {ann.session, "nope"}, "empty": {ann.session, ""}, "a stranger's own link": {ann.session, bobs},
	} {
		if code, a := confirm(c.session, c.token); code == 200 || a.LicenseKey != "" {
			t.Errorf("%s: %d %+v", name, code, a)
		}
	}
	if w := post(resetHandler, "/api/password/reset", `{"token":"`+first+`","password":"another-password"}`); w.Code != 400 {
		t.Errorf("the link changes a password: %d", w.Code)
	}
	loginFailures = newLimiter(15 * time.Minute)
	if code, a := confirm(ann.session, first); code != 200 || a.LicenseKey == "" {
		t.Fatalf("confirm: %d %+v", code, a)
	}
	if code, a := confirm(ann.session, first); code != 200 || a.LicenseKey == "" {
		t.Errorf("opened twice: %d %+v", code, a)
	}

	// An old link, a mail that cannot be sent, and the limit.
	pdb.Exec(rb(`UPDATE email_checks SET created = ?`), time.Now().Add(-25*time.Hour).Unix())
	if code, a := confirm(bob.session, bobs); code != 400 || !strings.Contains(a.Error, "24 hours") {
		t.Errorf("after a day: %d %+v", code, a)
	}
	*fail = true
	if code, _ := call(t, verifySendHandler, "/api/verify/send", bob.session, `{}`); code != 502 {
		t.Errorf("mail service down: %d", code)
	}
	if a := reg("cat@corp.example"); !a.MailFailed {
		t.Error("nobody is told that the mail was not sent")
	}
	*fail = false
	if code, _ := call(t, verifySendHandler, "/api/verify/send", bob.session, `{}`); code != 200 {
		t.Errorf("send again: %d", code)
	}
	if code, a := confirm(bob.session, link()); code != 200 || a.LicenseKey == "" {
		t.Errorf("the new link: %d %+v", code, a)
	}
	dan := reg("dan@corp.example")
	last := 0
	for range maxVerifyPerEmail {
		last, _ = call(t, verifySendHandler, "/api/verify/send", dan.session, `{}`)
	}
	if last != 429 {
		t.Errorf("without a limit: %d", last)
	}
	if code, _ := call(t, verifySendHandler, "/api/verify/send", "", `{}`); code != 401 {
		t.Errorf("signed out: %d", code)
	}

	// Google, GitHub and a reset by mail prove the address too, and lock the stranger out.
	if _, tookOver, err := findOrCreateOAuthUser("dan@corp.example", ""); err != nil || !tookOver {
		t.Fatal(tookOver, err)
	}
	if a, _ := accessOf("dan@corp.example"); !a.ok() {
		t.Errorf("after Google: %+v", a)
	}
	if _, err := sessionUser(dan.session); err == nil {
		t.Error("the stranger is still signed in")
	}
	if err := sendReset("cat@corp.example"); err != nil {
		t.Fatal(err)
	}
	reset := regexp.MustCompile(`#reset=([\w-]+)`).FindStringSubmatch((*mails)[len(*mails)-1])[1]
	if code, a := call(t, resetHandler, "/api/password/reset", "", `{"token":"`+reset+`","password":"brand-new-password"}`); code != 200 || a.LicenseKey == "" {
		t.Errorf("after a reset: %d %+v", code, a)
	}
}
