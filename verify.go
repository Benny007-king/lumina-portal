package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"
)

/*
   ======================================================================
   CONFIRMING AN EMAIL ADDRESS
   ----------------------------------------------------------------------
   Active when the portal can send mail (mail.go). An account made with a
   password from then on gets nothing (access state "unverified") until its
   owner opens the link in the mail. The link works only for somebody who is
   signed in to that account: if a stranger registered your address, your
   click must not confirm the stranger's account. A sign-in with Google or
   GitHub and a new password through "Forgot your password?" confirm as well.
   Accounts from before (users.needs_verify = 0) are not asked.
   ======================================================================
*/

const verifyValid = 24 * time.Hour

var verifies = newLimiter(time.Hour)

const (
	maxVerifyPerIP    = 20
	maxVerifyPerEmail = 4
)

func isUnverified(email string) (bool, error) {
	var needs, verified int
	err := pdb.QueryRow(rb(`SELECT needs_verify, email_verified FROM users WHERE email = ?`), email).Scan(&needs, &verified)
	return needs != 0 && verified == 0, err
}

func sendVerification(email string) error {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	if _, err := pdb.Exec(rb(`INSERT INTO email_checks (token_hash, email, created) VALUES (?, ?, ?)`), resetHash(token), email, time.Now().Unix()); err != nil {
		return err
	}
	return sendMail(email, "Confirm your email for Lumina NetOS",
		"Welcome to Lumina NetOS.\n\n"+
			"To confirm your address and get your license key, open this link within 24 hours:\n"+portalBaseURL()+"/signup#verify="+token+"\n\n"+
			"If you did not create this account, ignore this message. Without the link the account gets nothing.\n")
}

func sweepVerifications() {
	_, _ = pdb.Exec(rb(`DELETE FROM email_checks WHERE created < ?`), time.Now().Add(-verifyValid).Unix())
}

// confirmEmail marks the address of a signed-in account as confirmed.
func confirmEmail(email, token string) error {
	if open, err := isUnverified(email); err != nil || !open {
		return err // done already: opening the link twice is no error
	}
	tx, err := pdb.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner string
	err = tx.QueryRow(rb(`SELECT email FROM email_checks WHERE token_hash = ? AND created > ?`), resetHash(token), time.Now().Add(-verifyValid).Unix()).Scan(&owner)
	if err == sql.ErrNoRows {
		return userError("this link is older than 24 hours or was already used; send a new one")
	} else if err != nil {
		return err
	}
	if owner != email {
		return userError("this link belongs to another account; sign in with the address it was sent to")
	}
	if _, err = tx.Exec(rb(`UPDATE users SET email_verified = 1 WHERE email = ?`), email); err != nil {
		return err
	}
	if _, err = tx.Exec(rb(`DELETE FROM email_checks WHERE email = ?`), email); err != nil {
		return err
	}
	return tx.Commit()
}

func verifyHandler(w http.ResponseWriter, r *http.Request) {
	var req struct{ Token string }
	if !readJSON(w, r, &req) {
		return
	}
	u := signedInUser(r)
	if u == nil {
		writeJSON(w, 401, map[string]string{"error": "sign in to confirm your email address"})
		return
	}
	err := confirmEmail(u.Email, req.Token)
	var bad userError
	if errors.As(err, &bad) {
		writeJSON(w, 400, map[string]string{"error": bad.Error()})
		return
	}
	if err != nil {
		log.Printf("confirming an address failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "please try again later"})
		return
	}
	writeJSON(w, 200, accountJSON(u))
}

// verifySendHandler sends the link again. Unlike "forgot password" it may tell when the
// mail could not be sent, because whoever asks is signed in to the account.
func verifySendHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "use POST"})
		return
	}
	u := signedInUser(r)
	if u == nil {
		writeJSON(w, 401, map[string]string{"error": "sign in first"})
		return
	}
	open, err := isUnverified(u.Email)
	if err == nil && open {
		err = mailVerification(clientIP(r), u.Email)
	}
	var bad userError
	if errors.As(err, &bad) {
		writeJSON(w, 429, map[string]string{"error": bad.Error()})
		return
	}
	if err != nil {
		log.Printf("the mail to confirm an address was not sent: %v", err)
		writeJSON(w, 502, map[string]string{"error": "the email could not be sent; please try again later"})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func mailVerification(ip, email string) error {
	if !mailOn() {
		return fmt.Errorf("the mail keys are not set")
	}
	if verifies.over(ip, maxVerifyPerIP) || verifies.over("mail:"+email, maxVerifyPerEmail) {
		return userError("too many emails; try again in an hour")
	}
	verifies.add(ip)
	verifies.add("mail:" + email)
	return sendVerification(email)
}
