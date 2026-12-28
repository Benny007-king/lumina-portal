package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

/*
   ======================================================================
   WHO GETS A LICENSE
   ----------------------------------------------------------------------
   As long as no live Stripe key is set, every account has a full license,
   as before. The first start with a live key (sk_live_… or rk_live_…) is
   remembered in meta "paid_since":
     free   accounts from before that moment: nothing changes for them, ever
     trial  newer accounts, for trialDays from their registration
     paid   a subscription that runs
     ended  the trial or the subscription is over: no key, no downloads
   Whatever the rule, an account whose address waits to be confirmed is
   "unverified" and gets neither (verify.go).
   A trial key carries the last day of the trial. A paid key is good for a
   year, so that engines without internet keep working; when the subscription
   ends it goes on the list of revoked keys, and comes off it when the
   customer subscribes again.
   ======================================================================
*/

const (
	trialDays     = 14
	metaPaidSince = "paid_since"
)

type accessState struct {
	State    string `json:"state"`
	Until    string `json:"until,omitempty"` // trial: its last moment
	DaysLeft int    `json:"daysLeft,omitempty"`
	until    time.Time
}

// ok names the states that get something, so that an unknown one gets nothing.
func (a accessState) ok() bool { return a.State == "free" || a.State == "trial" || a.State == "paid" }

func liveBilling() bool {
	k := os.Getenv("STRIPE_SECRET_KEY")
	return billingOn() && (strings.HasPrefix(k, "sk_live_") || strings.HasPrefix(k, "rk_live_"))
}

// paidSince is when licenses began to need a payment; ok is false while they do not.
func paidSince() (since time.Time, ok bool, err error) {
	if !liveBilling() {
		return since, false, nil
	}
	var s string
	err = pdb.QueryRow(rb(`SELECT value FROM meta WHERE key = ?`), metaPaidSince).Scan(&s)
	if err == sql.ErrNoRows {
		return since, false, nil
	}
	if err == nil {
		since, err = time.Parse(time.RFC3339, s)
	}
	return since, err == nil, err
}

// startPaidLicenses remembers the first start with a live Stripe key.
func startPaidLicenses() error {
	if !liveBilling() {
		return nil
	}
	res, err := pdb.Exec(rb(`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO NOTHING`), metaPaidSince, time.Now().Format(time.RFC3339))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("payments are live: accounts from now on get a trial of %d days; existing accounts keep their license", trialDays)
	}
	return nil
}

func accessOf(email string) (accessState, error) {
	if open, err := isUnverified(email); err != nil {
		return accessState{}, err
	} else if open {
		return accessState{State: "unverified"}, nil
	}
	since, on, err := paidSince()
	if err != nil || !on {
		return accessState{State: "free"}, err
	}
	var s string
	if err = pdb.QueryRow(rb(`SELECT created FROM users WHERE email = ?`), email).Scan(&s); err != nil {
		return accessState{}, err
	}
	created, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return accessState{}, err
	}
	if !created.After(since) {
		return accessState{State: "free"}, nil
	}
	b, err := billingOf(email)
	if err != nil {
		return accessState{}, err
	}
	switch b.Status {
	case "", "incomplete", "incomplete_expired": // never paid
	default:
		if b.Paying {
			return accessState{State: "paid"}, nil
		}
		return accessState{State: "ended"}, nil
	}
	end := created.AddDate(0, 0, trialDays)
	left := time.Until(end)
	if left <= 0 {
		return accessState{State: "ended"}, nil
	}
	return accessState{State: "trial", Until: end.Format(time.RFC3339), DaysLeft: int(left.Hours()/24) + 1, until: end}, nil
}

// newAccountLicense is the key of an account that is being created now.
func newAccountLicense(org, email string, now time.Time) (string, error) {
	_, on, err := paidSince()
	if err != nil {
		return "", err
	}
	if on {
		return mintUntil(org, email, "trial", now.AddDate(0, 0, trialDays))
	}
	return mintLicense(org, email, "pro")
}

var licenseMu sync.Mutex // one change of a key at a time

// refreshLicense brings the key of an account in line with what it may have, and
// replaces one that expires soon. The replaced key is not revoked: engines keep
// working with it until it expires, or fetch the new one themselves.
func refreshLicense(u *User) (accessState, error) {
	licenseMu.Lock()
	defer licenseMu.Unlock()
	a, err := accessOf(u.Email)
	if err != nil {
		return a, err
	}
	p := licenseOf(u.LicenseToken)
	switch a.State {
	case "unverified":
		return a, nil // it was never shown its key
	case "trial":
		return a, nil // its key ends with the trial
	case "ended":
		if p != nil && p.Plan != "trial" {
			_, err = pdb.Exec(rb(`INSERT INTO revoked_jti (jti, revoked) VALUES (?, ?) ON CONFLICT(jti) DO NOTHING`), p.JTI, time.Now().Format(time.RFC3339))
		}
		return a, err
	}
	// The key an account holds is only ever on the list because its subscription had ended:
	// "Revoke & Reissue" always leaves the account with another key.
	if p != nil {
		if _, err = pdb.Exec(rb(`DELETE FROM revoked_jti WHERE jti = ?`), p.JTI); err != nil {
			return a, err
		}
		if p.Plan != "trial" && time.Until(time.Unix(p.Exp, 0)) > renewBefore {
			return a, nil
		}
	}
	tok, err := mintLicense(u.OrgName, u.Email, "pro")
	if err != nil {
		return a, err
	}
	// Only over the key we looked at: during a deploy two servers run at once.
	res, err := pdb.Exec(rb(`UPDATE users SET license_token = ? WHERE email = ? AND license_token = ?`), tok, u.Email, u.LicenseToken)
	if err != nil {
		return a, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		u.LicenseToken = tok
		return a, nil
	}
	return a, pdb.QueryRow(rb(`SELECT license_token FROM users WHERE email = ?`), u.Email).Scan(&u.LicenseToken)
}

func userByEmail(email string) (*User, error) {
	u := &User{Email: strings.ToLower(strings.TrimSpace(email))}
	return u, pdb.QueryRow(rb(`SELECT org_name, license_token FROM users WHERE email = ?`), u.Email).Scan(&u.OrgName, &u.LicenseToken)
}

// refreshHandler gives an engine the current key of its account, so that nobody has to
// paste a new one after paying or once a year. It must present a key of that account that
// was not revoked and did not expire long ago. A key from before the last "Revoke &
// Reissue" gets nothing: that button exists to shut out whoever holds an old key.
func refreshHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "use POST"})
		return
	}
	p, err := verifyCustomerLicenseAt(r.Header.Get("X-License-Key"), time.Now().Add(-renewBefore))
	if err != nil {
		writeJSON(w, 403, map[string]string{"error": err.Error()})
		return
	}
	u, err := userByEmail(p.Email)
	var from int64
	if err == nil {
		err = pdb.QueryRow(rb(`SELECT keys_from FROM users WHERE email = ?`), u.Email).Scan(&from)
	}
	if err == sql.ErrNoRows || (err == nil && p.Issued < from) {
		writeJSON(w, 403, map[string]string{"error": "this key was replaced"})
		return
	}
	var a accessState
	if err == nil {
		a, err = refreshLicense(u)
	}
	if err != nil {
		log.Printf("license refresh failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "please try again later"})
		return
	}
	if !a.ok() {
		writeJSON(w, 403, map[string]string{"error": "the trial or the subscription has ended"})
		return
	}
	writeJSON(w, 200, map[string]string{"licenseKey": u.LicenseToken})
}

// ---- Forgotten passwords ----

const resetValid = time.Hour

var resets = newLimiter(time.Hour)

const (
	maxResetsPerIP    = 10
	maxResetsPerEmail = 3
)

func resetHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:]) // the database never holds a link that works
}

// forgotHandler sends a link by email. The answer is the same whether the account exists or not.
func forgotHandler(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email string }
	if !readJSON(w, r, &req) {
		return
	}
	if !mailOn() {
		writeJSON(w, 503, map[string]string{"error": "this server cannot send email"})
		return
	}
	email, ip := strings.ToLower(strings.TrimSpace(req.Email)), clientIP(r)
	if resets.over(ip, maxResetsPerIP) || resets.over("mail:"+email, maxResetsPerEmail) {
		writeJSON(w, 429, map[string]string{"error": "too many requests; try again in an hour"})
		return
	}
	resets.add(ip)
	resets.add("mail:" + email)
	go func() { // in the background, so that the time it takes tells nothing either
		if err := sendReset(email); err != nil {
			log.Printf("password reset mail failed: %v", err)
		}
	}()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func sendReset(email string) error {
	if _, err := userByEmail(email); err == sql.ErrNoRows {
		return nil
	} else if err != nil {
		return err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	if _, err := pdb.Exec(rb(`INSERT INTO password_resets (token_hash, email, created) VALUES (?, ?, ?)`), resetHash(token), email, time.Now().Unix()); err != nil {
		return err
	}
	// After the "#", so the token reaches neither the logs of a server nor another site.
	return sendMail(email, "Reset your Lumina NetOS password",
		"Someone asked to reset the password of your Lumina NetOS account.\n\n"+
			"To choose a new password, open this link within an hour:\n"+portalBaseURL()+"/signup#reset="+token+"\n\n"+
			"If it was not you, ignore this message. Your password stays as it is.\n")
}

func sweepResets() {
	_, _ = pdb.Exec(rb(`DELETE FROM password_resets WHERE created < ?`), time.Now().Add(-resetValid).Unix())
}

// resetPassword sets a new password for whoever opened the link. All sessions end.
func resetPassword(token, password string) (*User, error) {
	if len(password) < 8 {
		return nil, userError("password must be at least 8 characters")
	}
	ph, err := hashPassword(password)
	if err != nil {
		return nil, err
	}
	tx, err := pdb.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var email string
	// Deleting it is what claims it: a link works once.
	err = tx.QueryRow(rb(`DELETE FROM password_resets WHERE token_hash = ? AND created > ? RETURNING email`), resetHash(token), time.Now().Add(-resetValid).Unix()).Scan(&email)
	if err == sql.ErrNoRows {
		return nil, userError("this link was already used or is older than an hour; ask for a new one")
	} else if err != nil {
		return nil, err
	}
	// The link proves who owns the address, like a sign-in with Google does.
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE users SET pass_hash = ?, email_verified = 1 WHERE email = ?`, []any{ph, email}},
		{`DELETE FROM sessions WHERE email = ?`, []any{email}},
		{`DELETE FROM password_resets WHERE email = ?`, []any{email}},
	} {
		if _, err = tx.Exec(rb(q.sql), q.args...); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return userByEmail(email)
}

func resetHandler(w http.ResponseWriter, r *http.Request) {
	var req struct{ Token, Password string }
	if !readJSON(w, r, &req) {
		return
	}
	ip := clientIP(r)
	if loginFailures.over(ip, maxFailuresPerIP) {
		writeJSON(w, 429, map[string]string{"error": "too many attempts; try again in 15 minutes"})
		return
	}
	u, err := resetPassword(req.Token, req.Password)
	var bad userError
	if errors.As(err, &bad) {
		loginFailures.add(ip)
		writeJSON(w, 400, map[string]string{"error": bad.Error()})
		return
	}
	if err != nil {
		log.Printf("password reset failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "the password could not be changed; please try again"})
		return
	}
	loginFailures.forget("mail:" + u.Email)
	log.Printf("password reset for %q", u.Email)
	if err := setSession(w, r, u.Email); err != nil {
		writeJSON(w, 500, map[string]string{"error": "the password was changed; please sign in"})
		return
	}
	writeJSON(w, 200, accountJSON(u))
}
