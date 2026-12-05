package tallytest

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/tally"
)

var errRollback = errors.New("tallytest: rollback")

// RunStoreContract checks that a tally.Store keeps and queries the billing
// mirror as tally expects. newStore returns an empty store.
func RunStoreContract(t *testing.T, newStore func(t *testing.T) tally.Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2027, 3, 10, 12, 0, 0, 123456789, time.UTC)

	mustCustomer := func(t *testing.T, st tally.Store, id, email string, created time.Time) tally.Customer {
		t.Helper()
		c := tally.Customer{Billable: tally.Ref("user", id), Provider: tally.ProviderFake, ProviderID: "cus_" + id,
			Email: email, Name: "Name " + id, CreatedAt: created, UpdatedAt: created}
		if err := st.SaveCustomer(ctx, &c); err != nil {
			t.Fatal(err)
		}
		return c
	}

	t.Run("Customers", func(t *testing.T) {
		st := newStore(t)
		c := tally.Customer{Billable: tally.Ref("team", "t1"), Provider: tally.ProviderFake, ProviderID: "cus_1",
			Email: "Owner@Example.com", Name: "Team One", TaxExempt: true, Metadata: map[string]string{"a": "b"}, CreatedAt: now, UpdatedAt: now}
		if err := st.SaveCustomer(ctx, &c); err != nil || c.ID == "" {
			t.Fatalf("SaveCustomer: %v, id %q", err, c.ID)
		}
		for name, get := range map[string]func() (tally.Customer, error){
			"ID":         func() (tally.Customer, error) { return st.Customer(ctx, c.ID) },
			"Billable":   func() (tally.Customer, error) { return st.CustomerByBillable(ctx, c.Billable, tally.ProviderFake) },
			"ProviderID": func() (tally.Customer, error) { return st.CustomerByProviderID(ctx, tally.ProviderFake, "cus_1") },
		} {
			got, err := get()
			if err != nil || !reflect.DeepEqual(got, c) {
				t.Fatalf("by %s = %+v, %v; want %+v", name, got, err, c)
			}
		}
		c.Email = "new@example.com"
		id := c.ID
		if err := st.SaveCustomer(ctx, &c); err != nil || c.ID != id {
			t.Fatalf("update: %v, id %q", err, c.ID)
		}
		if _, err := st.Customer(ctx, "missing"); !errors.Is(err, tally.ErrNotFound) {
			t.Fatalf("missing customer: %v", err)
		}
		mustCustomer(t, st, "u2", "zed@example.com", now.Add(time.Minute))
		mustCustomer(t, st, "u3", "amy@example.com", now.Add(2*time.Minute))
		all, total, err := st.ListCustomers(ctx, tally.CustomerQuery{Limit: 2})
		if err != nil || total != 3 || len(all) != 2 || all[0].Billable.ID != "u3" {
			t.Fatalf("ListCustomers = %v (%d), %v", all, total, err)
		}
		found, total, err := st.ListCustomers(ctx, tally.CustomerQuery{Search: "ZED"})
		if err != nil || total != 1 || found[0].Billable.ID != "u2" {
			t.Fatalf("search = %v (%d), %v", found, total, err)
		}
	})

	t.Run("Subscriptions", func(t *testing.T) {
		st := newStore(t)
		c := mustCustomer(t, st, "u1", "ada@example.com", now)
		s := tally.Subscription{
			Billable: c.Billable, CustomerID: c.ID, Name: "default", Plan: "basic", Provider: tally.ProviderFake,
			ProviderID: "sub_1", ProviderCustomerID: c.ProviderID, Status: tally.StatusTrialing, Quantity: 2,
			Items: []tally.SubscriptionItem{
				{ProviderItemID: "si_1", PriceLookupKey: "basic.monthly.v1", ProviderPriceID: "price_1", Quantity: 2, UnitAmount: tally.USD(1000), Interval: tally.IntervalMonth},
				{ProviderItemID: "si_2", PriceLookupKey: "api.api_calls.v1", ProviderPriceID: "price_2", Metered: true, UnitAmount: tally.USD(1), Interval: tally.IntervalMonth},
			},
			TrialEndsAt: now.Add(14 * 24 * time.Hour), CurrentPeriodStart: now, CurrentPeriodEnd: now.Add(14 * 24 * time.Hour),
			BillingMode: "flexible", Metadata: map[string]string{"tally_billable": "user:u1"}, CreatedAt: now, UpdatedAt: now,
		}
		if err := st.SaveSubscription(ctx, &s); err != nil || s.ID == "" || s.Items[0].ID == "" {
			t.Fatalf("SaveSubscription: %v, %+v", err, s)
		}
		got, err := st.Subscription(ctx, s.ID)
		if err != nil || !reflect.DeepEqual(got, s) {
			t.Fatalf("Subscription =\n%+v, %v\nwant\n%+v", got, err, s)
		}
		got, err = st.SubscriptionByProviderID(ctx, tally.ProviderFake, "sub_1")
		if err != nil || !reflect.DeepEqual(got, s) {
			t.Fatalf("SubscriptionByProviderID = %+v, %v", got, err)
		}
		s.Items = s.Items[:1]
		s.Status, s.CancelAtPeriodEnd, s.EndsAt = tally.StatusActive, true, now.Add(30*24*time.Hour)
		if err := st.SaveSubscription(ctx, &s); err != nil {
			t.Fatal(err)
		}
		if got, _ = st.Subscription(ctx, s.ID); len(got.Items) != 1 || !got.CancelAtPeriodEnd || !got.EndsAt.Equal(s.EndsAt) {
			t.Fatalf("after update %+v", got)
		}
		older := tally.Subscription{Billable: c.Billable, CustomerID: c.ID, Name: "default", Plan: "team", Provider: tally.ProviderFake,
			ProviderID: "sub_0", Status: tally.StatusCanceled, Quantity: 1, EndsAt: now.Add(-time.Hour), CreatedAt: now.Add(-48 * time.Hour), UpdatedAt: now}
		if err := st.SaveSubscription(ctx, &older); err != nil {
			t.Fatal(err)
		}
		subs, err := st.SubscriptionsFor(ctx, c.Billable)
		if err != nil || len(subs) != 2 || subs[0].ID != s.ID || subs[1].ID != older.ID {
			t.Fatalf("SubscriptionsFor = %+v, %v", subs, err)
		}
		for _, tc := range []struct {
			q    tally.SubscriptionQuery
			want []string
		}{
			{tally.SubscriptionQuery{Status: []tally.Status{tally.StatusCanceled}}, []string{older.ID}},
			{tally.SubscriptionQuery{Lens: tally.LensGrace, Now: now}, []string{s.ID}},
			{tally.SubscriptionQuery{Lens: tally.LensEnded, Now: now}, []string{older.ID}},
			{tally.SubscriptionQuery{Lens: tally.LensActive, Now: now}, []string{s.ID}},
			{tally.SubscriptionQuery{Lens: tally.LensTrialing, Now: now}, nil},
			{tally.SubscriptionQuery{Plan: "team"}, []string{older.ID}},
			{tally.SubscriptionQuery{Search: "ADA@"}, []string{s.ID, older.ID}},
			{tally.SubscriptionQuery{Search: "nobody"}, nil},
			{tally.SubscriptionQuery{Limit: 1, Offset: 1}, []string{older.ID}},
		} {
			got, total, err := st.ListSubscriptions(ctx, tc.q)
			var ids []string
			for _, x := range got {
				ids = append(ids, x.ID)
			}
			if err != nil || !reflect.DeepEqual(ids, tc.want) {
				t.Fatalf("ListSubscriptions(%+v) = %v (%d), %v; want %v", tc.q, ids, total, err, tc.want)
			}
		}
		if _, total, _ := st.ListSubscriptions(ctx, tally.SubscriptionQuery{Limit: 1}); total != 2 {
			t.Fatalf("total %d, want 2", total)
		}
	})

	t.Run("Invoices", func(t *testing.T) {
		st := newStore(t)
		c := mustCustomer(t, st, "u1", "ada@example.com", now)
		sub := tally.Subscription{Billable: c.Billable, CustomerID: c.ID, Name: "default", Plan: "basic", Provider: tally.ProviderFake,
			ProviderID: "sub_1", Status: tally.StatusActive, Quantity: 1, CreatedAt: now, UpdatedAt: now}
		if err := st.SaveSubscription(ctx, &sub); err != nil {
			t.Fatal(err)
		}
		mk := func(pid string, status tally.InvoiceStatus, at time.Time) tally.Invoice {
			inv := tally.Invoice{CustomerID: c.ID, Billable: c.Billable, SubscriptionID: sub.ID, Provider: tally.ProviderFake,
				ProviderID: pid, ProviderCustomerID: c.ProviderID, ProviderSubscriptionID: "sub_1", Number: "N-" + pid, Status: status,
				Total: tally.USD(1000), AmountPaid: tally.USD(1000), AmountDue: tally.USD(0), AmountRefunded: tally.USD(0),
				HostedURL: "https://h/" + pid, PDFURL: "https://p/" + pid, PeriodStart: at, PeriodEnd: at.AddDate(0, 1, 0), PaidAt: at, CreatedAt: at}
			if err := st.SaveInvoice(ctx, &inv); err != nil {
				t.Fatal(err)
			}
			return inv
		}
		a := mk("in_1", tally.InvoicePaidStatus, now)
		b := mk("in_2", tally.InvoiceOpen, now.Add(time.Hour))
		b.ActionRequired = true
		if err := st.SaveInvoice(ctx, &b); err != nil {
			t.Fatal(err)
		}
		got, err := st.Invoice(ctx, a.ID)
		if err != nil || !reflect.DeepEqual(got, a) {
			t.Fatalf("Invoice = %+v, %v; want %+v", got, err, a)
		}
		if got, err = st.InvoiceByProviderID(ctx, tally.ProviderFake, "in_2"); err != nil || !reflect.DeepEqual(got, b) {
			t.Fatalf("InvoiceByProviderID = %+v, %v", got, err)
		}
		list, total, err := st.ListInvoices(ctx, tally.InvoiceQuery{Billable: c.Billable})
		if err != nil || total != 2 || list[0].ID != b.ID {
			t.Fatalf("ListInvoices = %+v (%d), %v", list, total, err)
		}
		open, _, err := st.ListInvoices(ctx, tally.InvoiceQuery{SubscriptionID: sub.ID, Status: tally.InvoiceOpen})
		if err != nil || len(open) != 1 || open[0].ID != b.ID {
			t.Fatalf("open invoices = %+v, %v", open, err)
		}
	})

	t.Run("PriceMappings", func(t *testing.T) {
		st := newStore(t)
		for _, m := range []tally.PriceMapping{
			{LookupKey: "b.monthly.v1", Provider: tally.ProviderFake, ProviderPriceID: "p1", ProviderProductID: "prod", Active: true},
			{LookupKey: "a.monthly.v1", Provider: tally.ProviderFake, ProviderPriceID: "p2", ProviderProductID: "prod", Active: true},
			{LookupKey: "a.monthly.v1", Provider: tally.ProviderStripe, ProviderPriceID: "price_x", Active: true},
			{LookupKey: "b.monthly.v1", Provider: tally.ProviderFake, ProviderPriceID: "p1", ProviderProductID: "prod", Active: false},
		} {
			if err := st.SavePriceMapping(ctx, m); err != nil {
				t.Fatal(err)
			}
		}
		got, err := st.PriceMappings(ctx, tally.ProviderFake)
		want := []tally.PriceMapping{
			{LookupKey: "a.monthly.v1", Provider: tally.ProviderFake, ProviderPriceID: "p2", ProviderProductID: "prod", Active: true},
			{LookupKey: "b.monthly.v1", Provider: tally.ProviderFake, ProviderPriceID: "p1", ProviderProductID: "prod", Active: false},
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("PriceMappings = %+v, %v", got, err)
		}
	})

	t.Run("WebhookEvents", func(t *testing.T) {
		st := newStore(t)
		e := tally.WebhookEvent{Provider: tally.ProviderFake, EventID: "evt_1", Type: "invoice.paid", ObjectType: tally.ObjectInvoice,
			ObjectID: "in_1", Payload: []byte(`{"id":"evt_1"}`), ReceivedAt: now}
		ins, err := st.InsertWebhookEvent(ctx, &e)
		if err != nil || !ins || e.ID == "" {
			t.Fatalf("insert: %v %v %q", ins, err, e.ID)
		}
		dup := e
		dup.ID = ""
		if ins, err := st.InsertWebhookEvent(ctx, &dup); err != nil || ins || dup.ID != e.ID {
			t.Fatalf("duplicate insert: %v %v %q", ins, err, dup.ID)
		}
		got, err := st.WebhookEvent(ctx, e.ID)
		if err != nil || !reflect.DeepEqual(got, e) {
			t.Fatalf("WebhookEvent = %+v, %v; want %+v", got, err, e)
		}
		e2 := tally.WebhookEvent{Provider: tally.ProviderFake, EventID: "evt_2", Type: "customer.subscription.updated",
			ObjectType: tally.ObjectSubscription, ObjectID: "sub_1", Payload: []byte(`{}`), ReceivedAt: now.Add(time.Second)}
		if _, err := st.InsertWebhookEvent(ctx, &e2); err != nil {
			t.Fatal(err)
		}
		e.Attempts, e.LastError = 1, "boom"
		if err := st.UpdateWebhookEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		e2.ProcessedAt, e2.Attempts, e2.ReplayedBy = Norm(now.Add(time.Minute)), 1, "ops@example.com"
		if err := st.UpdateWebhookEvent(ctx, e2); err != nil {
			t.Fatal(err)
		}
		if got, _ := st.WebhookEvent(ctx, e2.ID); !reflect.DeepEqual(got, e2) {
			t.Fatalf("after update %+v, want %+v", got, e2)
		}
		failed, _, err := st.ListWebhookEvents(ctx, tally.WebhookEventQuery{Failed: true})
		if err != nil || len(failed) != 1 || failed[0].ID != e.ID {
			t.Fatalf("failed = %+v, %v", failed, err)
		}
		all, total, err := st.ListWebhookEvents(ctx, tally.WebhookEventQuery{})
		if err != nil || total != 2 || all[0].ID != e2.ID {
			t.Fatalf("all = %+v (%d), %v", all, total, err)
		}
		var inserted atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ev := tally.WebhookEvent{Provider: tally.ProviderFake, EventID: "evt_race", Type: "x", ObjectType: tally.ObjectOther, Payload: []byte(`{}`), ReceivedAt: now}
				ok, err := st.InsertWebhookEvent(ctx, &ev)
				if err != nil {
					t.Error(err)
				}
				if ok {
					inserted.Add(1)
				}
			}()
		}
		wg.Wait()
		if inserted.Load() != 1 {
			t.Fatalf("concurrent duplicate inserts stored %d events", inserted.Load())
		}
	})

	t.Run("Usage", func(t *testing.T) {
		st := newStore(t)
		c := mustCustomer(t, st, "u1", "ada@example.com", now)
		for i, key := range []string{"k2", "k1", "k2"} {
			u := tally.UsageRecord{CustomerID: c.ID, Billable: c.Billable, Meter: "api_calls", Quantity: int64(i + 1),
				IdempotencyKey: key, OccurredAt: now.Add(time.Duration(-i) * time.Minute)}
			ins, err := st.InsertUsage(ctx, &u)
			if err != nil || ins != (i < 2) {
				t.Fatalf("insert %s: %v %v", key, ins, err)
			}
		}
		pending, err := st.PendingUsage(ctx, 10)
		if err != nil || len(pending) != 2 || pending[0].IdempotencyKey != "k1" {
			t.Fatalf("pending = %+v, %v", pending, err)
		}
		u := pending[0]
		u.ReportedAt, u.Attempts = now, 1
		if err := st.UpdateUsage(ctx, u); err != nil {
			t.Fatal(err)
		}
		pending, _ = st.PendingUsage(ctx, 10)
		if len(pending) != 1 || pending[0].IdempotencyKey != "k2" || pending[0].Billable != c.Billable {
			t.Fatalf("pending after report = %+v", pending)
		}
	})

	t.Run("GenericTrials", func(t *testing.T) {
		st := newStore(t)
		ref := tally.Ref("user", "u1")
		if _, err := st.GenericTrial(ctx, ref); !errors.Is(err, tally.ErrNotFound) {
			t.Fatalf("missing trial: %v", err)
		}
		g := tally.GenericTrial{Billable: ref, Plan: "basic", TrialEndsAt: now.Add(time.Hour), CreatedAt: now}
		if err := st.SaveGenericTrial(ctx, g); err != nil {
			t.Fatal(err)
		}
		g.TrialEndsAt = now.Add(48 * time.Hour)
		if err := st.SaveGenericTrial(ctx, g); err != nil {
			t.Fatal(err)
		}
		got, err := st.GenericTrial(ctx, ref)
		if err != nil || !got.TrialEndsAt.Equal(Norm(g.TrialEndsAt)) || got.Plan != "basic" {
			t.Fatalf("GenericTrial = %+v, %v", got, err)
		}
	})

	t.Run("Transactions", func(t *testing.T) {
		st := newStore(t)
		err := st.InTx(ctx, func(ctx context.Context, tx any) error {
			if tx == nil {
				t.Error("nil tx")
			}
			c := tally.Customer{Billable: tally.Ref("user", "rolled"), Provider: tally.ProviderFake, ProviderID: "cus_r", CreatedAt: now, UpdatedAt: now}
			if err := st.SaveCustomer(ctx, &c); err != nil {
				return err
			}
			if _, err := st.CustomerByProviderID(ctx, tally.ProviderFake, "cus_r"); err != nil {
				t.Errorf("own write not visible in tx: %v", err)
			}
			return errRollback
		})
		if !errors.Is(err, errRollback) {
			t.Fatalf("InTx = %v", err)
		}
		if _, err := st.CustomerByProviderID(ctx, tally.ProviderFake, "cus_r"); !errors.Is(err, tally.ErrNotFound) {
			t.Fatalf("rolled-back customer: %v", err)
		}
		err = st.InTx(ctx, func(ctx context.Context, outer any) error {
			return st.InTx(ctx, func(ctx context.Context, inner any) error {
				if inner != outer {
					t.Error("nested InTx did not join the outer transaction")
				}
				c := tally.Customer{Billable: tally.Ref("user", "kept"), Provider: tally.ProviderFake, ProviderID: "cus_k", CreatedAt: now, UpdatedAt: now}
				return st.SaveCustomer(ctx, &c)
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.CustomerByProviderID(ctx, tally.ProviderFake, "cus_k"); err != nil {
			t.Fatalf("committed customer: %v", err)
		}
	})

	t.Run("Metrics", func(t *testing.T) {
		st := newStore(t)
		c := mustCustomer(t, st, "u1", "ada@example.com", now)
		n := 0
		add := func(plan string, status tally.Status, items []tally.SubscriptionItem, mod func(*tally.Subscription)) {
			n++
			s := tally.Subscription{Billable: c.Billable, CustomerID: c.ID, Name: "s" + string(rune('a'+n)), Plan: plan,
				Provider: tally.ProviderFake, ProviderID: "sub_m" + string(rune('a'+n)), Status: status, Quantity: 1,
				Items: items, CreatedAt: now.Add(time.Duration(n) * time.Second), UpdatedAt: now}
			if mod != nil {
				mod(&s)
			}
			if err := st.SaveSubscription(ctx, &s); err != nil {
				t.Fatal(err)
			}
		}
		lic := func(amt tally.Money, q int64, iv tally.Interval) []tally.SubscriptionItem {
			return []tally.SubscriptionItem{{ProviderItemID: "si", PriceLookupKey: "k", Quantity: q, UnitAmount: amt, Interval: iv}}
		}
		metered := tally.SubscriptionItem{ProviderItemID: "si_m", PriceLookupKey: "m", Metered: true, UnitAmount: tally.USD(1), Interval: tally.IntervalMonth}
		add("basic", tally.StatusActive, append(lic(tally.USD(1000), 2, tally.IntervalMonth), metered), nil)
		add("pro", tally.StatusActive, lic(tally.USD(12000), 1, tally.IntervalYear), nil)
		add("basic", tally.StatusTrialing, lic(tally.USD(1000), 1, tally.IntervalMonth), func(s *tally.Subscription) { s.TrialEndsAt = now.Add(time.Hour) })
		add("basic", tally.StatusPastDue, lic(tally.USD(500), 1, tally.IntervalMonth), nil)
		add("basic", tally.StatusCanceled, lic(tally.USD(1000), 1, tally.IntervalMonth), func(s *tally.Subscription) { s.EndsAt = now.Add(-5 * 24 * time.Hour) })
		add("basic", tally.StatusCanceled, lic(tally.USD(1000), 1, tally.IntervalMonth), func(s *tally.Subscription) { s.EndsAt = now.Add(-40 * 24 * time.Hour) })
		add("pro", tally.StatusActive, lic(tally.USD(1000), 1, tally.IntervalMonth), func(s *tally.Subscription) { s.CompedUntil = now.Add(24 * time.Hour) })
		add("basic", tally.StatusActive, lic(tally.USD(300), 1, tally.IntervalMonth), func(s *tally.Subscription) {
			s.CancelAtPeriodEnd, s.EndsAt = true, now.Add(5*24*time.Hour)
		})
		add("euro", tally.StatusActive, lic(tally.EUR(700), 1, tally.IntervalMonth), nil)
		got, err := st.Metrics(ctx, tally.MetricsQuery{Now: now})
		want := tally.Metrics{
			MRR: tally.USD(3800), ARR: tally.USD(45600), Active: 4, Trialing: 1, PastDue: 1, OnGrace: 1, Comped: 1, Churned: 1,
			PlanMix: []tally.PlanCount{{Plan: "basic", Count: 4}, {Plan: "pro", Count: 2}, {Plan: "euro", Count: 1}},
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("Metrics =\n%+v, %v\nwant\n%+v", got, err, want)
		}
		if got.ChurnRateBP() != 1666 {
			t.Fatalf("churn %d bp, want 1666", got.ChurnRateBP())
		}
	})

	t.Run("MetricsCreatedBy", func(t *testing.T) {
		st := newStore(t)
		c := mustCustomer(t, st, "u1", "ada@example.com", now)
		for i, at := range []time.Time{now.Add(-48 * time.Hour), now.Add(-time.Hour)} {
			s := tally.Subscription{Billable: c.Billable, CustomerID: c.ID, Name: "s" + strconv.Itoa(i), Plan: "basic",
				Provider: tally.ProviderFake, ProviderID: "sub_c" + strconv.Itoa(i), Status: tally.StatusActive, Quantity: 1,
				Items:     []tally.SubscriptionItem{{ProviderItemID: "si", PriceLookupKey: "k", Quantity: 1, UnitAmount: tally.USD(1000), Interval: tally.IntervalMonth}},
				CreatedAt: at, UpdatedAt: at}
			if err := st.SaveSubscription(ctx, &s); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range []struct {
			by     time.Time
			active int
		}{{time.Time{}, 2}, {now, 2}, {now.Add(-2 * time.Hour), 1}, {now.Add(-72 * time.Hour), 0}} {
			got, err := st.Metrics(ctx, tally.MetricsQuery{Now: now, CreatedBy: tc.by})
			if err != nil || got.Active != tc.active || got.MRR != tally.USD(int64(tc.active)*1000) || len(got.PlanMix) != min(tc.active, 1) {
				t.Errorf("Metrics(CreatedBy %v) = %+v, %v; want %d active", tc.by, got, err, tc.active)
			}
		}
	})

	runCreditContract(t, newStore, now)
}
