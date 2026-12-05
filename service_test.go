package tally_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/tallytest"
)

func teamCatalog() *tally.Catalog {
	return tally.NewCatalog(
		tally.Plan("starter", "Starter", tally.Monthly(tally.USD(1000)), tally.Features("reports")),
		tally.Plan("team", "Team", tally.PerSeat(), tally.MinSeats(2), tally.MaxSeats(10),
			tally.Monthly(tally.USD(1200)), tally.Yearly(tally.USD(12000)), tally.Features("reports", "sso")),
		tally.Plan("api", "API", tally.Monthly(tally.USD(500)),
			tally.Metered("api_calls", tally.PerUnit(tally.USD(2)), tally.Meter("api.calls"))),
	)
}

func post(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestWebhookHandlerRejects(t *testing.T) {
	e := newEnv(t, teamCatalog())
	h := e.svc.WebhookHandler()
	body := tallytest.StripeShapedEvent("evt_x", "customer.updated", tally.ObjectCustomer, "cus_x")
	if w := post(h, httptest.NewRequest(http.MethodGet, "/webhook", nil)); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", w.Code)
	}
	if w := post(h, tallytest.SignedRequest(tally.ProviderFake, "wrong", body, e.clock.Now())); w.Code != http.StatusBadRequest {
		t.Fatalf("bad signature: %d", w.Code)
	}
	if w := post(h, tallytest.SignedRequest(tally.ProviderFake, tallytest.FakeWebhookSecret, body, e.clock.Now().Add(-time.Hour))); w.Code != http.StatusBadRequest {
		t.Fatalf("stale signature: %d", w.Code)
	}
	big := []byte(`{"id":"evt_big","type":"x","pad":"` + strings.Repeat("a", tally.MaxWebhookBody) + `"}`)
	if w := post(h, tallytest.SignedRequest(tally.ProviderFake, tallytest.FakeWebhookSecret, big, e.clock.Now())); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d", w.Code)
	}
	if _, total, _ := e.store.ListWebhookEvents(ctx, tally.WebhookEventQuery{}); total != 0 {
		t.Fatalf("rejected deliveries were stored: %d", total)
	}
	if w := post(h, tallytest.SignedRequest(tally.ProviderFake, tallytest.FakeWebhookSecret, body, e.clock.Now())); w.Code != http.StatusOK {
		t.Fatalf("valid event: %d", w.Code)
	}
}

func TestWebhookDispatcher(t *testing.T) {
	var refs []tally.EventRef
	dispatch := func(_ context.Context, tx any, ref tally.EventRef) error {
		if tx == nil {
			return errors.New("no tx")
		}
		refs = append(refs, ref)
		return nil
	}
	e := newEnv(t, teamCatalog(), tally.WithDispatcher(dispatch))
	team := tally.Ref("team", "9")
	if _, err := e.svc.Subscribe(ctx, team, "starter"); err != nil {
		t.Fatal(err)
	}
	evs := e.fake.TakeEvents()
	h := e.svc.WebhookHandler()
	for range 2 {
		for _, ev := range evs {
			if w := post(h, e.fake.Request(ev)); w.Code != http.StatusOK {
				t.Fatalf("%s: %d", ev.Type, w.Code)
			}
		}
	}
	if len(refs) != len(evs) {
		t.Fatalf("dispatched %d times for %d events delivered twice", len(refs), len(evs))
	}
	pending, _, _ := e.store.ListWebhookEvents(ctx, tally.WebhookEventQuery{Unprocessed: true})
	if len(pending) != len(evs) {
		t.Fatalf("%d unprocessed, want %d: the handler processed inline", len(pending), len(evs))
	}
	for _, ref := range refs {
		if err := e.svc.ProcessWebhookEvent(ctx, ref.ID); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.ProcessWebhookEvent(ctx, ref.ID); err != nil {
			t.Fatalf("second processing: %v", err)
		}
	}
	if pending, _, _ = e.store.ListWebhookEvents(ctx, tally.WebhookEventQuery{Unprocessed: true}); len(pending) != 0 {
		t.Fatalf("%d still unprocessed", len(pending))
	}
	if err := e.svc.ReplayWebhookEvent(ctx, refs[0].ID, "ops@homelytics.test"); err != nil {
		t.Fatal(err)
	}
	ev, _ := e.store.WebhookEvent(ctx, refs[0].ID)
	if len(refs) != len(evs)+1 || ev.ReplayedBy != "ops@homelytics.test" || !ev.ProcessedAt.IsZero() {
		t.Fatalf("replay: %d dispatches, event %+v", len(refs), ev)
	}
}

type flakyProvider struct {
	*tallytest.FakeProvider
	fail atomic.Int32
}

func (f *flakyProvider) Subscription(ctx context.Context, id string) (tally.Subscription, error) {
	if f.fail.Add(-1) >= 0 {
		return tally.Subscription{}, errors.New("provider unavailable")
	}
	return f.FakeProvider.Subscription(ctx, id)
}

func TestWebhookInlineFailureRetriesAndReplays(t *testing.T) {
	e := newEnv(t, teamCatalog())
	flaky := &flakyProvider{FakeProvider: e.fake}
	e.svc = tally.New(flaky, e.store, tally.WithCatalog(teamCatalog()), tally.WithClock(e.clock.Now),
		tally.WithKinds(tally.Kind("team", e.people.Resolve)))
	team := tally.Ref("team", "9")
	b, _ := e.people.Resolve(ctx, team)
	cus, _ := e.fake.EnsureCustomer(ctx, b, "")
	c := tally.Customer{Billable: team, Provider: tally.ProviderFake, ProviderID: cus}
	if err := e.store.SaveCustomer(ctx, &c); err != nil {
		t.Fatal(err)
	}
	mappings, _ := e.store.PriceMappings(ctx, tally.ProviderFake)
	if _, err := e.fake.CreateSubscription(ctx, tally.CreateSubscription{Customer: cus, Prices: []tally.SubscriptionPrice{{PriceID: mappings[0].ProviderPriceID, Quantity: 1}}}); err != nil {
		t.Fatal(err)
	}
	evs := e.fake.TakeEvents()
	created := evs[len(evs)-1]
	flaky.fail.Store(1)
	h := e.svc.WebhookHandler()
	if w := post(h, e.fake.Request(created)); w.Code != http.StatusInternalServerError {
		t.Fatalf("failed processing answered %d, want 500 so the provider retries", w.Code)
	}
	failed, _, _ := e.store.ListWebhookEvents(ctx, tally.WebhookEventQuery{Failed: true})
	if len(failed) != 1 || failed[0].Attempts != 1 || !strings.Contains(failed[0].LastError, "provider unavailable") {
		t.Fatalf("failed events %+v", failed)
	}
	if w := post(h, e.fake.Request(created)); w.Code != http.StatusOK {
		t.Fatalf("retry: %d", w.Code)
	}
	if _, err := e.svc.Current(ctx, team, ""); err != nil {
		t.Fatalf("retried event not applied: %v", err)
	}
	if err := e.svc.ReplayWebhookEvent(ctx, failed[0].ID, "ops"); err != nil {
		t.Fatal(err)
	}
	ev, _ := e.store.WebhookEvent(ctx, failed[0].ID)
	if ev.ProcessedAt.IsZero() || ev.Attempts != 3 || ev.ReplayedBy != "ops" || ev.LastError != "" {
		t.Fatalf("after replay %+v", ev)
	}
}

func TestListenerErrorRollsBack(t *testing.T) {
	e := newEnv(t, teamCatalog(), tally.WithListener(func(context.Context, any, tally.DomainEvent) error {
		return errors.New("mailer down")
	}))
	if _, err := e.svc.Subscribe(ctx, tally.Ref("team", "9"), "starter"); err == nil || !strings.Contains(err.Error(), "mailer down") {
		t.Fatalf("Subscribe = %v", err)
	}
	if subs, _ := e.svc.Subscriptions(ctx, tally.Ref("team", "9")); len(subs) != 0 {
		t.Fatalf("subscription saved despite the listener error: %+v", subs)
	}
}

func TestSubscribeSCAAndDecline(t *testing.T) {
	e := newEnv(t, teamCatalog())
	team := tally.Ref("team", "9")
	e.fake.DeclineNext()
	if _, err := e.svc.Subscribe(ctx, team, "starter"); !errors.Is(err, tally.ErrCardDeclined) {
		t.Fatalf("declined Subscribe = %v", err)
	}
	e.fake.RequireAction()
	sub, err := e.svc.Subscribe(ctx, team, "starter")
	var ar *tally.ActionRequired
	if !errors.As(err, &ar) || ar.URL == "" || ar.SubscriptionID != sub.ProviderID || sub.Status != tally.StatusIncomplete {
		t.Fatalf("SCA Subscribe = %+v, %v", sub, err)
	}
	e.deliver()
	b, _ := e.svc.Banner(ctx, team)
	if b == nil || b.Tone != tally.BannerActionRequired || b.ActionURL != ar.URL {
		t.Fatalf("banner %+v, want action required at %s", b, ar.URL)
	}
	if ok, _ := e.svc.Subscribed(ctx, team); ok {
		t.Fatal("incomplete subscription grants access")
	}
	if err := e.fake.PayOpenInvoices(sub.ProviderID); err != nil {
		t.Fatal(err)
	}
	e.deliver()
	if s := e.current(team); s.Status != tally.StatusActive || e.log.count("subscription.started") != 1 {
		t.Fatalf("after confirmation %s, %d started", s.Status, e.log.count("subscription.started"))
	}
}

func TestSeatsSwapAndPreview(t *testing.T) {
	e := newEnv(t, teamCatalog())
	team := tally.Ref("team", "9")
	if _, err := e.svc.Subscribe(ctx, team, "team", tally.Seats(1)); !errors.Is(err, tally.ErrQuantity) {
		t.Fatalf("below MinSeats: %v", err)
	}
	sub, err := e.svc.Subscribe(ctx, team, "team", tally.Seats(3))
	if err != nil || sub.Quantity != 3 {
		t.Fatalf("Subscribe = %+v, %v", sub, err)
	}
	if _, err := e.svc.Subscribe(ctx, team, "team"); !errors.Is(err, tally.ErrAlreadySubscribed) {
		t.Fatalf("second Subscribe = %v", err)
	}
	if sub, err = e.svc.IncrementQuantity(ctx, team, 2); err != nil || sub.Quantity != 5 {
		t.Fatalf("Increment = %+v, %v", sub, err)
	}
	if _, err = e.svc.DecrementQuantity(ctx, team, 4); !errors.Is(err, tally.ErrQuantity) {
		t.Fatalf("Decrement below MinSeats = %v", err)
	}
	if _, err = e.svc.UpdateQuantity(ctx, team, 11); !errors.Is(err, tally.ErrQuantity) {
		t.Fatalf("above MaxSeats = %v", err)
	}
	e.clock.Advance(10 * 24 * time.Hour)
	pv, err := e.svc.PreviewSwap(ctx, team, "team", tally.Billed(tally.IntervalYear))
	if err != nil || len(pv.Lines) != 2 || pv.AmountDue.Amount <= 0 {
		t.Fatalf("PreviewSwap = %+v, %v", pv, err)
	}
	sub, err = e.svc.Swap(ctx, team, "starter", tally.Seats(1))
	if err != nil || sub.Plan != "starter" || sub.Quantity != 1 || e.log.count("subscription.swapped") != 1 {
		t.Fatalf("Swap = %+v, %v", sub, err)
	}
	if can, _ := e.svc.Can(ctx, team, "sso"); can {
		t.Fatal("swapped-down plan keeps sso")
	}
}

func TestKindsEligibilityAndAuthorization(t *testing.T) {
	e := newEnv(t, teamCatalog())
	listings := 45
	owner := func(ctx context.Context, ref tally.BillableRef) error {
		if ctx.Value(ownerKey{}) != ref.ID {
			return errors.New("not the owner")
		}
		return nil
	}
	e.svc = e.service(teamCatalog(), tally.WithKinds(
		tally.Kind("team", e.people.Resolve, tally.Authorize(owner), tally.Eligible(func(_ context.Context, _ tally.Billable, p *tally.PlanDef) error {
			if p.Key == "starter" && listings > 40 {
				return errors.New("you have 45 listings; Starter allows 40")
			}
			return nil
		}))))
	team := tally.Ref("team", "9")
	if _, err := e.svc.Subscribe(ctx, team, "starter"); !errors.Is(err, tally.ErrIneligible) || !strings.Contains(err.Error(), "45 listings") {
		t.Fatalf("ineligible Subscribe = %v", err)
	}
	if _, err := e.svc.Checkout(ctx, team, tally.CheckoutRequest{Plan: "starter", SuccessURL: "https://x.test"}); !errors.Is(err, tally.ErrIneligible) {
		t.Fatalf("ineligible Checkout = %v", err)
	}
	if err := e.svc.Authorize(context.WithValue(ctx, ownerKey{}, "9"), team); err != nil {
		t.Fatalf("owner refused: %v", err)
	}
	if err := e.svc.Authorize(context.WithValue(ctx, ownerKey{}, "8"), team); !errors.Is(err, tally.ErrForbidden) {
		t.Fatalf("stranger allowed: %v", err)
	}
	if err := e.svc.Authorize(ctx, tally.Ref("user", "1")); !errors.Is(err, tally.ErrForbidden) {
		t.Fatalf("kind without Authorize allowed: %v", err)
	}
	if err := e.svc.Authorize(ctx, tally.Ref("org", "1")); !errors.Is(err, tally.ErrUnknownKind) {
		t.Fatalf("unknown kind: %v", err)
	}
}

type ownerKey struct{}

func TestRefundLimits(t *testing.T) {
	e := newEnv(t, teamCatalog(), tally.WithMaxRefundAmount(tally.USD(800)))
	team := tally.Ref("team", "9")
	if _, err := e.svc.Subscribe(ctx, team, "starter"); err != nil {
		t.Fatal(err)
	}
	e.deliver()
	invs, _, _ := e.svc.Invoices(ctx, team, 10, 0)
	if len(invs) != 1 || invs[0].AmountPaid != tally.USD(1000) {
		t.Fatalf("invoices %+v", invs)
	}
	id := invs[0].ID
	for _, bad := range []tally.Money{tally.USD(900), tally.USD(0), tally.EUR(100)} {
		if _, err := e.svc.Refund(ctx, id, bad, "x", "ops"); !errors.Is(err, tally.ErrRefundTooLarge) {
			t.Fatalf("refund %v = %v", bad, err)
		}
	}
	if _, err := e.svc.Refund(ctx, id, tally.USD(700), "requested_by_customer", "ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Refund(ctx, id, tally.USD(400), "x", "ops"); !errors.Is(err, tally.ErrRefundTooLarge) {
		t.Fatalf("refund beyond what is left = %v", err)
	}
	if _, err := e.svc.Refund(ctx, id, tally.USD(300), "x", "ops"); err != nil {
		t.Fatal(err)
	}
	inv, _ := e.store.Invoice(ctx, id)
	if inv.AmountRefunded != tally.USD(1000) || e.log.count("invoice.refunded") != 2 {
		t.Fatalf("refunded %v, %d events", inv.AmountRefunded, e.log.count("invoice.refunded"))
	}
	e.deliver()
	if inv, _ = e.store.Invoice(ctx, id); inv.AmountRefunded != tally.USD(1000) {
		t.Fatalf("a later invoice webhook lost the refunded amount: %v", inv.AmountRefunded)
	}
}

func TestCompsTrialsAndExempt(t *testing.T) {
	e := newEnv(t, teamCatalog(), tally.WithExemptCheck(func(_ context.Context, ref tally.BillableRef) bool { return ref.ID == "staff" }))
	u1, u2 := tally.Ref("user", "1"), tally.Ref("user", "2")
	if _, err := e.svc.GrantComp(ctx, u1, "team", e.clock.Now().Add(30*24*time.Hour), "ops@x"); err != nil {
		t.Fatal(err)
	}
	if can, _ := e.svc.Can(ctx, u1, "sso"); !can || e.log.count("subscription.comped") != 1 {
		t.Fatal("comp grants nothing")
	}
	if m, _ := e.store.Metrics(ctx, tally.MetricsQuery{Now: e.clock.Now()}); m.Comped != 1 || m.MRR.Amount != 0 {
		t.Fatalf("metrics with a comp %+v", m)
	}
	if _, err := e.svc.CancelNow(ctx, u1); err != nil {
		t.Fatal(err)
	}
	if ok, _ := e.svc.Subscribed(ctx, u1); ok {
		t.Fatal("ended comp still grants access")
	}

	g, err := e.svc.StartGenericTrial(ctx, u2, "starter", 7)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := e.svc.Subscribed(ctx, u2); !ok {
		t.Fatal("generic trial grants nothing")
	}
	if b, _ := e.svc.Banner(ctx, u2); b == nil || b.Tone != tally.BannerTrialing {
		t.Fatalf("generic trial banner %+v", b)
	}
	if _, err := e.svc.StartGenericTrial(ctx, u2, "starter", 7); !errors.Is(err, tally.ErrTrialUsed) {
		t.Fatalf("second trial = %v", err)
	}
	e.clock.Advance(2 * 24 * time.Hour)
	sub, err := e.svc.Subscribe(ctx, u2, "team", tally.Seats(2), tally.TrialUntil(g.TrialEndsAt))
	if err != nil || sub.Status != tally.StatusTrialing || !sub.TrialEndsAt.Equal(g.TrialEndsAt) {
		t.Fatalf("subscribe during a generic trial = %+v, %v", sub, err)
	}

	staff := tally.Ref("user", "staff")
	if can, _ := e.svc.Can(ctx, staff, "anything"); !can {
		t.Fatal("exempt billable refused")
	}
	if n, _ := e.svc.Limit(ctx, staff, "seats"); n != tally.Unlimited {
		t.Fatalf("exempt limit %d", n)
	}
}

func TestUsageOutbox(t *testing.T) {
	e := newEnv(t, teamCatalog())
	team := tally.Ref("team", "9")
	if err := e.svc.ReportUsage(ctx, team, "api_calls", 1); !errors.Is(err, tally.ErrNoSubscription) {
		t.Fatalf("usage without a customer = %v", err)
	}
	if _, err := e.svc.Subscribe(ctx, team, "api"); err != nil {
		t.Fatal(err)
	}
	start := e.clock.Now()
	for _, u := range []struct {
		n   int64
		key string
	}{{3, "req-1"}, {3, "req-1"}, {4, "req-2"}} {
		if err := e.svc.ReportUsage(ctx, team, "api_calls", u.n, tally.IdempotencyKey(u.key)); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.svc.ReportUsage(ctx, team, "nope", 1); !errors.Is(err, tally.ErrUnknownPlan) {
		t.Fatalf("unknown meter = %v", err)
	}
	if n, err := e.svc.DrainUsage(ctx, 0); err != nil || n != 2 {
		t.Fatalf("DrainUsage = %d, %v", n, err)
	}
	if n, _ := e.svc.DrainUsage(ctx, 0); n != 0 {
		t.Fatalf("second drain sent %d", n)
	}
	sum, err := e.svc.UsageSummary(ctx, team, "api_calls", start, start.Add(time.Hour))
	if err != nil || sum.Quantity != 7 || sum.Meter != "api_calls" {
		t.Fatalf("UsageSummary = %+v, %v", sum, err)
	}
	e.fake.Advance(31 * 24 * time.Hour)
	e.deliver()
	invs, _, _ := e.svc.Invoices(ctx, team, 1, 0)
	if invs[0].AmountPaid != tally.USD(500+7*2) {
		t.Fatalf("renewal with usage paid %v, want $5.14", invs[0].AmountPaid)
	}
}

func TestReconcileRepairsDrift(t *testing.T) {
	e := newEnv(t, teamCatalog())
	team, u1 := tally.Ref("team", "9"), tally.Ref("user", "1")
	sub, err := e.svc.Subscribe(ctx, team, "starter")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Subscribe(ctx, u1, "starter"); err != nil {
		t.Fatal(err)
	}
	e.deliver()
	if _, err := e.fake.CancelSubscription(ctx, sub.ProviderID, true); err != nil {
		t.Fatal(err)
	}
	cust, _ := e.store.CustomerByBillable(ctx, team, tally.ProviderFake)
	mappings, _ := e.store.PriceMappings(ctx, tally.ProviderFake)
	missing, err := e.fake.CreateSubscription(ctx, tally.CreateSubscription{
		Customer: cust.ProviderID, Prices: []tally.SubscriptionPrice{{PriceID: mappings[0].ProviderPriceID, Quantity: 1}},
		Metadata: map[string]string{tally.MetaName: "extra"},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.fake.DropEvents()

	rep, err := e.svc.Reconcile(ctx, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 2 || rep.Created != 1 || rep.Events < 2 {
		t.Fatalf("report %+v", rep)
	}
	if s := e.current(team); !s.CancelAtPeriodEnd {
		t.Fatalf("drift not repaired: %+v", s)
	}
	if _, err := e.svc.Current(ctx, team, "extra"); err != nil {
		t.Fatalf("missing subscription %s not created: %v", missing.ProviderID, err)
	}
	if rep, _ = e.svc.Reconcile(ctx, time.Time{}); rep.Created != 0 || rep.Events != 0 {
		t.Fatalf("second reconcile changed things: %+v", rep)
	}
}

func TestPortalAndPaymentMethod(t *testing.T) {
	e := newEnv(t, teamCatalog())
	team := tally.Ref("team", "9")
	if _, err := e.svc.Portal(ctx, team, "https://x.test"); !errors.Is(err, tally.ErrNotFound) {
		t.Fatalf("portal without a customer = %v", err)
	}
	if pm, err := e.svc.DefaultPaymentMethod(ctx, team); pm != nil || err != nil {
		t.Fatalf("payment method without a customer = %+v, %v", pm, err)
	}
	if _, err := e.svc.Subscribe(ctx, team, "starter"); err != nil {
		t.Fatal(err)
	}
	if r, err := e.svc.Portal(ctx, team, "https://x.test"); err != nil || r.URL == "" {
		t.Fatalf("Portal = %+v, %v", r, err)
	}
	if pm, err := e.svc.DefaultPaymentMethod(ctx, team); err != nil || pm.Last4 != "4242" {
		t.Fatalf("DefaultPaymentMethod = %+v, %v", pm, err)
	}
	r, err := e.svc.Checkout(ctx, team, tally.CheckoutRequest{Mode: tally.CheckoutPayment, SuccessURL: "https://x.test",
		Items: []tally.CheckoutItem{{Name: "Sayso", Amount: tally.USD(500), Quantity: 1,
			CustomAmount: &tally.CustomAmount{Min: tally.USD(100), Suggested: tally.USD(500)}}}})
	if err != nil || r.URL == "" {
		t.Fatalf("pay-what-you-want Checkout = %+v, %v", r, err)
	}
}

func TestSyncSubscriptionAndPause(t *testing.T) {
	e := newEnv(t, teamCatalog())
	team := tally.Ref("team", "9")
	sub, err := e.svc.Subscribe(ctx, team, "starter")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.fake.CancelSubscription(ctx, sub.ProviderID, true); err != nil {
		t.Fatal(err)
	}
	if e.current(team).CancelAtPeriodEnd {
		t.Fatal("the local mirror changed without a webhook")
	}
	synced, err := e.svc.SyncSubscription(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !synced.CancelAtPeriodEnd || !e.current(team).CancelAtPeriodEnd {
		t.Fatalf("SyncSubscription did not mirror the provider: %+v", synced)
	}
	if _, err := e.svc.Resume(ctx, team); err != nil {
		t.Fatal(err)
	}

	paused, err := e.svc.Pause(ctx, team, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if paused.Status != tally.StatusPaused || e.current(team).Status != tally.StatusPaused {
		t.Fatalf("Pause: status %s", paused.Status)
	}
	if got, err := e.svc.Unpause(ctx, team); err != nil || got.Status != tally.StatusActive {
		t.Fatalf("Unpause: %v %v", got.Status, err)
	}

	comp, err := e.svc.GrantComp(ctx, tally.Ref("user", "2"), "starter", e.clock.Now().AddDate(0, 1, 0), "ops")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SyncSubscription(ctx, comp.ID); !errors.Is(err, tally.ErrUnsupported) {
		t.Fatalf("SyncSubscription of a local comp: %v", err)
	}
	if _, err := e.svc.SyncSubscription(ctx, "nope"); !errors.Is(err, tally.ErrNotFound) {
		t.Fatalf("SyncSubscription of a missing ID: %v", err)
	}
}

type noPauseProvider struct{ tally.Provider }

func TestPauseUnsupported(t *testing.T) {
	e := newEnv(t, teamCatalog())
	svc := tally.New(noPauseProvider{e.fake}, e.store, tally.WithCatalog(teamCatalog()))
	if _, err := svc.Pause(ctx, tally.Ref("team", "9"), time.Time{}); !errors.Is(err, tally.ErrUnsupported) {
		t.Fatalf("Pause without a Pauser: %v", err)
	}
	if _, err := svc.Unpause(ctx, tally.Ref("team", "9")); !errors.Is(err, tally.ErrUnsupported) {
		t.Fatalf("Unpause without a Pauser: %v", err)
	}
}
