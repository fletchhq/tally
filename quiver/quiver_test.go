package quiver_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	qv "github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/tally"
	tallyquiver "github.com/fletchhq/tally/quiver"
	"github.com/fletchhq/tally/tallytest"
)

// txStore commits a Quiver MemoryTx together with each store transaction,
// as a SQL store and a SQL queue share one database transaction.
type txStore struct {
	*tallytest.MemoryStore
	driver *qv.MemoryDriver
}

type mtxKey struct{}

func (s txStore) InTx(ctx context.Context, fn func(ctx context.Context, tx any) error) error {
	if mtx, ok := ctx.Value(mtxKey{}).(*qv.MemoryTx); ok {
		return fn(ctx, mtx)
	}
	mtx := s.driver.Begin()
	err := s.MemoryStore.InTx(context.WithValue(ctx, mtxKey{}, mtx), func(ctx context.Context, _ any) error { return fn(ctx, mtx) })
	if err != nil {
		_ = mtx.Rollback()
		return err
	}
	return mtx.Commit()
}

type env struct {
	clock  *tallytest.Clock
	fake   *tallytest.FakeProvider
	store  txStore
	driver *qv.MemoryDriver
	q      qv.Queue
	svc    *tally.Service
	ref    tally.BillableRef
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{clock: tallytest.NewClock(time.Date(2027, 1, 5, 16, 0, 0, 0, time.UTC)), driver: qv.NewMemoryDriver(), ref: tally.Ref("team", "9")}
	e.fake = tallytest.NewFakeProvider(e.clock)
	e.store = txStore{tallytest.NewMemoryStore(), e.driver}
	e.q = qv.New(e.driver, qv.WithClock(e.clock.Now))
	people := &tallytest.Billables{}
	people.Add(tallytest.Billable{Ref: e.ref, Email: "team@x.test", Name: "Team"})
	e.svc = tally.New(e.fake, e.store, tally.WithClock(e.clock.Now), tally.WithDispatcher(tallyquiver.Dispatcher(e.q)),
		tally.WithKinds(tally.Kind("team", people.Resolve)),
		tally.WithCatalog(tally.NewCatalog(tally.Plan("pro", "Pro", tally.Monthly(tally.USD(2000)),
			tally.Metered("calls", tally.PerUnit(tally.USD(1)))))))
	tallyquiver.Register(e.q, e.svc)
	if _, err := e.svc.SyncCatalog(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) jobs(t *testing.T, kind string, state qv.JobState) int {
	t.Helper()
	js, err := e.driver.ListJobs(context.Background(), qv.JobFilter{Kind: kind, State: state})
	if err != nil {
		t.Fatal(err)
	}
	return len(js)
}

func TestWebhookEventsRunAsJobs(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if _, err := e.svc.Subscribe(ctx, e.ref, "pro"); err != nil {
		t.Fatal(err)
	}
	events := e.fake.TakeEvents()
	h := e.svc.WebhookHandler()
	for range 2 {
		for _, ev := range events {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, e.fake.Request(ev))
			if w.Code != http.StatusOK {
				t.Fatalf("%s: %d", ev.Type, w.Code)
			}
		}
	}
	kind := tallyquiver.ProcessEventArgs{}.Kind()
	if n := e.jobs(t, kind, qv.JobPending); n != len(events) {
		t.Fatalf("%d pending jobs for %d events delivered twice", n, len(events))
	}
	if unprocessed, _, _ := e.store.ListWebhookEvents(ctx, tally.WebhookEventQuery{Unprocessed: true}); len(unprocessed) != len(events) {
		t.Fatalf("handler processed events inline: %d unprocessed", len(unprocessed))
	}
	if n, err := e.q.RunDue(ctx); err != nil || n != len(events) {
		t.Fatalf("RunDue = %d, %v", n, err)
	}
	if unprocessed, _, _ := e.store.ListWebhookEvents(ctx, tally.WebhookEventQuery{Unprocessed: true}); len(unprocessed) != 0 {
		t.Fatalf("%d events left unprocessed after the jobs ran", len(unprocessed))
	}
	invs, _, _ := e.svc.Invoices(ctx, e.ref, 10, 0)
	if len(invs) != 1 {
		t.Fatalf("invoices %+v", invs)
	}

	all, _, _ := e.store.ListWebhookEvents(ctx, tally.WebhookEventQuery{})
	if err := e.svc.ReplayWebhookEvent(ctx, all[0].ID, "ops"); err != nil {
		t.Fatal(err)
	}
	if n := e.jobs(t, kind, qv.JobPending); n != 1 {
		t.Fatalf("replay enqueued %d jobs, want 1", n)
	}
	if _, err := e.q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if ev, _ := e.store.WebhookEvent(ctx, all[0].ID); ev.ProcessedAt.IsZero() || ev.ReplayedBy != "ops" {
		t.Fatalf("replayed event %+v", ev)
	}
}

func TestDispatcherIsTransactionalAndUnique(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	dispatch := tallyquiver.Dispatcher(e.q)
	ref := tally.EventRef{ID: "local_1", Provider: tally.ProviderFake, EventID: "evt_1", Type: "x"}
	errBoom := errors.New("boom")
	err := e.store.InTx(ctx, func(ctx context.Context, tx any) error {
		if err := dispatch(ctx, tx, ref); err != nil {
			return err
		}
		return errBoom
	})
	if !errors.Is(err, errBoom) {
		t.Fatal(err)
	}
	kind := tallyquiver.ProcessEventArgs{}.Kind()
	if n := e.jobs(t, kind, ""); n != 0 {
		t.Fatalf("rolled-back transaction left %d jobs", n)
	}
	for range 3 {
		if err := e.store.InTx(ctx, func(ctx context.Context, tx any) error { return dispatch(ctx, tx, ref) }); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.jobs(t, kind, ""); n != 1 {
		t.Fatalf("%d jobs for one event dispatched three times", n)
	}
	if err := dispatch(ctx, "not a tx", ref); !errors.Is(err, qv.ErrNoTx) {
		t.Fatalf("dispatch outside a transaction = %v", err)
	}
	if _, err := e.q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.jobs(t, kind, qv.JobFailed); n != 1 {
		t.Fatalf("job for a missing event: %d failed, want it discarded", n)
	}
}

func TestScheduledReconcileAndUsageDrain(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if err := tallyquiver.Schedule(e.q, e.svc, tallyquiver.DrainUsageOn(qv.Interval(time.Minute))); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range e.q.(qv.Inspector).Schedules() {
		names = append(names, s.Name)
	}
	if !slices.Equal(names, []string{"tally.drain_usage", "tally.reconcile"}) {
		t.Fatalf("schedules %v", names)
	}
	sub, err := e.svc.Subscribe(ctx, e.ref, "pro")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"r1", "r1", "r2"} {
		if err := e.svc.ReportUsage(ctx, e.ref, "calls", 5, tally.IdempotencyKey(key)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.fake.CancelSubscription(ctx, sub.ProviderID, true); err != nil {
		t.Fatal(err)
	}
	e.fake.DropEvents()

	e.clock.Advance(2 * time.Minute)
	if _, err := e.q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if pending, _ := e.store.PendingUsage(ctx, 10); len(pending) != 0 {
		t.Fatalf("usage not drained: %+v", pending)
	}
	sum, err := e.svc.UsageSummary(ctx, e.ref, "calls", e.clock.Now().Add(-time.Hour), e.clock.Now())
	if err != nil || sum.Quantity != 10 {
		t.Fatalf("UsageSummary = %+v, %v", sum, err)
	}

	e.clock.Advance(24 * time.Hour)
	if _, err := e.q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.jobs(t, tallyquiver.ReconcileArgs{}.Kind(), qv.JobCompleted); n != 1 {
		t.Fatalf("%d reconcile jobs completed", n)
	}
	if cur, _ := e.svc.Current(ctx, e.ref, ""); !cur.CancelAtPeriodEnd {
		t.Fatalf("nightly reconcile did not repair drift: %+v", cur)
	}
}
