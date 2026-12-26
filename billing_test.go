package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sign(body, secret string, at time.Time) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return fmt.Sprintf("t=%d,v1=%s,v0=ignored", at.Unix(), hex.EncodeToString(mac.Sum(nil)))
}

func TestStripeSignature(t *testing.T) {
	now := time.Now()
	good := sign("{}", "whsec_x", now)
	for name, c := range map[string]struct {
		body, header string
		ok           bool
	}{
		"good":          {"{}", good, true},
		"rolled secret": {"{}", good + ",v1=" + strings.Repeat("00", 32), true},
		"changed body":  {"{ }", good, false},
		"other secret":  {"{}", sign("{}", "whsec_y", now), false},
		"old":           {"{}", sign("{}", "whsec_x", now.Add(-6*time.Minute)), false},
		"future":        {"{}", sign("{}", "whsec_x", now.Add(6*time.Minute)), false},
		"empty":         {"{}", "", false},
		"no time":       {"{}", "v1=00", false},
	} {
		if err := stripeSigned([]byte(c.body), c.header, "whsec_x", now); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestStripeSubscription(t *testing.T) {
	if err := initStore(filepath.Join(t.TempDir(), "portal.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pdb.Close() })
	u, err := createUser("it@acme.com", "a-long-password-1", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := createSession(u.Email)
	if err != nil {
		t.Fatal(err)
	}

	status, down := "active", false
	var form url.Values
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk_test_x" || r.Header.Get("Stripe-Version") != stripeVersion {
			t.Errorf("headers: %v", r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		switch {
		case down:
			w.WriteHeader(500)
		case r.URL.Path == "/subscriptions/sub_1":
			fmt.Fprintf(w, `{"id":"sub_1","status":%q,"metadata":{"email":"it@acme.com"},"customer":{"id":"cus_1","email":"payer@acme.com"},"items":{"data":[{"quantity":1,"price":{"unit_amount":4900,"currency":"usd"}}]}}`, status)
		case r.URL.Path == "/checkout/sessions" || r.URL.Path == "/billing_portal/sessions":
			form, _ = url.ParseQuery(string(b))
			fmt.Fprint(w, `{"url":"https://checkout.stripe.com/c/x"}`)
		default:
			t.Errorf("unexpected call %s", r.URL)
		}
	}))
	defer stripe.Close()
	old := stripeAPI
	stripeAPI = stripe.URL
	t.Cleanup(func() { stripeAPI = old })

	h := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/stripe/webhook":
			stripeWebhookHandler(w, r)
		case "/api/billing/checkout":
			checkoutHandler(w, r)
		case "/api/billing/portal":
			billingPortalHandler(w, r)
		case "/api/me":
			meHandler(w, r)
		}
	}))
	call := func(method, path, body string, set func(*http.Request)) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if set != nil {
			set(r)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	signedIn := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok}) }
	event := func(kind, object string) int {
		body := fmt.Sprintf(`{"type":%q,"data":{"object":%s}}`, kind, object)
		return call("POST", "/api/stripe/webhook", body, func(r *http.Request) {
			r.Header.Set("Stripe-Signature", sign(body, "whsec_x", time.Now()))
		}).Code
	}
	billing := func() (b billingState) {
		var me struct{ Billing billingState }
		if err := json.Unmarshal(call("GET", "/api/me", "", signedIn).Body.Bytes(), &me); err != nil {
			t.Fatal(err)
		}
		return me.Billing
	}

	// Without keys nothing is open.
	if c := call("POST", "/api/billing/checkout", "", signedIn).Code; c != 503 {
		t.Errorf("checkout without keys: %d", c)
	}
	if c := event("customer.subscription.updated", `{"id":"sub_1"}`); c != 404 {
		t.Errorf("webhook without keys: %d", c)
	}
	if billing().Enabled {
		t.Error("payments are offered without keys")
	}
	t.Setenv("STRIPE_SECRET_KEY", "sk_test_x")
	t.Setenv("STRIPE_PRICE_ID", "price_1")
	t.Setenv("STRIPE_WEBHOOK_SECRET", "whsec_x")
	t.Setenv("PORTAL_BASE_URL", "https://portal.example")

	if c := call("POST", "/api/billing/checkout", "", nil).Code; c != 401 {
		t.Errorf("checkout signed out: %d", c)
	}
	if c := call("POST", "/api/billing/checkout", "", func(r *http.Request) {
		signedIn(r)
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	}).Code; c != 403 {
		t.Errorf("checkout from another site: %d", c)
	}
	if c := call("POST", "/api/billing/portal", "", signedIn).Code; c != 409 {
		t.Errorf("manage without a subscription: %d", c)
	}
	w := call("POST", "/api/billing/checkout", "", signedIn)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "checkout.stripe.com") || form.Get("customer_email") != "it@acme.com" ||
		form.Get("line_items[0][price]") != "price_1" || form.Get("subscription_data[metadata][email]") != "it@acme.com" ||
		form.Get("success_url") != "https://portal.example/signup?paid=1" {
		t.Errorf("checkout: %d %s %v", w.Code, w.Body, form)
	}

	// A message without a valid signature changes nothing.
	if c := call("POST", "/api/stripe/webhook", `{"type":"customer.subscription.updated","data":{"object":{"id":"sub_1"}}}`, nil).Code; c != 400 {
		t.Errorf("unsigned: %d", c)
	}
	if billing().Paying {
		t.Fatal("paid without a payment")
	}
	// Stripe does not answer: it must send the message again.
	down = true
	if c := event("checkout.session.completed", `{"id":"cs_1","subscription":"sub_1"}`); c != 500 {
		t.Errorf("stripe down: %d", c)
	}
	down = false
	for _, e := range [][2]string{{"checkout.session.completed", `{"id":"cs_1","subscription":"sub_1"}`}, {"customer.subscription.created", `{"id":"sub_1"}`},
		{"invoice.paid", `{"id":"in_1"}`}, {"charge.weird", `[]`}, {"customer.subscription.updated", `{"id":"../customers"}`}} {
		if c := event(e[0], e[1]); c != 200 {
			t.Errorf("%s: %d", e[0], c)
		}
	}
	var rows, cents int
	pdb.QueryRow(`SELECT COUNT(*), MAX(amount_cents) FROM payments`).Scan(&rows, &cents)
	if rows != 1 || cents != 4900 {
		t.Errorf("%d rows, %d cents", rows, cents)
	}
	if b := billing(); !b.Paying || b.Status != "active" || b.Plan != "pro" {
		t.Errorf("after paying: %+v", b)
	}
	if c := call("POST", "/api/billing/checkout", "", signedIn).Code; c != 409 {
		t.Errorf("a second subscription: %d", c)
	}
	if c := call("POST", "/api/billing/portal", "", signedIn).Code; c != 200 || form.Get("customer") != "cus_1" {
		t.Errorf("manage: %d %v", c, form)
	}

	// An old "updated" message after the cancellation: the state comes from Stripe, not from the message.
	status = "canceled"
	event("customer.subscription.deleted", `{"id":"sub_1"}`)
	event("customer.subscription.updated", `{"id":"sub_1","status":"active"}`)
	if b := billing(); b.Paying || b.Status != "canceled" {
		t.Errorf("after cancelling: %+v", b)
	}
	// Coming back uses the same customer.
	if c := call("POST", "/api/billing/checkout", "", signedIn).Code; c != 200 || form.Get("customer") != "cus_1" || form.Get("customer_email") != "" {
		t.Errorf("again: %d %v", c, form)
	}
}

func TestBaseURLOnRender(t *testing.T) {
	t.Setenv("PORTAL_BASE_URL", "")
	t.Setenv("RENDER_EXTERNAL_URL", "https://lumina-portal.onrender.com")
	if u := portalBaseURL(); u != "https://lumina-portal.onrender.com" {
		t.Error(u)
	}
	t.Setenv("PORTAL_BASE_URL", "https://licenses.example/")
	if u := portalBaseURL(); u != "https://licenses.example" {
		t.Error(u)
	}
}
