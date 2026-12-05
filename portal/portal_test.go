package portal_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/portal"
	"github.com/fletchhq/tally/tallytest"
)

var ctx = context.Background()

type userKey struct{}

// grants is who may manage which billable, as the app's Authorizer knows.
var grants = map[string][]tally.BillableRef{
	"ada": {tally.Ref("team", "t1"), tally.Ref("user", "ada"), tally.Ref("team", "t3")},
	"bob": {tally.Ref("team", "t2"), tally.Ref("user", "bob")},
}

func authorize(ctx context.Context, ref tally.BillableRef) error {
	u, _ := ctx.Value(userKey{}).(string)
	for _, r := range grants[u] {
		if r == ref {
			return nil
		}
	}
	return errors.New("not a billing admin of " + ref.String())
}

func catalog() *tally.Catalog {
	return tally.NewCatalog(
		tally.Plan("starter", "Starter", tally.Monthly(tally.USD(1900)), tally.Yearly(tally.USD(19000)),
			tally.Limit("active_listings", 40)),
		tally.Plan("pro", "Pro", tally.PerSeat(), tally.MinSeats(2), tally.MaxSeats(10), tally.TrialDays(14),
			tally.Monthly(tally.USD(1200)), tally.Yearly(tally.USD(12000)),
			tally.Metered("api_calls", tally.PerUnit(tally.USD(1))),
			tally.Limit("active_listings", tally.Unlimited), tally.Features("api_access")),
		tally.Plan("business", "Business", tally.PerSeat(), tally.MaxSeats(25), tally.Popular(),
			tally.Monthly(tally.USD(2000)), tally.Yearly(tally.USD(20000)),
			tally.Limit("active_listings", tally.Unlimited), tally.Features("api_access", "sso")),
	)
}

type world struct {
	t     *testing.T
	clock *tallytest.Clock
	fake  *tallytest.FakeProvider
	store *tallytest.MemoryStore
	svc   *tally.Service
	srv   *httptest.Server
	p     *portal.Portal
}

func newWorld(t *testing.T, opts ...portal.Option) *world {
	t.Helper()
	w := &world{t: t, clock: tallytest.NewClock(time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)), store: tallytest.NewMemoryStore()}
	w.fake = tallytest.NewFakeProvider(w.clock)
	people := &tallytest.Billables{}
	people.Add(
		tallytest.Billable{Ref: tally.Ref("team", "t1"), Email: "ap@northside.test", Name: "Northside Realty"},
		tallytest.Billable{Ref: tally.Ref("team", "t2"), Email: "billing@granite.test", Name: "Granite Peak Group"},
		tallytest.Billable{Ref: tally.Ref("team", "t3"), Email: "ops@lakeshore.test", Name: "Lakeshore Realty"},
		tallytest.Billable{Ref: tally.Ref("user", "ada"), Email: "ada@northside.test", Name: "Ada Marsh"},
		tallytest.Billable{Ref: tally.Ref("user", "bob"), Email: "bob@granite.test", Name: "Bob Pike"},
	)
	tooBig := func(_ context.Context, b tally.Billable, plan *tally.PlanDef) error {
		if b.BillableRef().ID == "t1" && plan.Key == "starter" {
			return errors.New("you have 62 active listings; Starter allows 40")
		}
		return nil
	}
	w.svc = tally.New(w.fake, w.store, tally.WithCatalog(catalog()), tally.WithClock(w.clock.Now),
		tally.WithKinds(
			tally.Kind("team", people.Resolve, tally.Authorize(authorize), tally.Eligible(tooBig)),
			tally.Kind("user", people.Resolve, tally.Authorize(authorize)),
		))
	if _, err := w.svc.SyncCatalog(ctx, false); err != nil {
		t.Fatal(err)
	}
	actor := func(r *http.Request) (portal.Actor, bool) {
		u, ok := r.Context().Value(userKey{}).(string)
		return portal.Actor{ID: u, Billables: grants[u]}, ok
	}
	w.p = portal.New(w.svc, append([]portal.Option{
		portal.WithBrand(portal.Brand{Name: "Homelytics"}),
		portal.WithActorFunc(actor),
		portal.WithCSRF([]byte("0123456789abcdef0123456789abcdef")),
	}, opts...)...)
	mux := http.NewServeMux()
	mux.Handle("/billing/", signIn(http.StripPrefix("/billing", w.p)))
	w.srv = httptest.NewServer(mux)
	t.Cleanup(w.srv.Close)
	return w
}

func signIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u := r.Header.Get("X-Test-User"); u != "" {
			r = r.WithContext(context.WithValue(r.Context(), userKey{}, u))
		}
		next.ServeHTTP(w, r)
	})
}

func (w *world) deliver() {
	w.t.Helper()
	if err := w.fake.Deliver(w.svc.WebhookHandler()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) subscribe(ref tally.BillableRef, plan string, opts ...tally.CallOption) tally.Subscription {
	w.t.Helper()
	sub, err := w.svc.Subscribe(ctx, ref, plan, opts...)
	if err != nil {
		var ar *tally.ActionRequired
		if !errors.As(err, &ar) {
			w.t.Fatal(err)
		}
	}
	w.deliver()
	return sub
}

func (w *world) current(ref tally.BillableRef) tally.Subscription {
	w.t.Helper()
	s, err := w.svc.Current(ctx, ref, "")
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

type client struct {
	t    *testing.T
	base string
	user string
	hc   *http.Client
	last string
}

func (w *world) as(user string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{t: w.t, base: w.srv.URL, user: user, hc: &http.Client{Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

type resp struct {
	status int
	header http.Header
	body   string
}

func (c *client) do(method, path string, form url.Values) resp {
	c.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, c.base+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if c.user != "" {
		req.Header.Set("X-Test-User", c.user)
	}
	res, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		c.last = string(b)
	}
	return resp{res.StatusCode, res.Header, string(b)}
}

func (c *client) get(path string) resp { c.t.Helper(); return c.do(http.MethodGet, path, nil) }

var csrfRE = regexp.MustCompile(`name="_csrf" value="([^"]+)"`)

// post submits form with the CSRF token of the last page, loading from
// first when there is none yet.
func (c *client) post(path, from string, form url.Values) resp {
	c.t.Helper()
	if from != "" {
		c.get(from)
	}
	m := csrfRE.FindStringSubmatch(c.last)
	if m == nil {
		c.t.Fatalf("no CSRF token on the last page:\n%s", c.last)
	}
	f := url.Values{"_csrf": {m[1]}}
	for k, v := range form {
		f[k] = v
	}
	return c.do(http.MethodPost, path, f)
}

func wantStatus(t *testing.T, r resp, want int) {
	t.Helper()
	if r.status != want {
		t.Fatalf("status %d, want %d\n%s", r.status, want, r.body)
	}
}

func mustContain(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(body, s) {
			t.Errorf("page lacks %q", s)
		}
	}
}

func TestOverviewShowsPlanSeatsAndHostedHandoffs(t *testing.T) {
	w := newWorld(t)
	w.subscribe(tally.Ref("team", "t1"), "pro", tally.Seats(7), tally.SkipTrial())

	r := w.as("ada").get("/billing/team/t1")
	wantStatus(t, r, http.StatusOK)
	mustContain(t, r.body,
		"Northside Realty", "Current plan", "Active", "Pro", "$84.00", "/ month",
		"Seats in use", "3 available", "7 × $12.00 seats", "Renews on", "Jan 5, 2027",
		"•••• 4242", "Update payment method", "Opens Fake&#39;s secure page",
		"Open Fake billing portal", `href="/billing/team/t1/plans"`, "Cancel subscription",
		"Metered usage", "meter:api_calls")
	if n := strings.Count(r.body, `class="seg on"`); n != 7 {
		t.Errorf("%d filled seat segments, want 7", n)
	}
	for _, m := range regexp.MustCompile(`<button type="submit" class="([^"]*)">Update payment method`).FindAllStringSubmatch(r.body, -1) {
		if strings.Contains(m[1], "btn-primary") || !strings.Contains(m[1], "btn-secondary") {
			t.Errorf("hosted hand-off is not an outlined secondary button: %q", m[1])
		}
	}
	if strings.Contains(r.body, "banner") && strings.Contains(r.body, `class="banner banner-`) {
		t.Error("an active subscription shows a banner")
	}
}

func TestBannerSlotRendersEachTone(t *testing.T) {
	w := newWorld(t)
	trial, pastDue, sca, grace := tally.Ref("team", "t1"), tally.Ref("team", "t2"), tally.Ref("team", "t3"), tally.Ref("user", "ada")

	w.subscribe(trial, "pro", tally.Seats(2))
	w.subscribe(pastDue, "pro", tally.Seats(2), tally.SkipTrial())
	w.fake.DeclineNext()
	if _, err := w.svc.Swap(ctx, pastDue, "business", tally.Seats(4), tally.ProrateNow()); err != nil {
		t.Fatal(err)
	}
	w.deliver()
	w.fake.RequireAction()
	w.subscribe(sca, "business", tally.Seats(2))
	w.subscribe(grace, "pro", tally.Seats(2), tally.SkipTrial())
	if _, err := w.svc.Cancel(ctx, grace); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		ref  tally.BillableRef
		tone string
		want []string
	}{
		{trial, "trialing", []string{"14 days left in your Pro trial", "Trialing"}},
		{pastDue, "past_due", []string{"We couldn&#39;t charge your card", "is overdue", "Pay invoice", "Update card",
			`href="https://fake.tally.test/invoices/`, "Unavailable", "Past due"}},
		{sca, "action_required", []string{"Your bank needs to confirm this payment", "Confirm payment", "Action required"}},
		{grace, "grace_period", []string{"Your subscription is canceled — you keep full access until", "Resume subscription", "Ends in"}},
	} {
		t.Run(tc.tone, func(t *testing.T) {
			user := "ada"
			if tc.ref == pastDue {
				user = "bob"
			}
			r := w.as(user).get("/billing/" + tc.ref.Type + "/" + tc.ref.ID)
			wantStatus(t, r, http.StatusOK)
			if n := strings.Count(r.body, `class="banner banner-`); n != 1 {
				t.Fatalf("%d banners, want exactly one", n)
			}
			mustContain(t, r.body, `class="banner banner-`+tc.tone+`"`)
			if tc.tone != "past_due" {
				tc.want = tc.want[:len(tc.want)-1]
				mustContain(t, r.body, tc.want...)
			} else {
				mustContain(t, r.body, tc.want[:5]...)
				mustContain(t, r.body, "Plan and seat changes are off while a payment is past due")
			}
			for _, m := range regexp.MustCompile(`class="(btn[^"]*btn-hosted[^"]*)"`).FindAllStringSubmatch(r.body, -1) {
				if strings.Contains(m[1], "btn-primary") {
					t.Errorf("a provider hand-off is filled: %q", m[1])
				}
			}
		})
	}
}

func TestModes(t *testing.T) {
	t.Run("hosted", func(t *testing.T) {
		w := newWorld(t, portal.WithMode(portal.Hosted))
		w.subscribe(tally.Ref("team", "t1"), "pro", tally.Seats(3), tally.SkipTrial())
		ada := w.as("ada")
		r := ada.get("/billing/team/t1")
		wantStatus(t, r, http.StatusOK)
		mustContain(t, r.body, "Manage billing", "Opens Fake&#39;s secure page")
		for _, absent := range []string{"Change plan", "Cancel subscription", `/plans"`} {
			if strings.Contains(r.body, absent) {
				t.Errorf("hosted mode shows %q", absent)
			}
		}
		wantStatus(t, ada.post("/billing/team/t1/swap", "", url.Values{"plan": {"business"}}), http.StatusNotFound)
		wantStatus(t, ada.get("/billing/team/t1/preview?plan=business"), http.StatusNotFound)
		r = ada.post("/billing/team/t1/provider-portal", "/billing/team/t1", nil)
		wantStatus(t, r, http.StatusSeeOther)
		if !strings.HasPrefix(r.header.Get("Location"), "https://fake.tally.test/portal/") {
			t.Fatalf("provider portal redirect: %q", r.header.Get("Location"))
		}
	})
	t.Run("hybrid", func(t *testing.T) {
		w := newWorld(t)
		ada := w.as("ada")
		r := ada.get("/billing/team/t3/plans")
		mustContain(t, r.body, "Choose Pro", "14-day free trial", "Opens Fake&#39;s secure page")
		r = ada.post("/billing/team/t3/checkout", "", url.Values{"plan": {"pro"}, "interval": {"year"}, "seats": {"3"}})
		wantStatus(t, r, http.StatusSeeOther)
		loc := r.header.Get("Location")
		if !strings.HasPrefix(loc, "https://fake.tally.test/checkout/") {
			t.Fatalf("checkout redirect: %q", loc)
		}
		id := loc[strings.LastIndexByte(loc, '/')+1:]
		if err := w.fake.CompleteCheckout(id); err != nil {
			t.Fatal(err)
		}
		r = ada.get("/billing/team/t3/return?session_id=" + id)
		wantStatus(t, r, http.StatusSeeOther)
		if sub := w.current(tally.Ref("team", "t3")); sub.Plan != "pro" || sub.Quantity != 3 {
			t.Fatalf("after checkout: %+v", sub)
		}
	})
	t.Run("native", func(t *testing.T) {
		w := newWorld(t, portal.WithMode(portal.Native))
		ref := tally.Ref("team", "t3")
		if _, err := w.svc.Checkout(ctx, ref, tally.CheckoutRequest{Plan: "pro", SuccessURL: "https://x.test/"}); err != nil {
			t.Fatal(err)
		}
		ada := w.as("ada")
		r := ada.get("/billing/team/t3/plans")
		mustContain(t, r.body, "Start Pro")
		if strings.Contains(r.body, "Choose Pro") {
			t.Error("native mode with a card on file still sends new subscribers to checkout")
		}
		r = ada.post("/billing/team/t3/checkout", "", url.Values{"plan": {"pro"}, "seats": {"2"}})
		wantStatus(t, r, http.StatusSeeOther)
		if loc := r.header.Get("Location"); loc != "/billing/team/t3?flash=subscribed" {
			t.Fatalf("native subscribe redirect: %q", loc)
		}
		if w.current(ref).Plan != "pro" {
			t.Fatal("native subscribe made no subscription")
		}
		if strings.Contains(ada.get("/billing/team/t3").body, "billing portal") {
			t.Error("native mode shows the provider portal footer")
		}
	})
}

var nonceRE = regexp.MustCompile(`'nonce-([^']+)'`)

func TestEveryResponseHasStrictCSPAndNoncedScripts(t *testing.T) {
	w := newWorld(t)
	w.subscribe(tally.Ref("team", "t1"), "pro", tally.Seats(4), tally.SkipTrial())
	ada := w.as("ada")
	paths := []string{
		"/billing/team/t1", "/billing/team/t1/plans", "/billing/team/t1/plans?interval=year",
		"/billing/team/t1/invoices", "/billing/team/t1/details", "/billing/team/t1/cancel",
		"/billing/team/t1/preview?plan=business", "/billing/team/t1/preview?seats=6", "/billing/team/t2",
		"/billing/team/t1/nope", "/billing/assets/portal.css",
	}
	for _, p := range paths {
		r := ada.get(p)
		csp := r.header.Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'self'", "script-src 'self' 'nonce-", "style-src 'self' 'nonce-", "object-src 'none'", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("%s: CSP %q lacks %q", p, csp, want)
			}
		}
		for _, bad := range []string{"unsafe-inline", "unsafe-eval", "*"} {
			if strings.Contains(csp, bad) {
				t.Errorf("%s: CSP allows %s: %q", p, bad, csp)
			}
		}
		if !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") || r.status != http.StatusOK {
			continue
		}
		m := nonceRE.FindStringSubmatch(csp)
		if m == nil {
			t.Fatalf("%s: no nonce in %q", p, csp)
		}
		scripts := regexp.MustCompile(`<script[^>]*>`).FindAllString(r.body, -1)
		if len(scripts) != 2 {
			t.Errorf("%s: %d script tags, want the portal script and @alpinejs/csp", p, len(scripts))
		}
		for _, s := range scripts {
			if !strings.Contains(s, `nonce="`+m[1]+`"`) || !strings.Contains(s, ` src="/billing/assets/`) {
				t.Errorf("%s: script without this response's nonce or a same-origin src: %s", p, s)
			}
		}
		for _, re := range []*regexp.Regexp{regexp.MustCompile(`\sstyle=`), regexp.MustCompile(`\son[a-z]+=`), regexp.MustCompile(`<style`), regexp.MustCompile(`javascript:`)} {
			if loc := re.FindStringIndex(r.body); loc != nil {
				t.Errorf("%s: inline %q at %q", p, re.String(), r.body[max(0, loc[0]-60):min(len(r.body), loc[1]+60)])
			}
		}
		if !strings.Contains(r.body, `src="/billing/assets/alpine/alpine-csp.`) {
			t.Errorf("%s: does not load the @alpinejs/csp build", p)
		}
	}
	js := ada.get("/billing/assets/portal.js")
	wantStatus(t, js, http.StatusOK)
	mustContain(t, js.body, `Alpine.data("tallyModal"`, `Alpine.data("tallySeats"`, `Alpine.data("tallyInterval"`)
	if strings.Contains(js.body, "eval(") || strings.Contains(js.body, "new Function") {
		t.Error("portal.js evaluates strings")
	}
	alpineJS := regexp.MustCompile(`src="(/billing/assets/alpine/[^"?]+)`).FindStringSubmatch(ada.last)
	if alpineJS == nil {
		t.Fatal("no alpine script")
	}
	a := ada.get(alpineJS[1])
	wantStatus(t, a, http.StatusOK)
	mustContain(t, a.body, "@alpinejs/csp")
}

func TestCSRFIsRequiredOnEveryPost(t *testing.T) {
	w := newWorld(t)
	ref := tally.Ref("team", "t1")
	w.subscribe(ref, "pro", tally.Seats(3), tally.SkipTrial())
	ada := w.as("ada")
	ada.get("/billing/team/t1")
	for _, path := range []string{"cancel", "swap", "seats", "checkout", "provider-portal"} {
		p := "/billing/team/t1/" + path
		wantStatus(t, ada.do(http.MethodPost, p, url.Values{"plan": {"business"}, "seats": {"4"}}), http.StatusForbidden)
		wantStatus(t, ada.do(http.MethodPost, p, url.Values{"_csrf": {"forged"}, "plan": {"business"}, "seats": {"4"}}), http.StatusForbidden)
	}
	stranger := w.as("ada")
	stolen := csrfRE.FindStringSubmatch(ada.last)[1]
	wantStatus(t, stranger.do(http.MethodPost, "/billing/team/t1/cancel", url.Values{"_csrf": {stolen}}), http.StatusForbidden)
	if sub := w.current(ref); sub.CancelAtPeriodEnd || sub.Plan != "pro" || sub.Quantity != 3 {
		t.Fatalf("a request without a valid token changed billing: %+v", sub)
	}
	wantStatus(t, ada.post("/billing/team/t1/cancel", "", nil), http.StatusSeeOther)
	if !w.current(ref).CancelAtPeriodEnd {
		t.Fatal("a valid token did not cancel")
	}
}

func TestAuthorizationFailsClosed(t *testing.T) {
	w := newWorld(t, portal.WithReceiptRenderer(func(context.Context, tally.Billable, tally.Invoice) ([]byte, error) {
		return []byte("%PDF-1.4"), nil
	}))
	t1, t2 := tally.Ref("team", "t1"), tally.Ref("team", "t2")
	w.subscribe(t1, "pro", tally.Seats(3), tally.SkipTrial())
	w.subscribe(t2, "pro", tally.Seats(5), tally.SkipTrial())
	invs, _, _ := w.svc.Invoices(ctx, t2, 10, 0)
	if len(invs) == 0 {
		t.Fatal("no invoice for t2")
	}

	bob, ada := w.as("bob"), w.as("ada")
	bob.get("/billing/team/t2")
	for _, p := range []string{"", "/plans", "/invoices", "/details", "/cancel", "/preview?plan=business", "/receipt/" + invs[0].ID} {
		wantStatus(t, ada.get("/billing/team/t2"+p), http.StatusForbidden)
	}
	ada.get("/billing/team/t1")
	for _, p := range []string{"/cancel", "/swap", "/seats", "/resume", "/checkout", "/provider-portal"} {
		r := ada.post("/billing/team/t2"+p, "", url.Values{"plan": {"business"}, "seats": {"9"}})
		wantStatus(t, r, http.StatusForbidden)
	}
	if sub := w.current(t2); sub.CancelAtPeriodEnd || sub.Plan != "pro" || sub.Quantity != 5 {
		t.Fatalf("user A changed team B's billing: %+v", sub)
	}
	if strings.Contains(ada.get("/billing/team/t1").body, "Granite Peak") {
		t.Error("the entity switcher lists a team the user cannot manage")
	}
	wantStatus(t, ada.get("/billing/team/t1/receipt/"+invs[0].ID), http.StatusNotFound)
	wantStatus(t, w.as("").get("/billing/team/t1"), http.StatusForbidden)
	wantStatus(t, ada.get("/billing/bakery/b1"), http.StatusNotFound)
	wantStatus(t, ada.get("/billing/team/missing"), http.StatusForbidden)

	limited := newWorld(t, portal.WithKinds("user"))
	wantStatus(t, limited.as("ada").get("/billing/team/t1"), http.StatusNotFound)
	wantStatus(t, limited.as("ada").get("/billing/user/ada"), http.StatusOK)
}

func TestProgressiveFormFlows(t *testing.T) {
	w := newWorld(t)
	ref := tally.Ref("team", "t1")
	w.subscribe(ref, "pro", tally.Seats(3), tally.SkipTrial())
	ada := w.as("ada")

	r := ada.get("/billing/team/t1/plans")
	wantStatus(t, r, http.StatusOK)
	mustContain(t, r.body, "Starter is unavailable. You have 62 active listings; Starter allows 40", "Not available",
		"Upgrade to Business", "Your plan", "Popular", "Yearly saves 2 months", "Adjust seats", `name="seats"`, "Active listings", "Unlimited")

	r = ada.get("/billing/team/t1/preview?plan=starter")
	wantStatus(t, r, http.StatusUnprocessableEntity)
	r = ada.get("/billing/team/t1/preview?plan=business&interval=month")
	wantStatus(t, r, http.StatusOK)
	mustContain(t, r.body, "Upgrade Pro → Business", "Charged today", "Confirm and pay", `action="/billing/team/t1/swap"`,
		"Charged to •••• 4242 · no card details are entered here")
	r = ada.post("/billing/team/t1/swap", "", url.Values{"plan": {"business"}, "interval": {"month"}, "seats": {"3"}})
	wantStatus(t, r, http.StatusSeeOther)
	if loc := r.header.Get("Location"); loc != "/billing/team/t1?flash=changed" {
		t.Fatalf("swap redirect %q", loc)
	}
	if sub := w.current(ref); sub.Plan != "business" {
		t.Fatalf("swap: %+v", sub)
	}
	mustContain(t, ada.get("/billing/team/t1?flash=changed").body, "Your plan was changed.")

	r = ada.get("/billing/team/t1/preview?seats=8")
	mustContain(t, r.body, "Change seats 3 → 8", `action="/billing/team/t1/seats"`)
	wantStatus(t, ada.post("/billing/team/t1/seats", "", url.Values{"seats": {"8"}}), http.StatusSeeOther)
	if q := w.current(ref).Quantity; q != 8 {
		t.Fatalf("seats = %d", q)
	}
	wantStatus(t, ada.post("/billing/team/t1/seats", "", url.Values{"seats": {"99"}}), http.StatusUnprocessableEntity)

	r = ada.get("/billing/team/t1/cancel")
	wantStatus(t, r, http.StatusOK)
	mustContain(t, r.body, "Cancel your Business subscription", "You keep full access until", "Cancel at period end")
	hiddenCancel := regexp.MustCompile(`<div[^>]*data-name="cancel"[^>]*\shidden[\s>]`)
	if hiddenCancel.MatchString(r.body) {
		t.Error("GET /cancel renders the cancel modal hidden; it must work without JavaScript")
	}
	if !hiddenCancel.MatchString(ada.get("/billing/team/t1").body) {
		t.Error("the overview renders the cancel modal open")
	}
	wantStatus(t, ada.post("/billing/team/t1/cancel", "", nil), http.StatusSeeOther)
	if sub := w.current(ref); !sub.OnGracePeriod(w.clock.Now()) {
		t.Fatal("cancel did not put the subscription on its grace period")
	}
	r = ada.get("/billing/team/t1/resume")
	mustContain(t, r.body, "Resume Business?", "resuming costs $0.00 today")
	wantStatus(t, ada.post("/billing/team/t1/resume", "", nil), http.StatusSeeOther)
	if w.current(ref).CancelAtPeriodEnd {
		t.Fatal("resume did not undo the cancellation")
	}
	wantStatus(t, ada.post("/billing/team/t1/resume", "", nil), http.StatusConflict)

	r = ada.post("/billing/team/t1/provider-portal", "/billing/team/t1", nil)
	wantStatus(t, r, http.StatusSeeOther)
	if !strings.HasPrefix(r.header.Get("Location"), "https://fake.tally.test/portal/") {
		t.Fatalf("provider portal: %q", r.header.Get("Location"))
	}
	wantStatus(t, ada.post("/billing/team/t1/checkout", "/billing/team/t1", url.Values{"plan": {"pro"}}), http.StatusConflict)
	wantStatus(t, ada.get("/billing/team/t1/swap"), http.StatusMethodNotAllowed)
}

func TestSCAHandsOffToTheProvider(t *testing.T) {
	w := newWorld(t, portal.WithMode(portal.Native))
	ref := tally.Ref("team", "t3")
	if _, err := w.svc.Checkout(ctx, ref, tally.CheckoutRequest{Plan: "business", SuccessURL: "https://x.test/"}); err != nil {
		t.Fatal(err)
	}
	w.fake.RequireAction()
	ada := w.as("ada")
	r := ada.post("/billing/team/t3/checkout", "/billing/team/t3/plans", url.Values{"plan": {"business"}, "seats": {"2"}})
	wantStatus(t, r, http.StatusAccepted)
	mustContain(t, r.body, "Your bank needs to confirm this payment", `href="https://fake.tally.test/invoices/`, "Confirm payment")
	if regexp.MustCompile(`class="btn btn-primary[^"]*" href="https://`).MatchString(r.body) {
		t.Error("the SCA hand-off is a filled button")
	}
}

func TestInvoicesAndReceipts(t *testing.T) {
	var rendered []string
	w := newWorld(t, portal.WithReceiptRenderer(func(_ context.Context, b tally.Billable, inv tally.Invoice) ([]byte, error) {
		rendered = append(rendered, b.BillingName()+" "+inv.Number)
		return []byte("%PDF-1.4 receipt"), nil
	}))
	ref := tally.Ref("team", "t1")
	ada := w.as("ada")
	r := ada.get("/billing/team/t1/invoices")
	mustContain(t, r.body, "No invoices yet", "ap@northside.test")

	w.subscribe(ref, "pro", tally.Seats(3), tally.SkipTrial())
	invs, _, _ := w.svc.Invoices(ctx, ref, 10, 0)
	if len(invs) != 1 {
		t.Fatalf("%d invoices", len(invs))
	}
	r = ada.get("/billing/team/t1/invoices")
	mustContain(t, r.body, invs[0].Number, "Paid", "$36.00", "Receipt", `href="https://fake.tally.test/invoices/`+invs[0].ProviderID+`.pdf"`, "Showing 1 of 1 invoices")
	mustContain(t, ada.get("/billing/team/t1").body, `<span class="count mono">1</span>`)
	r = ada.get("/billing/team/t1/receipt/" + invs[0].ID)
	wantStatus(t, r, http.StatusOK)
	if r.header.Get("Content-Type") != "application/pdf" || r.body != "%PDF-1.4 receipt" || len(rendered) != 1 {
		t.Fatalf("receipt: %q %q %v", r.header.Get("Content-Type"), r.body, rendered)
	}
	wantStatus(t, ada.get("/billing/team/t1/receipt/nope"), http.StatusNotFound)
	mustContain(t, ada.get("/billing/team/t1/invoices?status=open").body, "No invoices match this filter.")

	plain := newWorld(t)
	plain.subscribe(ref, "pro", tally.Seats(3), tally.SkipTrial())
	pinvs, _, _ := plain.svc.Invoices(ctx, ref, 10, 0)
	if strings.Contains(plain.as("ada").get("/billing/team/t1/invoices").body, "Receipt<") {
		t.Error("a receipt link without a renderer")
	}
	wantStatus(t, plain.as("ada").get("/billing/team/t1/receipt/"+pinvs[0].ID), http.StatusNotFound)
}

func TestRedirectsAndMountBase(t *testing.T) {
	w := newWorld(t)
	ada := w.as("ada")
	r := ada.get("/billing/")
	wantStatus(t, r, http.StatusSeeOther)
	if loc := r.header.Get("Location"); loc != "/billing/team/t1" {
		t.Fatalf("root redirect %q", loc)
	}
	r = ada.get("/billing/user")
	if loc := r.header.Get("Location"); loc != "/billing/user/ada" {
		t.Fatalf("kind redirect %q", loc)
	}
	wantStatus(t, w.as("nobody").get("/billing/"), http.StatusNotFound)
	body := ada.get("/billing/team/t1").body
	mustContain(t, body, `href="/billing/team/t3"`, "Lakeshore Realty", `href="/billing/assets/portal.css?v=`)

	direct := httptest.NewServer(signIn(w.p))
	t.Cleanup(direct.Close)
	c := w.as("ada")
	c.base = direct.URL
	mustContain(t, c.get("/team/t1").body, `href="/team/t1/plans"`, `src="/assets/portal.js?v=`)
}

func TestThemeAccentIsOneCustomProperty(t *testing.T) {
	w := newWorld(t, portal.WithTheme(portal.Theme{Accent: "#0f766e", Scheme: "dark"}))
	ada := w.as("ada")
	body := ada.get("/billing/team/t1").body
	mustContain(t, body, `data-theme="dark"`, `href="/billing/assets/theme.css?v=`)
	css := ada.get("/billing/assets/theme.css").body
	mustContain(t, css, "--tally-accent:light-dark(#0f766e,#0f766e)", "--tally-on-accent:light-dark(#ffffff,#ffffff)")
	if strings.Contains(newWorld(t).as("ada").get("/billing/team/t1").body, "theme.css") {
		t.Error("the default monochrome theme links an override")
	}
	for _, bad := range []portal.Theme{{Accent: "red"}, {Accent: "#12345"}, {Accent: "#000;}body{x"}, {Scheme: "sepia"}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("theme %+v was accepted", bad)
				}
			}()
			portal.New(w.svc, portal.WithTheme(bad))
		}()
	}
	light := newWorld(t, portal.WithTheme(portal.Theme{Accent: "#fde68a"}))
	mustContain(t, light.as("ada").get("/billing/assets/theme.css").body, "--tally-on-accent:light-dark(#18181b,#18181b)")
}

func TestHTTPSPublicURLMakesTheCSRFCookieSecure(t *testing.T) {
	r := newWorld(t, portal.WithPublicURL("https://app.example.com/billing")).as("ada").get("/billing/team/t1")
	wantStatus(t, r, http.StatusOK)
	if ck := r.header.Get("Set-Cookie"); !strings.Contains(ck, "tally_csrf=") || !strings.Contains(ck, "Secure") || !strings.Contains(ck, "HttpOnly") {
		t.Fatalf("CSRF cookie: %q", ck)
	}
	if ck := newWorld(t).as("ada").get("/billing/team/t1").header.Get("Set-Cookie"); strings.Contains(ck, "Secure") {
		t.Fatalf("plain-HTTP CSRF cookie is Secure, so browsers would never send it back: %q", ck)
	}
}
