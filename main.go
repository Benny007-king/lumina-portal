package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

/*
   ======================================================================
   LUMINA NETOS — LICENSING PORTAL
   ----------------------------------------------------------------------
   A standalone web app the desktop "Upgrade Now" button links to.
   Users register/log in, receive a unique Ed25519-signed license key
   per organization, and paste it into the desktop for the first
   production login (alongside the admin password).
   ======================================================================
*/

// cors opens an endpoint to pages of other sites. Only for the public read-only
// ones (public key, revocation list, releases) — never for accounts.
func cors(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

const sessionCookie = "lumina_session"

// isHTTPS reports whether the browser reached us over HTTPS. PaaS hosts (Render,
// Fly, Cloud Run) terminate TLS at their edge and forward plain HTTP, so r.TLS is
// nil there — honour X-Forwarded-Proto too. Trusting a spoofed header is harmless:
// it can only make a cookie MORE restrictive (Secure).
func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// setSession issues a session for the user and drops an HttpOnly cookie so the
// login persists across visits (Secure when served over TLS). Callers MUST
// check the error: previously a failure here was swallowed and the caller
// still responded 200 with the license key, so the user saw "success" but had
// no session cookie and /api/me immediately 401'd.
func setSession(w http.ResponseWriter, r *http.Request, email string) error {
	tok, err := createSession(email)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: tok, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		MaxAge:   60 * 60 * 24 * 30, // 30 days
	})
	return nil
}

func clearSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		deleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, MaxAge: -1})
}

// meHandler returns the logged-in user (from the cookie) so the page can show the
// signed-in state + license/download without re-entering credentials.
func meHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		writeJSON(w, 401, map[string]string{"error": "not signed in"})
		return
	}
	u, err := sessionUser(c.Value)
	if err != nil {
		writeJSON(w, 401, map[string]string{"error": "session expired"})
		return
	}
	writeJSON(w, 200, accountJSON(u))
}

func logoutHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "use POST"})
		return
	}
	clearSession(w, r)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// revokedHandler serves the denylist of revoked token ids. Engines (hubs) poll
// it and reject any org-sync token whose jti is on the list. The ids are opaque
// random values, not secrets, so the list is public (like a CRL).
func revokedHandler(w http.ResponseWriter, r *http.Request) {
	cors(w)
	if r.Method == http.MethodOptions {
		return
	}
	list, err := revokedJTIs()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "failed to list revocations"})
		return
	}
	writeJSON(w, 200, map[string][]string{"revoked": list})
}

// revokeKeyHandler revokes the signed-in user's CURRENT license key and issues a
// fresh one — so a leaked key can be killed without re-keying the whole org.
func revokeKeyHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "use POST"})
		return
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		writeJSON(w, 401, map[string]string{"error": "not signed in"})
		return
	}
	u, err := sessionUser(c.Value)
	if err != nil {
		writeJSON(w, 401, map[string]string{"error": "session expired"})
		return
	}
	newTok, err := revokeAndReissue(u.Email)
	var bad userError
	if errors.As(err, &bad) {
		writeJSON(w, 403, map[string]string{"error": bad.Error()})
		return
	}
	if err != nil {
		log.Printf("reissue failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "failed to reissue key"})
		return
	}
	log.Printf("revoked + reissued license key for %s", u.Email)
	writeJSON(w, 200, map[string]string{"licenseKey": newTok})
}

func registerHandler(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Password, Org string }
	if !readJSON(w, r, &req) {
		return
	}
	ip := clientIP(r)
	if signups.over(ip, maxSignupsPerIP) {
		writeJSON(w, 429, map[string]string{"error": "too many new accounts from your network; try again in an hour"})
		return
	}
	u, err := createUser(req.Email, req.Password, req.Org)
	var bad userError
	if errors.As(err, &bad) {
		writeJSON(w, 400, map[string]string{"error": bad.Error()})
		return
	}
	if err != nil {
		log.Printf("register failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "the account could not be created; please try again"})
		return
	}
	signups.add(ip)
	log.Printf("registered org=%q email=%q", u.OrgName, u.Email)
	if err := setSession(w, r, u.Email); err != nil {
		log.Printf("session creation failed after register email=%q: %v", u.Email, err)
		writeJSON(w, 500, map[string]string{"error": "account created but sign-in failed; please try logging in"})
		return
	}
	account := accountJSON(u)
	if open, err := isUnverified(u.Email); err == nil && open {
		if err = mailVerification(ip, u.Email); err != nil {
			log.Printf("the mail to confirm an address was not sent: %v", err)
			account["mailFailed"] = true
		}
	}
	writeJSON(w, 200, account)
}

func loginHandler(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Password string }
	if !readJSON(w, r, &req) {
		return
	}
	ipKey, mailKey := clientIP(r), "mail:"+strings.ToLower(strings.TrimSpace(req.Email))
	if loginFailures.over(ipKey, maxFailuresPerIP) || loginFailures.over(mailKey, maxFailuresPerEmail) {
		writeJSON(w, 429, map[string]string{"error": "too many failed sign-ins; try again in 15 minutes"})
		return
	}
	u, err := authUser(req.Email, req.Password)
	var bad userError
	if errors.As(err, &bad) {
		loginFailures.add(ipKey)
		loginFailures.add(mailKey)
		writeJSON(w, 401, map[string]string{"error": bad.Error()})
		return
	}
	if err != nil {
		log.Printf("login failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "sign-in failed; please try again"})
		return
	}
	loginFailures.forget(mailKey)
	if err := setSession(w, r, u.Email); err != nil {
		log.Printf("session creation failed after login email=%q: %v", u.Email, err)
		writeJSON(w, 500, map[string]string{"error": "sign-in failed; please try again"})
		return
	}
	writeJSON(w, 200, accountJSON(u))
}

// pubkeyHandler exposes the Ed25519 public key so the desktop can verify
// license signatures offline after a one-time fetch.
func pubkeyHandler(w http.ResponseWriter, r *http.Request) {
	cors(w)
	if r.Method == http.MethodOptions {
		return
	}
	writeJSON(w, 200, map[string]string{
		"pubkey": base64.StdEncoding.EncodeToString(signingPub),
		"alg":    "ed25519",
	})
}

// signupHandler serves the register/login app (the former home page), now at
// /signup. The app download link is only revealed AFTER registration/login (in
// the success view), so the public site can't be downloaded from without signing
// up. The real URL is injected here (env-configurable).
func signupHandler(w http.ResponseWriter, r *http.Request) {
	dl := os.Getenv("DOWNLOAD_URL")
	if dl == "" {
		dl = "/download/installer" // gated: needs this signed-in session
	}
	html := strings.ReplaceAll(portalHTML, "%%DOWNLOAD_URL%%", dl)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(html))
}

func main() {
	// Data dir: DATA_DIR (Docker sets /data) takes precedence, else %APPDATA%
	// on Windows. filepath.Join keeps paths OS-correct so the same binary runs
	// on Windows and in a Linux container (mirrors the core engine's logic).
	dbPath := "portal.db"
	base := os.Getenv("DATA_DIR")
	if base == "" {
		base = os.Getenv("APPDATA")
	}
	if base != "" {
		dir := filepath.Join(base, "LuminaNetOS")
		_ = os.MkdirAll(dir, 0700)
		dbPath = filepath.Join(dir, "portal.db")
	}
	if err := initStore(dbPath); err != nil {
		log.Fatalf("store init failed: %v", err)
	}

	if err := startPaidLicenses(); err != nil {
		log.Fatalf("store init failed: %v", err)
	}

	// Expire stale sessions on boot, then hourly (plus abandoned OAuth states).
	sweepSessions()
	sweepResets()
	sweepVerifications()
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for range t.C {
			sweepSessions()
			sweepOAuth()
			loginFailures.sweep()
			signups.sweep()
			resets.sweep()
			sweepResets()
			sweepVerifications()
		}
	}()

	http.HandleFunc("/", landingHandler)        // marketing landing page
	http.HandleFunc("/docs", docsHandler)       // vendors + security coverage docs
	for _, d := range docLibrary {              // downloadable guides (PDF/MD)
		http.HandleFunc(d.Path, docAssetHandler)
	}
	http.HandleFunc("/releases", releasesPageHandler) // version history page
	http.HandleFunc("/api/latest", latestHandler)     // newest release (app polls this)
	http.HandleFunc("/healthz", healthHandler)          // liveness + DB touch (keep-alive workflow)
	http.HandleFunc("/api/releases", releasesAPIHandler)
	http.HandleFunc("/download/", downloadHandler)                // signed-in customers only
	http.HandleFunc("/api/update/package", updatePackageHandler) // licensed engines only
	http.HandleFunc("/signup", signupHandler)   // register / login app
	http.HandleFunc("/api/register", registerHandler)
	http.HandleFunc("/api/login", loginHandler)
	http.HandleFunc("/api/me", meHandler)         // who am I (from cookie)
	http.HandleFunc("/api/logout", logoutHandler) // clear session cookie
	http.HandleFunc("/api/pubkey", pubkeyHandler)
	http.HandleFunc("/api/revoked", revokedHandler)     // denylist of revoked token ids (engines poll this)
	http.HandleFunc("/api/revoke-key", revokeKeyHandler) // revoke my current key + reissue a fresh one
	http.HandleFunc("/api/license/refresh", refreshHandler) // an engine fetches the current key of its account
	http.HandleFunc("/api/password/forgot", forgotHandler)  // active only when the mail keys are set
	http.HandleFunc("/api/password/reset", resetHandler)
	http.HandleFunc("/api/verify", verifyHandler)          // the link that confirms an email address
	http.HandleFunc("/api/verify/send", verifySendHandler) // send that link again

	// OAuth (Google / GitHub) — active only when client credentials are set.
	http.HandleFunc("/api/oauth-config", oauthConfigHandler)

	// Payments — active only when the Stripe keys are set.
	http.HandleFunc("/api/billing/checkout", checkoutHandler)
	http.HandleFunc("/api/billing/portal", billingPortalHandler)
	http.HandleFunc("/api/stripe/webhook", stripeWebhookHandler)

	http.HandleFunc("/auth/google", startOAuth(googleProvider()))
	http.HandleFunc("/auth/google/callback", callbackOAuth(googleProvider()))
	http.HandleFunc("/auth/github", startOAuth(githubProvider()))
	http.HandleFunc("/auth/github/callback", callbackOAuth(githubProvider()))

	// Listen addr: explicit PORTAL_ADDR wins; otherwise honour PORT (which
	// Fly/Render/Railway/Cloud Run inject) binding all interfaces; else loopback.
	addr := "127.0.0.1:8090"
	if v := os.Getenv("PORTAL_ADDR"); v != "" {
		addr = v
	} else if p := os.Getenv("PORT"); p != "" {
		addr = "0.0.0.0:" + p
	}
	log.Printf("Lumina licensing portal listening on http://%s", addr)
	srv := &http.Server{
		Addr: addr, Handler: guard(http.DefaultServeMux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("portal server failed: %v", err)
	}
}
