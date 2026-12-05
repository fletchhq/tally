package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/sight/sighttest"
	"github.com/fletchhq/tally"
)

var ctx = context.Background()

// billingAPI is a provider's HTTP API, faked for the Swap Test.
type billingAPI interface {
	name() tally.ProviderName
	// configure points Config at the fake: the only thing that differs
	// between providers.
	configure(cfg *Config)
	// lookupKeys are the catalog lookup keys of the prices it holds.
	lookupKeys() []string
	// pay completes the newest checkout and returns the webhooks it sends.
	pay(t *testing.T) []delivery
}

type delivery struct {
	body   []byte
	header http.Header
}

// TestSwap is the Swap Test: the same Build, portal, and Sight wiring runs
// the whole billing flow against Stripe and against Paddle, with nothing
// but Config telling them apart.
func TestSwap(t *testing.T) {
	for name, newAPI := range map[string]func(*testing.T) billingAPI{"stripe": newStripeAPI, "paddle": newPaddleAPI} {
		t.Run(name, func(t *testing.T) { runFlow(t, newAPI(t)) })
	}
}

func runFlow(t *testing.T, api billingAPI) {
	t.Helper()
	cfg := Config{Database: filepath.Join(t.TempDir(), "saas.db"), Secret: []byte("0123456789abcdef0123456789abcdef"), SyncCatalog: true}
	api.configure(&cfg)
	rec := &audit.MemoryRecorder{}
	app, err := Build(ctx, cfg, WithAuthenticator(sighttest.Auth()), WithAuditRecorder(rec))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Close() })
	svc := app.Billing
	if got := svc.Provider().Name(); got != api.name() {
		t.Fatalf("provider = %s, want %s", got, api.name())
	}

	maps, err := svc.Store().PriceMappings(ctx, api.name())
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, p := range billingCatalog().Prices() {
		want = append(want, p.LookupKey())
	}
	var mapped []string
	for _, m := range maps {
		if m.ProviderPriceID != "" {
			mapped = append(mapped, m.LookupKey)
		}
	}
	synced := api.lookupKeys()
	for _, xs := range [][]string{want, mapped, synced} {
		slices.Sort(xs)
	}
	if !slices.Equal(mapped, want) || !slices.Equal(synced, want) {
		t.Fatalf("catalog sync: mapped %v, at the provider %v; want %v", mapped, synced, want)
	}

	admin := sighttest.New(t, app.Handler)
	ada := newBrowser(t, admin.URL(), "ada")
	northside := tally.Ref("team", "northside")

	ada.want(http.StatusPaymentRequired, ada.get("/reports/market"))
	ada.want(http.StatusPaymentRequired, ada.get("/api/v1/listings/stats"))

	res := ada.get("/billing")
	ada.want(http.StatusSeeOther, res)
	if loc := res.header.Get("Location"); loc != "/billing/team/northside" {
		t.Fatalf("/billing redirects to %q", loc)
	}
	ada.want(http.StatusOK, ada.get("/billing/team/northside/plans"))
	res = ada.post("/billing/team/northside/checkout", url.Values{"plan": {"pro"}, "interval": {"month"}})
	ada.want(http.StatusSeeOther, res)
	if loc, _ := url.Parse(res.header.Get("Location")); loc == nil || loc.Scheme == "" || loc.Host == "" {
		t.Fatalf("checkout sends the customer to %q", res.header.Get("Location"))
	}
	for _, d := range api.pay(t) {
		req, _ := http.NewRequest(http.MethodPost, admin.URL()+"/webhooks/billing", bytes.NewReader(d.body))
		req.Header = d.header
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("webhook = %d: %s", resp.StatusCode, b)
		}
	}

	sub, err := svc.Current(ctx, northside, "")
	if err != nil || sub.Plan != "pro" || sub.Provider != api.name() || !sub.Valid(svc.Now(), svc.PastDuePolicy()) {
		t.Fatalf("subscription after checkout = %+v, %v", sub, err)
	}
	ada.want(http.StatusOK, ada.get("/reports/market"))
	if body := ada.get("/billing/team/northside").body; !strings.Contains(body, "Pro") {
		t.Fatalf("the portal overview does not show the plan:\n%.800s", body)
	}

	opal := admin.As("opal")
	if body := opal.Get("/admin/tally_subscriptions").Body; !strings.Contains(body, "Northside Realty") {
		t.Fatalf("Sight does not list the subscription:\n%.800s", body)
	}
	if res := admin.As("ada").Get("/admin/tally_subscriptions"); res.Status != http.StatusForbidden {
		t.Fatalf("a customer opened the admin panel: %d", res.Status)
	}
	cust, err := svc.Store().CustomerByBillable(ctx, northside, api.name())
	if err != nil {
		t.Fatal(err)
	}
	l := opal.Live("/admin/tally_customers/" + cust.ID)
	f := l.Push("action.run", map[string]any{"run": openAction(t, l, "grant_credits"),
		"values": map[string]any{"amount": "5", "reason": "Onboarding"}})
	if f.Err != nil {
		t.Fatalf("grant credits: %v", f.Err)
	}
	if raw, ok := l.AwaitEvent("admin:toast", 5*time.Second); !ok || !strings.Contains(string(raw), "Balance: 5") {
		t.Fatalf("grant toast = %s", raw)
	}
	if !slices.ContainsFunc(rec.Events(), func(e audit.Event) bool { return e.Action == "tally.grant_credits" && e.Actor == "opal" }) {
		t.Fatal("the grant was not audited")
	}

	res = ada.get("/api/v1/listings/stats")
	ada.want(http.StatusOK, res)
	var stats struct {
		CreditsLeft int64 `json:"credits_left"`
	}
	if err := json.Unmarshal([]byte(res.body), &stats); err != nil || stats.CreditsLeft != 4 {
		t.Fatalf("API answer %s, %v", res.body, err)
	}

	ada.want(http.StatusOK, ada.get("/credits"))
	res = ada.post("/credits/buy", nil)
	ada.want(http.StatusSeeOther, res)
	if deliveries := api.pay(t); len(deliveries) != 0 {
		t.Fatalf("a one-off credit pack created a subscription")
	}
	for range 2 {
		ada.want(http.StatusSeeOther, ada.get("/credits/return"))
	}
	if bal, err := svc.CreditBalance(ctx, northside); err != nil || bal != 4+creditsPerTopUp {
		t.Fatalf("balance after the credit pack = %d, %v; want %d", bal, err, 4+creditsPerTopUp)
	}

	bob := newBrowser(t, admin.URL(), "bob")
	if res := bob.get("/billing/team/northside"); res.status == http.StatusOK {
		t.Fatal("another team's member opened Northside's billing")
	}
	bob.want(http.StatusPaymentRequired, bob.get("/reports/market"))
}

var runRE = regexp.MustCompile(`\b[0-9a-f]{24}\b`)

// openAction opens a Sight action dialog and returns its run ID.
func openAction(t *testing.T, l *sighttest.Live, key string) string {
	t.Helper()
	seen := map[string]bool{}
	for _, f := range l.Frames {
		for _, m := range runRE.FindAllString(f, -1) {
			seen[m] = true
		}
	}
	f := l.Push("action.open", map[string]any{"key": key})
	if f.Err != nil {
		t.Fatalf("action.open %s: %v", key, f.Err)
	}
	for _, m := range runRE.FindAllString(f.Raw, -1) {
		if !seen[m] {
			return m
		}
	}
	t.Fatalf("no action dialog for %s: %.400s", key, f.Raw)
	return ""
}

// browser is a signed-in user with cookies, for the portal and app pages.
type browser struct {
	t    *testing.T
	base string
	user string
	hc   *http.Client
	last string
}

type response struct {
	status int
	header http.Header
	body   string
}

func newBrowser(t *testing.T, base, user string) *browser {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	return &browser{t: t, base: base, user: user, hc: &http.Client{Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (b *browser) do(method, path string, form url.Values) response {
	b.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, b.base+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set(sighttest.UserHeader, b.user)
	res, err := b.hc.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		b.last = string(raw)
	}
	return response{res.StatusCode, res.Header, string(raw)}
}

func (b *browser) get(path string) response { b.t.Helper(); return b.do(http.MethodGet, path, nil) }

var csrfRE = regexp.MustCompile(`name="_csrf" value="([^"]+)"`)

// post submits form with the CSRF token of the last page.
func (b *browser) post(path string, form url.Values) response {
	b.t.Helper()
	m := csrfRE.FindStringSubmatch(b.last)
	if m == nil {
		b.t.Fatalf("no CSRF token on the last page:\n%.600s", b.last)
	}
	f := url.Values{"_csrf": {m[1]}}
	for k, v := range form {
		f[k] = v
	}
	return b.do(http.MethodPost, path, f)
}

func (b *browser) want(status int, r response) {
	b.t.Helper()
	if r.status != status {
		b.t.Fatalf("status %d, want %d\n%.800s", r.status, status, r.body)
	}
}
