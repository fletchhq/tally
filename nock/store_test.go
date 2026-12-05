package nock_test

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	nockdb "github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/postgres"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/tally"
	tallynock "github.com/fletchhq/tally/nock"
	"github.com/fletchhq/tally/tallytest"
)

// postgresEnv is testkit's variable for the admin URL of a Postgres server
// to create throwaway databases on.
const postgresEnv = "FLETCH_TEST_POSTGRES_URL"

func sqliteDB(t *testing.T) nockdb.DB {
	t.Helper()
	db := sqlite.Memory(t)
	if err := tallynock.EnsureSchema(context.Background(), db.Database); err != nil {
		t.Fatal(err)
	}
	return db
}

func postgresDB(t *testing.T) nockdb.DB {
	t.Helper()
	base := os.Getenv(postgresEnv)
	if base == "" {
		t.Skip("set " + postgresEnv + " to run against Postgres")
	}
	ctx := context.Background()
	admin, err := postgres.Open(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	var b [6]byte
	_, _ = crand.Read(b[:])
	name := "tally_test_" + hex.EncodeToString(b[:])
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := postgres.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		if _, err := admin.ExecContext(context.Background(), `DROP DATABASE "`+name+`" WITH (FORCE)`); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})
	if err := tallynock.EnsureSchema(ctx, db.Database); err != nil {
		t.Fatal(err)
	}
	return db
}

var backends = map[string]func(*testing.T) nockdb.DB{"sqlite": sqliteDB, "postgres": postgresDB}

func TestStoreContract(t *testing.T) {
	for name, open := range backends {
		t.Run(name, func(t *testing.T) {
			tallytest.RunStoreContract(t, func(t *testing.T) tally.Store {
				t.Helper()
				return tallynock.NewStore(open(t))
			})
		})
	}
}

func TestEnsureSchemaIsIdempotent(t *testing.T) {
	ctx := context.Background()
	db := sqlite.Memory(t)
	for range 2 {
		if err := tallynock.EnsureSchema(ctx, db.Database); err != nil {
			t.Fatal(err)
		}
	}
	n, err := nockdb.Scalar[int](ctx, db, nockdb.Raw("SELECT COUNT(*) FROM "+tallynock.MigrationTable))
	if err != nil || n != 2 {
		t.Fatalf("%s rows = %d, %v", tallynock.MigrationTable, n, err)
	}
	if _, err := tallynock.Migrations("mysql"); err == nil {
		t.Fatal("unsupported dialect accepted")
	}
}

func TestTablesAreBillingTables(t *testing.T) {
	want := []string{"billing_customers", "billing_subscriptions", "billing_subscription_items", "billing_invoices",
		"billing_prices", "billing_webhook_events", "billing_usage", "billing_generic_trials", "billing_credit_ledger"}
	var got []string
	for _, tb := range tallynock.Tables() {
		got = append(got, tb.Spec().Name)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tables %v", got)
	}
}

type snapshot struct {
	Subs     map[string]tally.Subscription
	Invoices map[string]tally.Invoice
}

func snap(t *testing.T, st tally.Store) snapshot {
	t.Helper()
	ctx := context.Background()
	out := snapshot{map[string]tally.Subscription{}, map[string]tally.Invoice{}}
	subs, _, err := st.ListSubscriptions(ctx, tally.SubscriptionQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range subs {
		s.ID, s.CustomerID, s.UpdatedAt = "", "", time.Time{}
		for i := range s.Items {
			s.Items[i].ID = ""
		}
		out.Subs[s.ProviderID] = s
	}
	invs, _, err := st.ListInvoices(ctx, tally.InvoiceQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range invs {
		in.ID, in.CustomerID, in.SubscriptionID = "", "", ""
		out.Invoices[in.ProviderID] = in
	}
	return out
}

func catalog() *tally.Catalog {
	return tally.NewCatalog(
		tally.Plan("seller", "Seller", tally.TrialDays(14), tally.Features("seller_tools"),
			tally.Monthly(tally.USD(4900)), tally.Yearly(tally.USD(49000))),
		tally.Plan("team", "Team", tally.PerSeat(), tally.MinSeats(2), tally.Monthly(tally.USD(1200))),
	)
}

// TestServiceOnSQL runs a billing history through the Service on the SQL
// store, then replays every webhook three times, shuffled and concurrent,
// into a second SQL store, retrying 500s as a provider does. Both mirrors
// must agree.
func TestServiceOnSQL(t *testing.T) {
	for name, open := range backends {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clock := tallytest.NewClock(time.Date(2027, 1, 5, 16, 0, 0, 0, time.UTC))
			fake := tallytest.NewFakeProvider(clock)
			people := &tallytest.Billables{}
			u1, u2, team := tally.Ref("user", "1"), tally.Ref("user", "2"), tally.Ref("team", "9")
			people.Add(tallytest.Billable{Ref: u1, Email: "one@x.test", Name: "One"}, tallytest.Billable{Ref: u2, Email: "two@x.test", Name: "Two"},
				tallytest.Billable{Ref: team, Email: "team@x.test", Name: "Team"})
			newSvc := func(st tally.Store) *tally.Service {
				return tally.New(fake, st, tally.WithCatalog(catalog()), tally.WithClock(clock.Now),
					tally.WithKinds(tally.Kind("user", people.Resolve), tally.Kind("team", people.Resolve)))
			}
			st := tallynock.NewStore(open(t))
			svc := newSvc(st)
			if _, err := svc.SyncCatalog(ctx, false); err != nil {
				t.Fatal(err)
			}
			deliver := func() {
				t.Helper()
				if err := fake.Deliver(svc.WebhookHandler()); err != nil {
					t.Fatal(err)
				}
			}

			r, err := svc.Checkout(ctx, u1, tally.CheckoutRequest{Plan: "seller", SuccessURL: "https://x.test"})
			if err != nil {
				t.Fatal(err)
			}
			if err := fake.CompleteCheckout(r.ID); err != nil {
				t.Fatal(err)
			}
			if sub, err := svc.SyncCheckout(ctx, r.ID); err != nil || sub.Status != tally.StatusTrialing {
				t.Fatalf("SyncCheckout = %+v, %v", sub, err)
			}
			if _, err := svc.Subscribe(ctx, team, "team", tally.Seats(3), tally.SkipTrial()); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Subscribe(ctx, u2, "seller", tally.SkipTrial(), tally.Billed(tally.IntervalYear)); err != nil {
				t.Fatal(err)
			}
			deliver()
			if _, err := svc.IncrementQuantity(ctx, team, 2, tally.ProrateNow()); err != nil {
				t.Fatal(err)
			}
			if err := svc.ReportUsage(ctx, team, "nope", 1); err == nil {
				t.Fatal("usage for an unknown meter accepted")
			}
			fake.DeclineNext()
			fake.Advance(15 * 24 * time.Hour)
			deliver()
			cur, err := svc.Current(ctx, u1, "")
			if err != nil || cur.Status != tally.StatusPastDue {
				t.Fatalf("u1 = %+v, %v", cur, err)
			}
			if err := fake.PayOpenInvoices(cur.ProviderID); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Cancel(ctx, u2); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.GrantComp(ctx, tally.Ref("user", "3"), "seller", clock.Now().Add(90*24*time.Hour), "ops"); err != nil {
				t.Fatal(err)
			}
			fake.Advance(40 * 24 * time.Hour)
			deliver()
			if ok, _ := svc.Can(ctx, u1, "seller_tools"); !ok {
				t.Fatal("recovered subscriber lost seller tools")
			}
			m, err := st.Metrics(ctx, tally.MetricsQuery{Now: clock.Now()})
			if err != nil || m.Active != 3 || m.Comped != 1 || m.MRR != tally.USD(4900+5*1200+49000/12) {
				t.Fatalf("metrics %+v, %v", m, err)
			}

			want := snap(t, st)
			fresh := tallynock.NewStore(open(t))
			customers, _, _ := st.ListCustomers(ctx, tally.CustomerQuery{Limit: 100})
			for _, c := range customers {
				if err := fresh.SaveCustomer(ctx, &c); err != nil {
					t.Fatal(err)
				}
			}
			h := newSvc(fresh).WebhookHandler()
			var deliveries []tallytest.FakeEvent
			for range 3 {
				deliveries = append(deliveries, fake.Events()...)
			}
			rand.New(rand.NewPCG(3, 5)).Shuffle(len(deliveries), func(i, j int) { deliveries[i], deliveries[j] = deliveries[j], deliveries[i] })
			var wg sync.WaitGroup
			work := make(chan tallytest.FakeEvent)
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for ev := range work {
						for attempt := 0; ; attempt++ {
							w := httptest.NewRecorder()
							h.ServeHTTP(w, fake.Request(ev))
							if w.Code == http.StatusOK {
								break
							}
							if attempt == 20 {
								t.Errorf("event %s never accepted: %d %s", ev.ID, w.Code, w.Body)
								break
							}
						}
					}
				}()
			}
			for _, ev := range deliveries {
				work <- ev
			}
			close(work)
			wg.Wait()
			want.Subs = withoutLocal(want.Subs)
			if got := snap(t, fresh); !reflect.DeepEqual(got, want) {
				t.Fatalf("concurrent shuffled replay diverged\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

// withoutLocal drops comps that exist only locally, which no webhook
// carries.
func withoutLocal(subs map[string]tally.Subscription) map[string]tally.Subscription {
	delete(subs, "")
	return subs
}
