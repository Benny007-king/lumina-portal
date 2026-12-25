package main

import (
	"encoding/json"
	"mime"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

/*
   Request guards of the public site: response headers, cross-site POST
   rejection, body limits, and limits on password guessing and mass sign-up.
*/

// Pages carry inline scripts and styles, so 'unsafe-inline' is needed; the
// policy still blocks foreign scripts, framing and sending data elsewhere.
const pageCSP = "default-src 'self'; script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src https://fonts.gstatic.com; " +
	"img-src 'self' data:; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// guard wraps the whole site.
func guard(next http.Handler) http.Handler {
	next = http.NewCrossOriginProtection().Handler(next) // refuses POSTs made by other sites
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		if !strings.HasPrefix(r.URL.Path, "/docs/") { // guides: PDFs use the browser's own viewer
			h.Set("Content-Security-Policy", pageCSP)
		}
		if isHTTPS(r) {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		next.ServeHTTP(w, r)
	})
}

// readJSON decodes a POSTed JSON body, or answers the request and returns false.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return false
	}
	if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); t != "application/json" {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "send JSON"})
		return false
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return false
	}
	return true
}

// clientIP is the visitor's address, or "" when it cannot be known. On Render
// every request arrives from its proxy; Cloudflare in front of it always
// overwrites CF-Connecting-IP, while X-Forwarded-For can be forged.
func clientIP(r *http.Request) string {
	if os.Getenv("RENDER") != "" {
		return r.Header.Get("CF-Connecting-IP")
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// limiter counts events per key over a fixed window.
type limiter struct {
	mu     sync.Mutex
	window time.Duration
	hits   map[string]*hitCount
}

type hitCount struct {
	n     int
	since time.Time
}

func newLimiter(window time.Duration) *limiter {
	return &limiter{window: window, hits: map[string]*hitCount{}}
}

var (
	loginFailures = newLimiter(15 * time.Minute)
	signups       = newLimiter(time.Hour)
)

const (
	maxFailuresPerIP    = 20
	maxFailuresPerEmail = 30 // higher: someone else must not easily lock an account
	maxSignupsPerIP     = 10
)

// over reports whether key has reached max in the current window. An empty key
// (unknown address) is never limited: it would lock everybody out together.
func (l *limiter) over(key string, max int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.hits[key]
	return key != "" && h != nil && time.Since(h.since) < l.window && h.n >= max
}

func (l *limiter) add(key string) {
	if key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.hits[key]
	if h == nil || time.Since(h.since) >= l.window {
		h = &hitCount{since: time.Now()}
		l.hits[key] = h
	}
	h.n++
}

func (l *limiter) forget(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, key)
}

// sweep drops finished windows.
func (l *limiter) sweep() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, h := range l.hits {
		if time.Since(h.since) >= l.window {
			delete(l.hits, k)
		}
	}
}
