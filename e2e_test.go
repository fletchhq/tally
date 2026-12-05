package tally_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/tallytest"
)

var ctx = context.Background()

type eventLog struct {
	mu  sync.Mutex
	all []tally.DomainEvent
}

func (l *eventLog) listen(_ context.Context, tx any, e tally.DomainEvent) error {
	if tx == nil {
		return errors.New("listener got no transaction")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, e)
	return nil
}

func (l *eventLog) count(name string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, e := range l.all {
		if e.EventName() == name {
			n++
		}
	}
	return n
}

type env struct {
	t      *testing.T
	clock  *tallytest.Clock
	fake   *tallytest.FakeProvider
	store  *tallytest.MemoryStore
	people *tallytest.Billables
	log    *eventLog
	svc    *tally.Service
}

var denver, _ = time.LoadLocation("America/Denver")

func newEnv(t *testing.T, c *tally.Catalog, opts ...tally.Option) *env {
	t.Helper()
	e := &env{t: t, clock: tallytest.NewClock(time.Date(2027, 1, 5, 16, 0, 0, 0, time.UTC)),
		store: tallytest.NewMemoryStore(), people: &tallytest.Billables{}, log: &eventLog{}}
	e.fake = tallytest.NewFakeProvider(e.clock)
	e.people.Add(
		tallytest.Billable{Ref: tally.Ref("user", "1"), Email: "agent@homelytics.test", Name: "Agent One", Locale: "en", TimeZone: denver},
		tallytest.Billable{Ref: tally.Ref("user", "2"), Email: "two@homelytics.test", Name: "Agent Two"},
		tallytest.Billable{Ref: tally.Ref("user", "3"), Email: "three@homelytics.test", Name: "Agent Three"},
		tallytest.Billable{Ref: tally.Ref("team", "9"), Email: "team@homelytics.test", Name: "Team Nine"},
	)
	e.svc = e.service(c, opts...)
	if _, err := e.svc.SyncCatalog(ctx, false); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) service(c *tally.Catalog, opts ...tally.Option) *tally.Service {
	base := []tally.Option{
		tally.WithCatalog(c), tally.WithClock(e.clock.Now), tally.WithListener(e.log.listen),
		tally.WithKinds(tally.Kind("user", e.people.Resolve), tally.Kind("team", e.people.Resolve)),
	}
	return tally.New(e.fake, e.store, append(base, opts...)...)
}

func (e *env) deliver() {
	e.t.Helper()
	if err := e.fake.Deliver(e.svc.WebhookHandler()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) current(ref tally.BillableRef) tally.Subscription {
	e.t.Helper()
	s, err := e.svc.Current(ctx, ref, "")
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) subscribed(ref tally.BillableRef) bool {
	e.t.Helper()
	ok, err := e.svc.Subscribed(ctx, ref)
	if err != nil {
		e.t.Fatal(err)
	}
	return ok
}

// homelyticsCatalog is Homelytics' plans. The launch catalog has the v1
// prices only; the later one raises Seller to $59 as v2 and keeps v1 for
// grandfathered subscribers.
func homelyticsCatalog(raised bool) *tally.Catalog {
	seller := []tally.PlanOption{tally.TrialDays(14), tally.Features("seller_tools"), tally.Limit("active_listings", 40),
		tally.Monthly(tally.USD(4900), tally.Version(1)), tally.Yearly(tally.USD(49000), tally.Version(1))}
	if raised {
		seller = append(seller, tally.Monthly(tally.USD(5900), tally.Version(2)), tally.Yearly(tally.USD(59000), tally.Version(2)))
	}
	return tally.NewCatalog(
		tally.Plan("seller", "Seller agent", seller...),
		tally.Plan("buyer", "Buyer agent", tally.TrialDays(14), tally.Features("buyer_tours"),
			tally.Monthly(tally.USD(1900)), tally.Yearly(tally.USD(19000))),
		tally.Plan("both", "Seller + Buyer", tally.TrialDays(14), tally.Features("seller_tools", "buyer_tours"),
			tally.Limit("active_listings", 40), tally.Monthly(tally.USD(5900)), tally.Yearly(tally.USD(59000)), tally.Popular()),
	)
}

func refFromHeader(r *http.Request) (tally.BillableRef, bool) {
	ref, err := tally.ParseBillableRef(r.Header.Get("X-Billable"))
	return ref, err == nil
}

func status(h http.Handler, ref string) int {
	r := httptest.NewRequest(http.MethodGet, "/listings", nil)
	if ref != "" {
		r.Header.Set("X-Billable", ref)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// TestHomelyticsFlow walks Homelytics' Q136 lifecycle: 14-day card trial
// ending at the end of day 14 in the agent's time zone, conversion,
// a failed renewal with a 7-day past-due allowance, recovery, cancel and
// resume on the grace period, and the end of the subscription.
func TestHomelyticsFlow(t *testing.T) {
	e := newEnv(t, homelyticsCatalog(false), tally.WithPastDuePolicy(tally.PastDueAllowFor(7*24*time.Hour)))
	agent := tally.Ref("user", "1")

	r, err := e.svc.Checkout(ctx, agent, tally.CheckoutRequest{Plan: "seller", SuccessURL: "https://homelytics.test/welcome?session={CHECKOUT_SESSION_ID}"})
	if err != nil || r.URL == "" {
		t.Fatalf("Checkout = %+v, %v", r, err)
	}
	if err := e.fake.CompleteCheckout(r.ID); err != nil {
		t.Fatal(err)
	}
	sub, err := e.svc.SyncCheckout(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantTrialEnd := time.Date(2027, 1, 19, 23, 59, 59, 0, denver)
	if sub.Status != tally.StatusTrialing || !sub.TrialEndsAt.Equal(wantTrialEnd) || sub.Plan != "seller" || sub.Billable != agent {
		t.Fatalf("after checkout %+v; want trialing seller until %s", sub, wantTrialEnd)
	}
	e.deliver()
	if n := e.log.count("subscription.started"); n != 1 {
		t.Fatalf("started fired %d times after SyncCheckout and the webhooks", n)
	}
	if b, _ := e.svc.Banner(ctx, agent); b == nil || b.Tone != tally.BannerTrialing || !b.EndsAt.Equal(wantTrialEnd) {
		t.Fatalf("trial banner = %+v", b)
	}
	if can, _ := e.svc.Can(ctx, agent, "seller_tools"); !can {
		t.Fatal("trialing seller cannot use seller tools")
	}
	if can, _ := e.svc.Can(ctx, agent, "buyer_tours"); can {
		t.Fatal("seller can use buyer tours")
	}
	if n, _ := e.svc.Limit(ctx, agent, "active_listings"); n != 40 {
		t.Fatalf("listing limit %d, want 40", n)
	}

	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	sellerOnly := tally.RequireFeature(e.svc, refFromHeader, "seller_tools", nil)(ok)
	buyerOnly := tally.RequireFeature(e.svc, refFromHeader, "buyer_tours", nil)(ok)
	planOnly := tally.RequirePlan(e.svc, refFromHeader, "seller", nil)(ok)
	if status(sellerOnly, "user:1") != 200 || status(buyerOnly, "user:1") != 402 || status(sellerOnly, "") != 402 ||
		status(sellerOnly, "user:2") != 402 || status(planOnly, "user:1") != 200 {
		t.Fatal("feature middleware let the wrong requests through")
	}

	e.fake.Advance(12 * 24 * time.Hour)
	e.deliver()
	if e.log.count("subscription.trial_will_end") != 1 {
		t.Fatal("no trial_will_end reminder")
	}

	e.fake.AdvanceTo(wantTrialEnd.Add(time.Hour))
	e.deliver()
	sub = e.current(agent)
	invs, _, _ := e.svc.Invoices(ctx, agent, 10, 0)
	if sub.Status != tally.StatusActive || len(invs) != 1 || invs[0].AmountPaid != tally.USD(4900) || e.log.count("invoice.paid") != 1 {
		t.Fatalf("after trial: %s, invoices %+v", sub.Status, invs)
	}

	e.fake.DeclineNext()
	e.fake.AdvanceTo(sub.CurrentPeriodEnd.Add(time.Hour))
	e.deliver()
	sub = e.current(agent)
	if sub.Status != tally.StatusPastDue || e.log.count("subscription.payment_failed") != 1 || e.log.count("invoice.payment_failed") != 1 {
		t.Fatalf("after declined renewal: %s, %d payment_failed", sub.Status, e.log.count("subscription.payment_failed"))
	}
	b, _ := e.svc.Banner(ctx, agent)
	if b == nil || b.Tone != tally.BannerPastDue || b.ActionURL == "" || !b.EndsAt.Equal(sub.PastDueSince.Add(7*24*time.Hour)) {
		t.Fatalf("past due banner = %+v", b)
	}
	if !e.subscribed(agent) {
		t.Fatal("past due within the 7-day allowance lost access")
	}
	e.fake.Advance(8 * 24 * time.Hour)
	e.deliver()
	if e.subscribed(agent) {
		t.Fatal("past due beyond the 7-day allowance kept access")
	}
	if status(sellerOnly, "user:1") != 402 {
		t.Fatal("middleware let a lapsed past-due subscriber through")
	}

	if err := e.fake.PayOpenInvoices(sub.ProviderID); err != nil {
		t.Fatal(err)
	}
	e.deliver()
	if sub = e.current(agent); sub.Status != tally.StatusActive || !sub.PastDueSince.IsZero() || !e.subscribed(agent) {
		t.Fatalf("after recovery %+v", sub)
	}

	if sub, err = e.svc.Cancel(ctx, agent); err != nil || !sub.OnGracePeriod(e.clock.Now()) {
		t.Fatalf("Cancel = %+v, %v", sub, err)
	}
	e.deliver()
	if b, _ := e.svc.Banner(ctx, agent); b == nil || b.Tone != tally.BannerGracePeriod || !e.subscribed(agent) {
		t.Fatalf("grace banner %+v", b)
	}
	if _, err := e.svc.Resume(ctx, agent); err != nil {
		t.Fatal(err)
	}
	if sub, err = e.svc.Cancel(ctx, agent); err != nil {
		t.Fatal(err)
	}
	e.deliver()
	if e.log.count("subscription.canceled") != 2 || e.log.count("subscription.resumed") != 1 {
		t.Fatalf("canceled %d, resumed %d", e.log.count("subscription.canceled"), e.log.count("subscription.resumed"))
	}

	e.fake.AdvanceTo(sub.EndsAt.Add(time.Hour))
	e.deliver()
	subs, _ := e.svc.Subscriptions(ctx, agent)
	if subs[0].Status != tally.StatusCanceled || e.log.count("subscription.ended") != 1 || e.subscribed(agent) {
		t.Fatalf("after the grace period %+v", subs[0])
	}
	if b, _ := e.svc.Banner(ctx, agent); b != nil {
		t.Fatalf("banner after the end: %+v", b)
	}
	if _, err := e.svc.Current(ctx, agent, ""); !errors.Is(err, tally.ErrNoSubscription) {
		t.Fatalf("Current after the end: %v", err)
	}
}

// TestLaunchPriceGrandfathering raises the Seller price to v2 and checks
// that a launch subscriber keeps renewing at v1 while new subscribers pay v2.
func TestLaunchPriceGrandfathering(t *testing.T) {
	e := newEnv(t, homelyticsCatalog(false))
	early, late := tally.Ref("user", "2"), tally.Ref("user", "3")
	if _, err := e.svc.Subscribe(ctx, early, "seller", tally.SkipTrial()); err != nil {
		t.Fatal(err)
	}

	e.svc = e.service(homelyticsCatalog(true))
	plan, err := e.svc.SyncCatalog(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]tally.SyncActionKind{}
	for _, a := range plan.Actions {
		kinds[a.LookupKey] = a.Kind
	}
	if kinds["seller.monthly.v1"] != tally.SyncKeep || kinds["seller.monthly.v2"] != tally.SyncCreate {
		t.Fatalf("sync actions %v", kinds)
	}

	sub, err := e.svc.Subscribe(ctx, late, "seller", tally.SkipTrial())
	if err != nil || sub.Items[0].PriceLookupKey != "seller.monthly.v2" {
		t.Fatalf("new subscriber got %+v, %v", sub.Items, err)
	}
	e.fake.Advance(31 * 24 * time.Hour)
	e.deliver()

	paid := func(ref tally.BillableRef) []int64 {
		invs, _, _ := e.svc.Invoices(ctx, ref, 10, 0)
		var out []int64
		for _, in := range invs {
			out = append(out, in.AmountPaid.Amount)
		}
		return out
	}
	if got := paid(early); !slices.Equal(got, []int64{4900, 4900}) {
		t.Fatalf("launch subscriber paid %v, want two $49 invoices", got)
	}
	if got := paid(late); !slices.Equal(got, []int64{5900, 5900}) {
		t.Fatalf("new subscriber paid %v, want two $59 invoices", got)
	}
	cur := e.current(early)
	if cur.Plan != "seller" || cur.Items[0].PriceLookupKey != "seller.monthly.v1" {
		t.Fatalf("launch subscriber now %+v", cur)
	}
	if can, _ := e.svc.Can(ctx, early, "seller_tools"); !can {
		t.Fatal("grandfathered price lost its features")
	}
}

type comparable struct {
	subs     map[string]tally.Subscription
	invoices map[string]tally.Invoice
}

func snapshot(t *testing.T, st tally.Store) comparable {
	t.Helper()
	subs, _, err := st.ListSubscriptions(ctx, tally.SubscriptionQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	out := comparable{subs: map[string]tally.Subscription{}, invoices: map[string]tally.Invoice{}}
	for _, s := range subs {
		s.ID, s.UpdatedAt = "", time.Time{}
		for i := range s.Items {
			s.Items[i].ID = ""
		}
		out.subs[s.ProviderID] = s
	}
	invs, _, err := st.ListInvoices(ctx, tally.InvoiceQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range invs {
		in.ID, in.SubscriptionID = "", ""
		out.invoices[in.ProviderID] = in
	}
	return out
}

// TestWebhookReplayShuffled delivers every event of a busy history three
// times in random order to a fresh mirror and checks it ends in the same
// state as the mirror that saw them once, in order.
func TestWebhookReplayShuffled(t *testing.T) {
	e := newEnv(t, homelyticsCatalog(false))
	u1, u2, team := tally.Ref("user", "1"), tally.Ref("user", "2"), tally.Ref("team", "9")

	r, err := e.svc.Checkout(ctx, u1, tally.CheckoutRequest{Plan: "seller", SuccessURL: "https://h.test/ok"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.fake.CompleteCheckout(r.ID); err != nil {
		t.Fatal(err)
	}
	e.deliver()
	if _, err := e.svc.Subscribe(ctx, u2, "buyer", tally.SkipTrial()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Subscribe(ctx, team, "both", tally.Billed(tally.IntervalYear), tally.SkipTrial()); err != nil {
		t.Fatal(err)
	}
	e.deliver()
	if _, err := e.svc.Swap(ctx, u2, "both", tally.ProrateNow()); err != nil {
		t.Fatal(err)
	}
	e.fake.DeclineNext()
	e.fake.Advance(15 * 24 * time.Hour)
	e.deliver()
	if s := e.current(u1); s.Status != tally.StatusPastDue {
		t.Fatalf("u1 is %s, want past_due", s.Status)
	}
	if err := e.fake.PayOpenInvoices(e.current(u1).ProviderID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Cancel(ctx, u2); err != nil {
		t.Fatal(err)
	}
	e.fake.Advance(40 * 24 * time.Hour)
	e.deliver()

	want := snapshot(t, e.store)
	if len(want.subs) != 3 || len(want.invoices) < 5 {
		t.Fatalf("history too small: %d subscriptions, %d invoices", len(want.subs), len(want.invoices))
	}

	events := e.fake.Events()
	fresh := tallytest.NewMemoryStore()
	customers, _, _ := e.store.ListCustomers(ctx, tally.CustomerQuery{Limit: 100})
	for _, c := range customers {
		if err := fresh.SaveCustomer(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}
	replay := tally.New(e.fake, fresh, tally.WithCatalog(homelyticsCatalog(false)), tally.WithClock(e.clock.Now),
		tally.WithKinds(tally.Kind("user", e.people.Resolve), tally.Kind("team", e.people.Resolve)))
	var deliveries []tallytest.FakeEvent
	for range 3 {
		deliveries = append(deliveries, events...)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	rng.Shuffle(len(deliveries), func(i, j int) { deliveries[i], deliveries[j] = deliveries[j], deliveries[i] })
	h := replay.WebhookHandler()
	for _, ev := range deliveries {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, e.fake.Request(ev))
		if w.Code != http.StatusOK {
			t.Fatalf("delivery of %s: %d %s", ev.ID, w.Code, w.Body)
		}
	}

	got := snapshot(t, fresh)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("shuffled replay diverged\n got %+v\nwant %+v", got, want)
	}
	logged, total, _ := fresh.ListWebhookEvents(ctx, tally.WebhookEventQuery{Limit: 1000})
	if total != len(events) {
		t.Fatalf("logged %d events for %d distinct ones", total, len(events))
	}
	for _, ev := range logged {
		if ev.ProcessedAt.IsZero() || ev.Attempts != 1 || ev.LastError != "" {
			t.Fatalf("event %s %s: processed %v, attempts %d, error %q", ev.EventID, ev.Type, ev.ProcessedAt, ev.Attempts, ev.LastError)
		}
	}
}
