package tallysight_test

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/sight"
	"github.com/fletchhq/sight/sighttest"
	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/tallytest"

	tallysight "github.com/fletchhq/tally/sight"
)

var ctx = context.Background()

const csrfSecret = "0123456789abcdef0123456789abcdef"

var roles = []rbac.Role{
	{Name: "admin", Permissions: []rbac.Permission{"*"}},
	{Name: "support", Permissions: []rbac.Permission{
		"admin:access", "tally:dashboard",
		"tally_subscription:list", "tally_subscription:view", "tally_customer:list", "tally_customer:view",
		"tally_invoice:list", "tally_invoice:view", "tally_webhook_event:list", "tally_webhook_event:view",
		"tally:refund", "tally:cancel",
	}},
	{Name: "viewer", Permissions: []rbac.Permission{
		"admin:access", "tally:dashboard",
		"tally_subscription:list", "tally_subscription:view", "tally_invoice:list", "tally_invoice:view",
		"tally_webhook_event:list", "tally_webhook_event:view",
	}},
	{Name: "stranger", Permissions: []rbac.Permission{"admin:access"}},
}

var subjects = map[string]rbac.Subject{
	"ada":  {Roles: []string{"admin"}},
	"sam":  {Roles: []string{"support"}},
	"vera": {Roles: []string{"viewer"}},
	"nils": {Roles: []string{"stranger"}},
}

func catalog() *tally.Catalog {
	return tally.NewCatalog(
		tally.Plan("starter", "Starter", tally.Monthly(tally.USD(1900)), tally.Yearly(tally.USD(19000))),
		tally.Plan("pro", "Pro", tally.PerSeat(), tally.TrialDays(14), tally.Monthly(tally.USD(1200)), tally.Yearly(tally.USD(12000))),
		tally.Plan("business", "Business", tally.PerSeat(), tally.Monthly(tally.USD(2000)), tally.Yearly(tally.USD(20000))),
	)
}

// counted forwards to the fake and counts every provider call, so tests
// can prove pages never call the provider.
type counted struct {
	f *tallytest.FakeProvider
	n atomic.Int64
}

func (c *counted) hit() { c.n.Add(1) }

func (c *counted) Name() tally.ProviderName { return c.f.Name() }
func (c *counted) EnsureCustomer(ctx context.Context, b tally.Billable, existing string) (string, error) {
	c.hit()
	return c.f.EnsureCustomer(ctx, b, existing)
}
func (c *counted) Checkout(ctx context.Context, req tally.ProviderCheckout) (tally.Redirect, error) {
	c.hit()
	return c.f.Checkout(ctx, req)
}
func (c *counted) Portal(ctx context.Context, customer, ret string) (tally.Redirect, error) {
	c.hit()
	return c.f.Portal(ctx, customer, ret)
}
func (c *counted) Subscription(ctx context.Context, id string) (tally.Subscription, error) {
	c.hit()
	return c.f.Subscription(ctx, id)
}
func (c *counted) CheckoutSession(ctx context.Context, id string) (tally.CheckoutResult, error) {
	c.hit()
	return c.f.CheckoutSession(ctx, id)
}
func (c *counted) Webhook() tally.WebhookDecoder { return c.f.Webhook() }
func (c *counted) CreateSubscription(ctx context.Context, req tally.CreateSubscription) (tally.Subscription, error) {
	c.hit()
	return c.f.CreateSubscription(ctx, req)
}
func (c *counted) SwapSubscription(ctx context.Context, req tally.SwapRequest) (tally.Subscription, error) {
	c.hit()
	return c.f.SwapSubscription(ctx, req)
}
func (c *counted) PreviewSwap(ctx context.Context, req tally.SwapRequest) (tally.InvoicePreview, error) {
	c.hit()
	return c.f.PreviewSwap(ctx, req)
}
func (c *counted) UpdateQuantity(ctx context.Context, id string, q int64, p tally.Proration, k string) (tally.Subscription, error) {
	c.hit()
	return c.f.UpdateQuantity(ctx, id, q, p, k)
}
func (c *counted) CancelSubscription(ctx context.Context, id string, atEnd bool) (tally.Subscription, error) {
	c.hit()
	return c.f.CancelSubscription(ctx, id, atEnd)
}
func (c *counted) ResumeSubscription(ctx context.Context, id string) (tally.Subscription, error) {
	c.hit()
	return c.f.ResumeSubscription(ctx, id)
}
func (c *counted) ExtendTrial(ctx context.Context, id string, until time.Time) (tally.Subscription, error) {
	c.hit()
	return c.f.ExtendTrial(ctx, id, until)
}
func (c *counted) Refund(ctx context.Context, req tally.RefundRequest) (tally.Refund, error) {
	c.hit()
	return c.f.Refund(ctx, req)
}
func (c *counted) PauseSubscription(ctx context.Context, id string, at time.Time) (tally.Subscription, error) {
	c.hit()
	return c.f.PauseSubscription(ctx, id, at)
}
func (c *counted) UnpauseSubscription(ctx context.Context, id string) (tally.Subscription, error) {
	c.hit()
	return c.f.UnpauseSubscription(ctx, id)
}

// bare can subscribe but neither refund nor pause.
type bare struct {
	tally.Provider
	tally.SubscriptionManager
}

type world struct {
	t      *testing.T
	clock  *tallytest.Clock
	fake   *tallytest.FakeProvider
	store  *tallytest.MemoryStore
	seed   *tally.Service
	svc    *tally.Service
	calls  *counted
	rec    *audit.MemoryRecorder
	panel  *sight.Panel
	c      *sighttest.Client
	subs   map[string]tally.Subscription
	failed tally.WebhookEvent
}

type worldConfig struct {
	provider func(*counted) tally.Provider
	store    func(tally.Store) tally.Store
	opts     []tallysight.Option
}

func newWorld(t *testing.T, opts ...tallysight.Option) *world {
	t.Helper()
	return newWorldWith(t, worldConfig{opts: opts})
}

func newWorldWith(t *testing.T, cfg worldConfig) *world {
	t.Helper()
	w := &world{t: t, clock: tallytest.NewClock(time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)), store: tallytest.NewMemoryStore(),
		rec: &audit.MemoryRecorder{}, subs: map[string]tally.Subscription{}}
	w.fake = tallytest.NewFakeProvider(w.clock)
	people := &tallytest.Billables{}
	people.Add(
		tallytest.Billable{Ref: tally.Ref("team", "t1"), Email: "ap@northside.test", Name: "Northside Realty"},
		tallytest.Billable{Ref: tally.Ref("team", "t2"), Email: "billing@granite.test", Name: "Granite Peak Group"},
		tallytest.Billable{Ref: tally.Ref("team", "t3"), Email: "ops@lakeshore.test", Name: "Lakeshore Realty"},
		tallytest.Billable{Ref: tally.Ref("user", "ada"), Email: "ada@northside.test", Name: "Ada Marsh"},
		tallytest.Billable{Ref: tally.Ref("user", "bob"), Email: "bob@granite.test", Name: "Bob Pike"},
	)
	kinds := tally.WithKinds(tally.Kind("team", people.Resolve), tally.Kind("user", people.Resolve))
	w.seed = tally.New(w.fake, w.store, tally.WithCatalog(catalog()), tally.WithClock(w.clock.Now), kinds)
	if _, err := w.seed.SyncCatalog(ctx, false); err != nil {
		t.Fatal(err)
	}
	w.populate()

	w.calls = &counted{f: w.fake}
	var prov tally.Provider = w.calls
	if cfg.provider != nil {
		prov = cfg.provider(w.calls)
	}
	var st tally.Store = w.store
	if cfg.store != nil {
		st = cfg.store(st)
	}
	w.svc = tally.New(prov, st, tally.WithCatalog(catalog()), tally.WithClock(w.clock.Now), kinds)

	pol, err := rbac.NewPolicy(roles...)
	if err != nil {
		t.Fatal(err)
	}
	opts := append([]tallysight.Option{tallysight.WithAuditRecorder(w.rec)}, cfg.opts...)
	w.panel = sight.New("admin",
		sight.WithAuth(sighttest.Auth()),
		sight.WithSubject(sighttest.Subjects(subjects)),
		sight.WithSubjectTTL(0),
		sight.WithPolicy(pol),
		sight.WithLoginURL("/login"),
		sight.WithCSRFSecret([]byte(csrfSecret)),
		sight.WithAudit(w.rec),
		sight.WithClock(w.clock.Now),
		sight.WithPlugins(tallysight.Plugin(w.svc, opts...)),
	)
	mux := http.NewServeMux()
	for _, rt := range w.panel.Routes() {
		mux.Handle(rt.Prefix, rt.Handler)
	}
	w.c = sighttest.New(t, mux)
	w.calls.n.Store(0)
	return w
}

func (w *world) deliver() {
	w.t.Helper()
	if err := w.fake.Deliver(w.seed.WebhookHandler()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) subscribe(key string, ref tally.BillableRef, plan string, opts ...tally.CallOption) {
	w.t.Helper()
	if _, err := w.seed.Subscribe(ctx, ref, plan, opts...); err != nil {
		w.t.Fatal(err)
	}
	w.deliver()
	w.refresh(key, ref)
}

func (w *world) refresh(key string, ref tally.BillableRef) {
	w.t.Helper()
	s, err := w.seed.Current(ctx, ref, tally.DefaultSubscriptionName)
	if err != nil {
		w.t.Fatal(err)
	}
	w.subs[key] = s
}

// populate seeds one subscription in each state the dashboard counts.
func (w *world) populate() {
	w.subscribe("trial", tally.Ref("team", "t1"), "pro", tally.Seats(3))
	w.subscribe("active", tally.Ref("team", "t2"), "business", tally.Seats(4), tally.SkipTrial())
	w.subscribe("past_due", tally.Ref("team", "t3"), "pro", tally.Seats(2), tally.SkipTrial())
	w.fake.DeclineNext()
	if _, err := w.seed.Swap(ctx, tally.Ref("team", "t3"), "business", tally.Seats(4), tally.ProrateNow()); err != nil {
		w.t.Fatal(err)
	}
	w.deliver()
	w.refresh("past_due", tally.Ref("team", "t3"))
	w.subscribe("grace", tally.Ref("user", "ada"), "pro", tally.Seats(1), tally.SkipTrial())
	if _, err := w.seed.Cancel(ctx, tally.Ref("user", "ada")); err != nil {
		w.t.Fatal(err)
	}
	w.deliver()
	w.refresh("grace", tally.Ref("user", "ada"))
	w.subscribe("starter", tally.Ref("user", "bob"), "starter", tally.SkipTrial())

	w.failed = tally.WebhookEvent{
		Provider: tally.ProviderFake, EventID: "evt_failed_0001", Type: "customer.subscription.updated",
		ObjectType: tally.ObjectSubscription, ObjectID: w.subs["active"].ProviderID,
		Payload: []byte(`{"id":"evt_failed_0001","marker":"payload-sentinel"}`), ReceivedAt: w.clock.Now(),
		Attempts: 3, LastError: "tally: mirror: database is locked",
	}
	if _, err := w.store.InsertWebhookEvent(ctx, &w.failed); err != nil {
		w.t.Fatal(err)
	}
	if err := w.store.UpdateWebhookEvent(ctx, w.failed); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) invoiceOf(key string) tally.Invoice {
	w.t.Helper()
	invs, _, err := w.store.ListInvoices(ctx, tally.InvoiceQuery{SubscriptionID: w.subs[key].ID, Status: tally.InvoicePaidStatus})
	if err != nil || len(invs) == 0 {
		w.t.Fatalf("no paid invoice for %s: %v", key, err)
	}
	return invs[0]
}

func wantStatus(t *testing.T, got, want int, body string) {
	t.Helper()
	if got != want {
		t.Fatalf("status = %d, want %d: %.400s", got, want, body)
	}
}

func mustContain(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, s := range wants {
		if !strings.Contains(body, s) {
			t.Errorf("page lacks %q", s)
		}
	}
}

var runRE = regexp.MustCompile(`\b[0-9a-f]{24}\b`)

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

func runAction(l *sighttest.Live, run string, values map[string]any) sighttest.Frame {
	return l.Push("action.run", map[string]any{"run": run, "values": values})
}

func toast(t *testing.T, l *sighttest.Live) string {
	t.Helper()
	raw, ok := l.AwaitEvent("admin:toast", 5*time.Second)
	if !ok {
		t.Fatal("no toast arrived")
	}
	return string(raw)
}

// offers reports whether a page offers the action key, as a plain POST or
// as a dialog button.
func offers(body, key string) bool {
	return strings.Contains(body, "/actions/"+key) || strings.Contains(body, `data-key="`+key+`"`)
}

func hasEvent(evs []audit.Event, action string, outcome audit.Outcome) bool {
	return slices.ContainsFunc(evs, func(e audit.Event) bool { return e.Action == action && e.Outcome == outcome })
}

func TestPluginInstallsThroughWithPluginsAndUse(t *testing.T) {
	w := newWorld(t)
	if got := w.panel.Plugins(); !slices.Equal(got, []string{"tally"}) {
		t.Fatalf("Plugins() = %v", got)
	}
	perms := w.panel.Permissions()
	for _, p := range []rbac.Permission{
		tallysight.PermDashboard, tallysight.PermRefund, tallysight.PermComp, tallysight.PermExtendTrial,
		tallysight.PermCancel, tallysight.PermSeats, tallysight.PermReplay, tallysight.PermSync, tallysight.PermPause,
		"tally_subscription:list", "tally_customer:view", "tally_invoice:list", "tally_webhook_event:view",
	} {
		if !slices.Contains(perms, p) {
			t.Errorf("Permissions() lacks %s", p)
		}
	}

	other := sight.New("ops", sight.WithAuth(sighttest.Auth()), sight.WithCSRFSecret([]byte(csrfSecret)))
	if err := other.Use(tallysight.Plugin(w.svc)); err != nil {
		t.Fatal(err)
	}
	if got := other.Plugins(); !slices.Equal(got, []string{"tally"}) {
		t.Fatalf("Use: Plugins() = %v", got)
	}
	if err := other.Use(tallysight.Plugin(w.svc)); err == nil {
		t.Error("a second tally plugin installed on one panel")
	}
}

func TestDashboardComputesFromTheStoreAlone(t *testing.T) {
	w := newWorld(t)
	res := w.c.As("ada").Get("/admin")
	wantStatus(t, res.Status, http.StatusOK, res.Body)
	// Active: Granite $80 + Bob $19 + Ada (on grace) $12; past due Lakeshore $80.
	mustContain(t, res.Body, "MRR", "ARR", "Active subscribers", "Trialing", "Past due", "Churn",
		"MRR trend", "Plan mix", "Needs attention", "$191.00", "$2,292.00",
		"Lakeshore Realty", "Ada Marsh", "Business", "Pro", "Starter")
	if !strings.Contains(res.Body, "vs. $0.00") {
		t.Error("MRR before the subscriptions existed is not $0.00")
	}
	if !regexp.MustCompile(`(?s)Needs attention.*Past due`).MatchString(res.Body) {
		t.Error("the past-due team is not in Needs attention")
	}
	if n := w.calls.n.Load(); n != 0 {
		t.Fatalf("the dashboard made %d provider calls", n)
	}
}

func TestFailedWebhooksBadgeTheNav(t *testing.T) {
	w := newWorld(t)
	body := w.c.As("ada").Get("/admin/tally_subscriptions").Body
	if !regexp.MustCompile(`(?s)href="/admin/tally_webhooks"[^<]*>.*?Webhooks.*?>1<`).MatchString(body) {
		t.Errorf("the nav does not badge one failed webhook: %.2000s", body[strings.Index(body, "Webhooks")-600:])
	}
}

func TestResourcesRenderWithoutProviderCalls(t *testing.T) {
	w := newWorld(t)
	ada := w.c.As("ada")
	inv := w.invoiceOf("active")
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"/admin/tally_subscriptions", []string{"Northside Realty", "Granite Peak Group", "TEAM", "USER", "team:t1", "Trialing", "Past due", "On grace"}},
		{"/admin/tally_subscriptions?lens=past_due", []string{"Lakeshore Realty"}},
		{"/admin/tally_subscriptions/" + w.subs["active"].ID, []string{"Granite Peak Group", "Last reconciled", w.subs["active"].ProviderID, "Invoices"}},
		{"/admin/tally_customers?q=granite", []string{"billing@granite.test", "team:t2"}},
		{"/admin/tally_invoices", []string{inv.HostedURL, "Hosted invoice ↗", "Paid"}},
		{"/admin/tally_invoices/" + inv.ID, []string{inv.PDFURL}},
		{"/admin/tally_webhooks?lens=failed", []string{"evt_failed_0001", "Failed"}},
		{"/admin/tally_webhooks/" + w.failed.ID, []string{"database is locked", "payload-sentinel"}},
	} {
		res := ada.Get(tc.path)
		wantStatus(t, res.Status, http.StatusOK, res.Body)
		for _, s := range tc.want {
			if !strings.Contains(res.Body, s) {
				t.Errorf("%s lacks %q", tc.path, s)
			}
		}
	}
	if body := ada.Get("/admin/tally_subscriptions?lens=past_due").Body; strings.Contains(body, "Northside Realty") {
		t.Error("the past-due lens lists a trialing team")
	}
	if n := w.calls.n.Load(); n != 0 {
		t.Fatalf("pages made %d provider calls", n)
	}
}

func TestLeakScanKeepsBillingFromUsersWithoutAccess(t *testing.T) {
	w := newWorld(t)
	rep := sighttest.LeakScan(t, w.c, "/admin", []string{"nils"}, []string{"billing@granite.test", "payload-sentinel"})
	if rep.Pages == 0 {
		t.Fatal("the scan reached no pages")
	}
	rep = sighttest.LeakScan(t, w.c, "/admin", []string{"vera"}, []string{"billing@granite.test"}, sighttest.MaxPages(60))
	if rep.Pages < 5 {
		t.Fatalf("the viewer scan reached only %d pages", rep.Pages)
	}
	if n := w.calls.n.Load(); n != 0 {
		t.Fatalf("the scans made %d provider calls", n)
	}
}

func TestCapabilityGatingHidesRefundAndPause(t *testing.T) {
	w := newWorldWith(t, worldConfig{provider: func(c *counted) tally.Provider { return bare{c, c} }})
	perms := w.panel.Permissions()
	for _, p := range []rbac.Permission{tallysight.PermRefund, tallysight.PermPause} {
		if slices.Contains(perms, p) {
			t.Errorf("%s registered for a provider without the capability", p)
		}
	}
	inv := w.invoiceOf("active")
	ada := w.c.As("ada")
	if body := ada.Get("/admin/tally_invoices/" + inv.ID).Body; offers(body, "refund") {
		t.Error("refund offered for a provider that cannot refund")
	}
	res := ada.Post("/admin/tally_subscriptions/"+w.subs["active"].ID+"/actions/unpause", nil)
	wantStatus(t, res.Status, http.StatusNotFound, res.Body)

	full := newWorld(t)
	if body := full.c.As("ada").Get("/admin/tally_invoices/" + full.invoiceOf("active").ID).Body; !offers(body, "refund") {
		t.Error("refund not offered for a Refunder")
	}
}

func TestActionsRequireTheirPermission(t *testing.T) {
	w := newWorld(t)
	grace := w.subs["grace"]
	vera := w.c.As("vera")
	if offers(vera.Get("/admin/tally_subscriptions/"+grace.ID).Body, "resume") {
		t.Error("resume offered without tally:cancel")
	}
	for _, path := range []string{
		"/admin/tally_subscriptions/" + grace.ID + "/actions/resume",
		"/admin/tally_subscriptions/" + grace.ID + "/actions/sync",
		"/admin/tally_webhooks/" + w.failed.ID + "/actions/replay",
	} {
		res := vera.Post(path, nil)
		wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	}
	res := w.c.As("nils").Get("/admin/tally_subscriptions")
	wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	if n := w.calls.n.Load(); n != 0 {
		t.Fatalf("refused actions made %d provider calls", n)
	}
	if !hasEvent(w.rec.Events(), "admin.tally_subscription.resume", audit.Denied) {
		t.Error("the refused resume was not audited")
	}
	if s, _ := w.store.Subscription(ctx, grace.ID); !s.CancelAtPeriodEnd {
		t.Error("a refused resume resumed the subscription")
	}

	l := vera.Live("/admin/tally_invoices/" + w.invoiceOf("active").ID)
	f := l.Push("action.open", map[string]any{"key": "refund"})
	if runRE.MatchString(f.Raw) && strings.Contains(f.Raw, `name="amount"`) {
		t.Error("the refund dialog opened without tally:refund")
	}
}

func TestResumeSyncAndReplayRunAndAudit(t *testing.T) {
	w := newWorld(t)
	ada := w.c.As("ada")
	grace := w.subs["grace"]

	res := ada.Post("/admin/tally_subscriptions/"+grace.ID+"/actions/resume", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if s, _ := w.store.Subscription(ctx, grace.ID); s.CancelAtPeriodEnd {
		t.Fatal("resume did not resume")
	}
	if body := ada.Get(res.Header.Get("Location")).Body; !strings.Contains(body, "Subscription resumed.") {
		t.Error("resume toast missing")
	}

	before := w.calls.n.Load()
	res = ada.Post("/admin/tally_subscriptions/"+w.subs["active"].ID+"/actions/sync", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if w.calls.n.Load() == before {
		t.Error("sync did not read the provider")
	}

	res = ada.Post("/admin/tally_webhooks/"+w.failed.ID+"/actions/replay", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	ev, err := w.store.WebhookEvent(ctx, w.failed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ev.ProcessedAt.IsZero() || ev.ReplayedBy != "ada" {
		t.Fatalf("replayed event = processed %v, by %q", ev.ProcessedAt, ev.ReplayedBy)
	}
	if body := ada.Get("/admin/tally_webhooks?lens=failed").Body; strings.Contains(body, "evt_failed_0001") {
		t.Error("the replayed event is still in the Failed lens")
	}

	evs := w.rec.Events()
	for _, a := range []string{"admin.tally_subscription.resume", "admin.tally_subscription.sync", "admin.tally_webhook_event.replay", "tally.resume", "tally.sync", "tally.replay"} {
		if !hasEvent(evs, a, audit.Success) {
			t.Errorf("%s not audited", a)
		}
	}
}

func TestRefundEnforcesTheLimit(t *testing.T) {
	w := newWorld(t, tallysight.WithRefundLimit(20_00, "tally:refund-large"))
	inv := w.invoiceOf("active")
	path := "/admin/tally_invoices/" + inv.ID

	l := w.c.As("sam").Live(path)
	run := openAction(t, l, "refund")
	f := runAction(l, run, map[string]any{"amount": "50.00", "reason": "Double charge"})
	if !strings.Contains(f.Raw, "refund limit") {
		t.Fatalf("a refund over the limit was not refused: %.600s", f.Raw)
	}
	f = runAction(l, run, map[string]any{"amount": "999.00", "reason": "Double charge"})
	if !strings.Contains(f.Raw, "left to refund") {
		t.Fatalf("a refund over the balance was not refused: %.600s", f.Raw)
	}
	if got, _ := w.store.Invoice(ctx, inv.ID); got.AmountRefunded.Amount != 0 {
		t.Fatal("a refused refund refunded")
	}

	f = runAction(l, run, map[string]any{"amount": "15.00", "reason": "Goodwill"})
	if f.Err != nil {
		t.Fatalf("refund under the limit: %v", f.Err)
	}
	if msg := toast(t, l); !strings.Contains(msg, "Refunded $15.00") {
		t.Fatalf("toast = %s", msg)
	}

	l = w.c.As("ada").Live(path)
	run = openAction(t, l, "refund")
	runAction(l, run, map[string]any{"amount": "50.00", "reason": "Outage credit"})
	if msg := toast(t, l); !strings.Contains(msg, "Refunded $50.00") {
		t.Fatalf("large refund toast = %s", msg)
	}
	evs := w.rec.Events()
	i := slices.IndexFunc(evs, func(e audit.Event) bool { return e.Action == "tally.refund" && e.Actor == "ada" })
	if i < 0 || evs[i].Metadata["reason"] != "Outage credit" || evs[i].Metadata["amount"] != int64(5000) {
		t.Fatalf("large refund audit = %+v", evs)
	}
}

func TestDialogActionsChangeTheSubscription(t *testing.T) {
	w := newWorld(t)
	ada := w.c.As("ada")

	active := w.subs["active"]
	l := ada.Live("/admin/tally_subscriptions/" + active.ID)
	runAction(l, openAction(t, l, "seats"), map[string]any{"seats": "6"})
	if msg := toast(t, l); !strings.Contains(msg, "from 4 to 6") {
		t.Fatalf("seats toast = %s", msg)
	}
	if s, _ := w.store.Subscription(ctx, active.ID); s.Quantity != 6 {
		t.Fatalf("seats = %d", s.Quantity)
	}

	runAction(l, openAction(t, l, "cancel"), map[string]any{"now": "false", "reason": "Closing the office"})
	if msg := toast(t, l); !strings.Contains(msg, "end of the period") {
		t.Fatalf("cancel toast = %s", msg)
	}
	if s, _ := w.store.Subscription(ctx, active.ID); !s.CancelAtPeriodEnd {
		t.Fatal("cancel did not cancel at period end")
	}

	trial := w.subs["trial"]
	l = ada.Live("/admin/tally_subscriptions/" + trial.ID)
	run := openAction(t, l, "extend_trial")
	f := runAction(l, run, map[string]any{"until": "2026-12-01"})
	if !strings.Contains(f.Raw, "after the current trial end") {
		t.Fatalf("an earlier trial end was accepted: %.600s", f.Raw)
	}
	runAction(l, run, map[string]any{"until": "2027-01-15", "reason": "Onboarding slipped"})
	if msg := toast(t, l); !strings.Contains(msg, "Jan 15, 2027") {
		t.Fatalf("extend toast = %s", msg)
	}
	if s, _ := w.store.Subscription(ctx, trial.ID); s.TrialEndsAt.Format("2006-01-02") != "2027-01-15" {
		t.Fatalf("trial ends %v", s.TrialEndsAt)
	}

	starter := w.subs["starter"]
	l = ada.Live("/admin/tally_subscriptions/" + starter.ID)
	runAction(l, openAction(t, l, "comp"), map[string]any{"until": "2027-03-01", "reason": "Partner"})
	if msg := toast(t, l); !strings.Contains(msg, "Comped") {
		t.Fatalf("comp toast = %s", msg)
	}
	if s, _ := w.store.Subscription(ctx, starter.ID); !s.Comped(w.clock.Now()) || s.Plan != "starter" || s.Metadata["tally_comped_by"] != "ada" {
		t.Fatalf("after Grant comp: %+v", s)
	}

	for _, a := range []string{"tally.seats", "tally.cancel", "tally.extend_trial", "tally.comp"} {
		if !hasEvent(w.rec.Events(), a, audit.Success) {
			t.Errorf("%s not audited", a)
		}
	}
}

func TestPauseAndUnpause(t *testing.T) {
	w := newWorld(t)
	ada := w.c.As("ada")
	id := w.subs["starter"].ID
	l := ada.Live("/admin/tally_subscriptions/" + id)
	runAction(l, openAction(t, l, "pause"), map[string]any{})
	if msg := toast(t, l); !strings.Contains(msg, "paused") {
		t.Fatalf("pause toast = %s", msg)
	}
	if s, _ := w.store.Subscription(ctx, id); s.Status != tally.StatusPaused {
		t.Fatalf("status after pause = %s", s.Status)
	}
	res := ada.Post("/admin/tally_subscriptions/"+id+"/actions/unpause", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if s, _ := w.store.Subscription(ctx, id); s.Status == tally.StatusPaused {
		t.Fatal("unpause left the subscription paused")
	}
}

// ledgerless is a store without the credit ledger.
type ledgerless struct{ tally.Store }

func TestGrantCreditsIsGatedAndAudited(t *testing.T) {
	w := newWorld(t)
	cust, err := w.store.CustomerByBillable(ctx, tally.Ref("team", "t1"), tally.ProviderFake)
	if err != nil {
		t.Fatal(err)
	}
	path := "/admin/tally_customers/" + cust.ID

	sam := w.c.As("sam")
	if offers(sam.Get(path).Body, "grant_credits") {
		t.Error("grant credits offered without tally:grant-credits")
	}
	f := sam.Live(path).Push("action.open", map[string]any{"key": "grant_credits"})
	if runRE.MatchString(f.Raw) && strings.Contains(f.Raw, `name="amount"`) {
		t.Error("the grant credits dialog opened without tally:grant-credits")
	}

	l := w.c.As("ada").Live(path)
	run := openAction(t, l, "grant_credits")
	f = runAction(l, run, map[string]any{"amount": "500", "reason": "Migration credit", "expires_at": "2026-12-01"})
	if !strings.Contains(f.Raw, "must be in the future") {
		t.Fatalf("a past expiry was accepted: %.600s", f.Raw)
	}
	if bal, _ := w.svc.CreditBalance(ctx, cust.Billable); bal != 0 {
		t.Fatalf("a refused grant granted %d", bal)
	}
	runAction(l, run, map[string]any{"amount": "500", "reason": "Migration credit", "expires_at": "2027-06-30"})
	if msg := toast(t, l); !strings.Contains(msg, "Granted 500 credits") || !strings.Contains(msg, "Balance: 500") {
		t.Fatalf("grant toast = %s", msg)
	}
	led, err := w.svc.CreditLedger(ctx, cust.Billable, tally.Page{})
	if err != nil || len(led) != 1 || led[0].Delta != 500 || led[0].Reason != "Migration credit" ||
		led[0].ExpiresAt == nil || led[0].ExpiresAt.Format("2006-01-02") != "2027-06-30" {
		t.Fatalf("ledger = %+v, %v", led, err)
	}
	evs := w.rec.Events()
	i := slices.IndexFunc(evs, func(e audit.Event) bool { return e.Action == "tally.grant_credits" && e.Actor == "ada" })
	if i < 0 || evs[i].Metadata["amount"] != int64(500) || evs[i].Metadata["reason"] != "Migration credit" ||
		evs[i].Resource != "tally_customer/"+cust.ID {
		t.Fatalf("grant audit = %+v", evs)
	}
	if !hasEvent(evs, "admin.tally_customer.grant_credits", audit.Success) {
		t.Error("the panel did not audit the grant")
	}

	bare := newWorldWith(t, worldConfig{store: func(st tally.Store) tally.Store { return ledgerless{st} }})
	if slices.Contains(bare.panel.Permissions(), tallysight.PermGrantCredits) {
		t.Error("grant credits registered for a store without a credit ledger")
	}
}
