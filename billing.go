package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

/*
   ======================================================================
   PAYMENTS (STRIPE)
   ----------------------------------------------------------------------
   Active as soon as these are set in the environment:
     STRIPE_SECRET_KEY      sk_live_… (or sk_test_… to try it)
     STRIPE_PRICE_ID        price_…   the monthly price of the Pro plan
     STRIPE_WEBHOOK_SECRET  whsec_…   of the endpoint /api/stripe/webhook
   The customer pays on Stripe's own page; no card number ever reaches this
   server. A signed message from Stripe says that something changed, and the
   state is then read from Stripe itself, so messages that arrive late, twice
   or in the wrong order cannot store an old state.
   What a payment means for the license: see access.go.
   ======================================================================
*/

var stripeAPI = "https://api.stripe.com/v1"

// Fixed, so that a newer default of the Stripe account cannot change the answers.
const stripeVersion = "2024-06-20"

func billingOn() bool {
	return os.Getenv("STRIPE_SECRET_KEY") != "" && os.Getenv("STRIPE_PRICE_ID") != "" && os.Getenv("STRIPE_WEBHOOK_SECRET") != ""
}

// stripeCall asks Stripe's API; a nil form is a GET.
func stripeCall(ctx context.Context, path string, form url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	method, body := http.MethodGet, io.Reader(nil)
	if form != nil {
		method, body = http.MethodPost, strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, stripeAPI+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv("STRIPE_SECRET_KEY"))
	req.Header.Set("Stripe-Version", stripeVersion)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct{ Type, Code, Message string }
		}
		_ = json.Unmarshal(b, &e)
		return fmt.Errorf("stripe answered %d (%s %s): %s", resp.StatusCode, e.Error.Type, e.Error.Code, e.Error.Message)
	}
	return json.Unmarshal(b, out)
}

// billingState is what an account has at Stripe.
type billingState struct {
	Enabled    bool   `json:"enabled"` // payments are set up on this server
	Plan       string `json:"plan,omitempty"`
	Status     string `json:"status,omitempty"` // as Stripe calls it: active, past_due, canceled, …
	Paying     bool   `json:"paying"`
	customerID string
}

// paying: a subscription that runs. "past_due" does too: Stripe is still trying to collect.
func paying(status string) bool {
	return status == "active" || status == "trialing" || status == "past_due"
}

func billingOf(email string) (billingState, error) {
	b := billingState{Enabled: billingOn()}
	rows, err := pdb.Query(rb(`SELECT plan, status, COALESCE(customer_id, '') FROM payments WHERE email=? ORDER BY updated DESC, id DESC`),
		strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return b, err
	}
	defer rows.Close()
	for rows.Next() {
		var plan, status, customer string
		if err = rows.Scan(&plan, &status, &customer); err != nil {
			return b, err
		}
		if b.Status == "" || paying(status) {
			b.Plan, b.Status, b.Paying, b.customerID = plan, status, paying(status), customer
		}
		if b.Paying {
			break
		}
	}
	return b, rows.Err()
}

// billingUser is the signed-in account of a billing request, or nil after an answer was sent.
func billingUser(w http.ResponseWriter, r *http.Request) (*User, billingState) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "use POST"})
		return nil, billingState{}
	}
	if !billingOn() {
		writeJSON(w, 503, map[string]string{"error": "payments are not set up on this server"})
		return nil, billingState{}
	}
	u := signedInUser(r)
	if u == nil {
		writeJSON(w, 401, map[string]string{"error": "sign in first"})
		return nil, billingState{}
	}
	b, err := billingOf(u.Email)
	if err != nil {
		log.Printf("billing state failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "your subscription could not be read; please try again"})
		return nil, b
	}
	return u, b
}

func answerStripeURL(w http.ResponseWriter, r *http.Request, path string, form url.Values) {
	var s struct{ URL string }
	if err := stripeCall(r.Context(), path, form, &s); err != nil || s.URL == "" {
		log.Printf("stripe %s failed: %v", path, err)
		writeJSON(w, 502, map[string]string{"error": "the payment page could not be opened; please try again later"})
		return
	}
	writeJSON(w, 200, map[string]string{"url": s.URL})
}

// checkoutHandler opens Stripe's payment page for the signed-in account.
func checkoutHandler(w http.ResponseWriter, r *http.Request) {
	u, b := billingUser(w, r)
	if u == nil {
		return
	}
	if open, err := isUnverified(u.Email); err != nil || open {
		writeJSON(w, 403, map[string]string{"error": "confirm your email address first"})
		return
	}
	if b.Paying {
		writeJSON(w, 409, map[string]string{"error": "this account already has a subscription"})
		return
	}
	form := url.Values{
		"mode":                               {"subscription"},
		"line_items[0][price]":               {os.Getenv("STRIPE_PRICE_ID")},
		"line_items[0][quantity]":            {"1"},
		"subscription_data[metadata][email]": {u.Email},
		"subscription_data[metadata][org]":   {u.OrgName},
		"success_url":                        {portalBaseURL() + "/signup?paid=1"},
		"cancel_url":                         {portalBaseURL() + "/signup"},
	}
	if b.customerID != "" {
		form.Set("customer", b.customerID)
	} else {
		form.Set("customer_email", u.Email)
	}
	answerStripeURL(w, r, "/checkout/sessions", form)
}

// billingPortalHandler opens Stripe's page for invoices, the card and cancelling.
func billingPortalHandler(w http.ResponseWriter, r *http.Request) {
	u, b := billingUser(w, r)
	if u == nil {
		return
	}
	if b.customerID == "" {
		writeJSON(w, 409, map[string]string{"error": "this account has no subscription"})
		return
	}
	answerStripeURL(w, r, "/billing_portal/sessions", url.Values{"customer": {b.customerID}, "return_url": {portalBaseURL() + "/signup"}})
}

// stripeSigned checks that a message was signed by Stripe, not long ago.
func stripeSigned(body []byte, header, secret string, now time.Time) error {
	var at string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "t":
			at = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	unix, err := strconv.ParseInt(at, 10, 64)
	if err != nil || len(sigs) == 0 {
		return errors.New("no signature")
	}
	if age := now.Sub(time.Unix(unix, 0)); age > 5*time.Minute || age < -5*time.Minute {
		return errors.New("signature is too old, or the clock of this server is wrong")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(at + "."))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, s := range sigs {
		if got, err := hex.DecodeString(s); err == nil && hmac.Equal(got, want) {
			return nil
		}
	}
	return errors.New("wrong signature")
}

var (
	subIDRe  = regexp.MustCompile(`^sub_[A-Za-z0-9_]+$`)
	stripeMu sync.Mutex // two messages about one new subscription must not both add it
)

// stripeWebhookHandler takes Stripe's messages. Any answer but 2xx makes Stripe send it again.
func stripeWebhookHandler(w http.ResponseWriter, r *http.Request) {
	secret := os.Getenv("STRIPE_WEBHOOK_SECRET")
	if r.Method != http.MethodPost || !billingOn() {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "unreadable message"})
		return
	}
	if err = stripeSigned(body, r.Header.Get("Stripe-Signature"), secret, time.Now()); err != nil {
		log.Printf("stripe webhook refused: %v", err)
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	var ev struct {
		Type string
		Data struct {
			Object struct {
				ID           string
				Subscription string
			}
		}
	}
	// Other kinds of messages may have other shapes; they are none of our business.
	_ = json.Unmarshal(body, &ev)
	sub := ""
	switch {
	case ev.Type == "checkout.session.completed":
		sub = ev.Data.Object.Subscription
	case strings.HasPrefix(ev.Type, "customer.subscription."):
		sub = ev.Data.Object.ID
	}
	if subIDRe.MatchString(sub) {
		if err = syncSubscription(r.Context(), sub); err != nil {
			log.Printf("stripe %s for %s failed: %v", ev.Type, sub, err)
			writeJSON(w, 500, map[string]string{"error": "not stored; send it again"})
			return
		}
	}
	writeJSON(w, 200, map[string]bool{"received": true})
}

// syncSubscription stores a subscription as Stripe has it now.
func syncSubscription(ctx context.Context, id string) error {
	stripeMu.Lock()
	defer stripeMu.Unlock()
	var s struct {
		Status   string
		Metadata struct{ Email string }
		Customer struct{ ID, Email string }
		Items    struct {
			Data []struct {
				Quantity int
				Price    struct {
					UnitAmount int `json:"unit_amount"`
					Currency   string
				}
			}
		}
	}
	if err := stripeCall(ctx, "/subscriptions/"+id+"?expand[]=customer", nil, &s); err != nil {
		return err
	}
	email := s.Metadata.Email // the account that opened the payment page
	if email == "" {
		email = s.Customer.Email // made by hand in Stripe, or through a payment link
	}
	if email == "" || s.Status == "" {
		return errors.New("the subscription has no email or status")
	}
	cents, currency := 0, ""
	for _, i := range s.Items.Data {
		cents += i.Price.UnitAmount * max(i.Quantity, 1)
		currency = i.Price.Currency
	}
	if err := recordPayment(email, "pro", s.Status, "stripe", s.Customer.ID, id, cents, currency); err != nil {
		return err
	}
	log.Printf("subscription %s is now %s", id, s.Status)
	u, err := userByEmail(email)
	if err == sql.ErrNoRows {
		return nil // a subscription made by hand in Stripe, before its account exists
	}
	if err == nil {
		_, err = refreshLicense(u)
	}
	return err
}

// accountJSON is what the account page shows. It brings the license up to date first.
func accountJSON(u *User) map[string]any {
	a, err := refreshLicense(u)
	if err != nil {
		log.Printf("license state failed: %v", err)
		a = accessState{State: "unknown"} // no key: this may be an account that must not have one
	}
	key := u.LicenseToken
	if !a.ok() {
		key = ""
	}
	b, err := billingOf(u.Email)
	if err != nil {
		log.Printf("billing state failed: %v", err)
	}
	return map[string]any{"org": u.OrgName, "email": u.Email, "licenseKey": key, "billing": b, "access": a}
}
