package tallytest

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/fletchhq/tally"
)

// ProviderHarness is what RunProviderContract needs from a driver's test.
type ProviderHarness struct {
	Provider tally.Provider
	// Now is the provider's clock.
	Now func() time.Time
	// Sign returns the headers of a valid delivery of body signed at at.
	Sign func(body []byte, at time.Time) http.Header
	// EventBody returns a provider webhook body for an event about an
	// object.
	EventBody func(id, eventType string, ot tally.ObjectType, objectID string) []byte
	// Prices maps lookup keys to provider price IDs for providers that do
	// not implement tally.CatalogSyncer.
	Prices map[string]string
}

// ContractCatalog is the catalog the provider contract runs against: a
// versioned plan with a legacy price, a per-seat plan, and a metered plan.
func ContractCatalog() *tally.Catalog {
	return tally.NewCatalog(
		tally.Plan("basic", "Basic", tally.Version(2),
			tally.Monthly(tally.USD(1000)), tally.Yearly(tally.USD(10000)),
			tally.Monthly(tally.USD(800), tally.Version(1))),
		tally.Plan("team", "Team", tally.PerSeat(), tally.Monthly(tally.USD(500))),
		tally.Plan("api", "API", tally.Metered("api_calls", tally.PerUnit(tally.USD(1)), tally.Meter("api_calls"))),
	)
}

func contractCatalogWithExtra() *tally.Catalog {
	return tally.NewCatalog(append(ContractCatalog().Plans(), tally.Plan("gone", "Gone", tally.Monthly(tally.USD(100))))...)
}

func licensedKeys(s tally.Subscription) []string {
	var out []string
	for _, it := range s.Items {
		if !it.Metered {
			out = append(out, it.PriceLookupKey)
		}
	}
	return out
}

// RunProviderContract checks that a provider driver behaves as tally
// expects. Optional capabilities the provider lacks are skipped.
func RunProviderContract(t *testing.T, newHarness func(t *testing.T) ProviderHarness) {
	t.Helper()
	ctx := context.Background()
	h := newHarness(t)
	p := h.Provider
	prices := map[string]string{}
	for k, v := range h.Prices {
		prices[k] = v
	}
	var cust string
	price := func(t *testing.T, key string) string {
		t.Helper()
		id, ok := prices[key]
		if !ok {
			t.Fatalf("no provider price for %s", key)
		}
		return id
	}

	t.Run("Name", func(t *testing.T) {
		if p.Name() == "" {
			t.Fatal("empty provider name")
		}
	})

	t.Run("Customer", func(t *testing.T) {
		b := Billable{Ref: tally.Ref("user", "contract_1"), Email: "a@example.com", Name: "Ada"}
		id, err := p.EnsureCustomer(ctx, b, "")
		if err != nil || id == "" {
			t.Fatalf("EnsureCustomer = %q, %v", id, err)
		}
		b.Email = "ada@example.com"
		again, err := p.EnsureCustomer(ctx, b, id)
		if err != nil || again != id {
			t.Fatalf("EnsureCustomer(existing) = %q, %v; want %q", again, err, id)
		}
		cust = id
	})

	t.Run("SyncCatalog", func(t *testing.T) {
		cs, ok := p.(tally.CatalogSyncer)
		if !ok {
			t.Skip("provider has no catalog sync")
		}
		dry, err := cs.SyncCatalog(ctx, contractCatalogWithExtra(), tally.SyncOptions{DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range dry.Actions {
			if a.Kind != tally.SyncCreate {
				t.Fatalf("dry run on an empty provider: %+v", a)
			}
		}
		first, err := cs.SyncCatalog(ctx, contractCatalogWithExtra(), tally.SyncOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(first.Mappings) != len(contractCatalogWithExtra().Prices()) {
			t.Fatalf("got %d mappings, want one per price", len(first.Mappings))
		}
		ids := map[string]string{}
		for _, m := range first.Mappings {
			if m.ProviderPriceID == "" || !m.Active {
				t.Fatalf("mapping %+v has no price or is inactive", m)
			}
			ids[m.LookupKey] = m.ProviderPriceID
		}
		dry2, err := cs.SyncCatalog(ctx, contractCatalogWithExtra(), tally.SyncOptions{DryRun: true, Existing: first.Mappings})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range dry2.Actions {
			if a.Kind != tally.SyncKeep {
				t.Fatalf("second dry run changed %+v", a)
			}
		}
		second, err := cs.SyncCatalog(ctx, ContractCatalog(), tally.SyncOptions{Existing: first.Mappings})
		if err != nil {
			t.Fatal(err)
		}
		archived := false
		for _, a := range second.Actions {
			switch {
			case a.LookupKey == "gone.monthly.v1":
				archived = a.Kind == tally.SyncArchive
			case a.Kind != tally.SyncKeep || a.ProviderPriceID != ids[a.LookupKey]:
				t.Fatalf("resync of an unchanged price: %+v, want keep %s", a, ids[a.LookupKey])
			}
		}
		if !archived {
			t.Fatalf("price missing from the catalog was not archived: %+v", second.Actions)
		}
		for _, m := range second.Mappings {
			if m.Active {
				prices[m.LookupKey] = m.ProviderPriceID
			}
		}
	})

	t.Run("Checkout", func(t *testing.T) {
		r, err := p.Checkout(ctx, tally.ProviderCheckout{
			Mode: tally.CheckoutSubscription, Customer: cust, SuccessURL: "https://app.test/ok", CancelURL: "https://app.test/no",
			Items:                []tally.CheckoutItem{{PriceID: price(t, "basic.monthly.v2"), Quantity: 1}},
			TrialEnd:             h.Now().Add(14 * 24 * time.Hour),
			SubscriptionMetadata: map[string]string{tally.MetaBillable: "user:contract_1"},
			IdempotencyKey:       "contract-checkout-1",
		})
		if errors.Is(err, tally.ErrUnsupported) {
			t.Skip("provider has no hosted checkout")
		}
		if err != nil || r.URL == "" || r.ID == "" {
			t.Fatalf("Checkout = %+v, %v", r, err)
		}
		res, err := p.CheckoutSession(ctx, r.ID)
		if err != nil || res.ID != r.ID || res.Status != "open" {
			t.Fatalf("CheckoutSession = %+v, %v", res, err)
		}
		pwyw, err := p.Checkout(ctx, tally.ProviderCheckout{
			Mode: tally.CheckoutPayment, Customer: cust, SuccessURL: "https://app.test/ok",
			Items: []tally.CheckoutItem{{Name: "Sayso", Amount: tally.USD(500), Quantity: 1,
				CustomAmount: &tally.CustomAmount{Min: tally.USD(100), Max: tally.USD(10000), Suggested: tally.USD(500)}}},
		})
		if err != nil || pwyw.URL == "" {
			t.Fatalf("pay-what-you-want Checkout = %+v, %v", pwyw, err)
		}
	})

	t.Run("Portal", func(t *testing.T) {
		r, err := p.Portal(ctx, cust, "https://app.test/billing")
		if errors.Is(err, tally.ErrUnsupported) {
			t.Skip("provider has no portal")
		}
		if err != nil || r.URL == "" {
			t.Fatalf("Portal = %+v, %v", r, err)
		}
	})

	var created []string
	mgr, hasMgr := p.(tally.SubscriptionManager)

	t.Run("SubscriptionLifecycle", func(t *testing.T) {
		if !hasMgr {
			t.Skip("provider has no subscription management")
		}
		trialEnd := h.Now().Add(7 * 24 * time.Hour).Truncate(time.Second)
		s, err := mgr.CreateSubscription(ctx, tally.CreateSubscription{
			Customer: cust, Prices: []tally.SubscriptionPrice{{PriceID: price(t, "basic.monthly.v2"), Quantity: 1}},
			TrialEnd: trialEnd, Metadata: map[string]string{"k": "v"}, IdempotencyKey: "contract-create-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		created = append(created, s.ProviderID)
		if s.Status != tally.StatusTrialing || s.TrialEndsAt.Unix() != trialEnd.Unix() || s.ProviderCustomerID != cust || s.Metadata["k"] != "v" {
			t.Fatalf("created %+v", s)
		}
		if got := licensedKeys(s); !slices.Equal(got, []string{"basic.monthly.v2"}) || s.Items[0].ProviderPriceID != price(t, "basic.monthly.v2") {
			t.Fatalf("items %+v", s.Items)
		}
		got, err := p.Subscription(ctx, s.ProviderID)
		if err != nil || got.Status != s.Status || !slices.Equal(licensedKeys(got), licensedKeys(s)) {
			t.Fatalf("Subscription = %+v, %v", got, err)
		}
		s, err = mgr.SwapSubscription(ctx, tally.SwapRequest{
			SubscriptionID: s.ProviderID, Prices: []tally.SubscriptionPrice{{PriceID: price(t, "team.monthly.v1"), Quantity: 3}},
		})
		if err != nil || !slices.Equal(licensedKeys(s), []string{"team.monthly.v1"}) || s.Quantity != 3 {
			t.Fatalf("Swap = %+v, %v", s, err)
		}
		if _, err := mgr.PreviewSwap(ctx, tally.SwapRequest{
			SubscriptionID: s.ProviderID, Prices: []tally.SubscriptionPrice{{PriceID: price(t, "basic.yearly.v2"), Quantity: 1}},
		}); err != nil {
			t.Fatalf("PreviewSwap: %v", err)
		}
		if s, err = mgr.UpdateQuantity(ctx, s.ProviderID, 5, tally.ProrationDefault, "contract-qty-1"); err != nil || s.Quantity != 5 {
			t.Fatalf("UpdateQuantity = %+v, %v", s, err)
		}
		if s, err = mgr.CancelSubscription(ctx, s.ProviderID, true); err != nil || !s.CancelAtPeriodEnd || s.EndsAt.IsZero() || s.Status.Ended() {
			t.Fatalf("Cancel at period end = %+v, %v", s, err)
		}
		if s, err = mgr.ResumeSubscription(ctx, s.ProviderID); err != nil || s.CancelAtPeriodEnd {
			t.Fatalf("Resume = %+v, %v", s, err)
		}
		until := h.Now().Add(10 * 24 * time.Hour).Truncate(time.Second)
		if s, err = mgr.ExtendTrial(ctx, s.ProviderID, until); err != nil || s.TrialEndsAt.Unix() != until.Unix() {
			t.Fatalf("ExtendTrial = %+v, %v", s, err)
		}
		if s, err = mgr.CancelSubscription(ctx, s.ProviderID, false); err != nil || s.Status != tally.StatusCanceled {
			t.Fatalf("Cancel now = %+v, %v", s, err)
		}
	})

	var paidInvoice tally.Invoice
	t.Run("ChargeAndInvoices", func(t *testing.T) {
		if !hasMgr {
			t.Skip("provider has no subscription management")
		}
		s, err := mgr.CreateSubscription(ctx, tally.CreateSubscription{
			Customer: cust, Prices: []tally.SubscriptionPrice{{PriceID: price(t, "basic.monthly.v1"), Quantity: 1}},
		})
		if err != nil || s.Status != tally.StatusActive {
			t.Fatalf("Create without trial = %+v, %v", s, err)
		}
		created = append(created, s.ProviderID)
		iv, ok := p.(tally.Invoicer)
		if !ok {
			t.Skip("provider lists no invoices")
		}
		invs, err := iv.Invoices(ctx, cust, tally.Page{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(invs, func(in tally.Invoice) bool {
			return in.ProviderSubscriptionID == s.ProviderID && in.Status == tally.InvoicePaidStatus
		})
		if i < 0 {
			t.Fatalf("no paid invoice for %s in %+v", s.ProviderID, invs)
		}
		paidInvoice = invs[i]
		if paidInvoice.AmountPaid != tally.USD(800) {
			t.Fatalf("paid %v, want the legacy price $8.00", paidInvoice.AmountPaid)
		}
		got, err := iv.Invoice(ctx, paidInvoice.ProviderID)
		if err != nil || got.ProviderID != paidInvoice.ProviderID || got.ProviderCustomerID != cust {
			t.Fatalf("Invoice = %+v, %v", got, err)
		}
		if _, err := iv.UpcomingInvoice(ctx, cust, s.ProviderID); err != nil {
			t.Fatalf("UpcomingInvoice: %v", err)
		}
	})

	t.Run("Refund", func(t *testing.T) {
		rf, ok := p.(tally.Refunder)
		if !ok || paidInvoice.ProviderID == "" {
			t.Skip("provider has no refunds or no paid invoice")
		}
		r, err := rf.Refund(ctx, tally.RefundRequest{Invoice: paidInvoice.ProviderID, Amount: tally.USD(300), Reason: "requested_by_customer", IdempotencyKey: "contract-refund-1"})
		if err != nil || r.ID == "" || r.Amount != tally.USD(300) {
			t.Fatalf("Refund = %+v, %v", r, err)
		}
		if _, err := rf.Refund(ctx, tally.RefundRequest{Invoice: paidInvoice.ProviderID, Amount: tally.USD(600), IdempotencyKey: "contract-refund-2"}); err == nil {
			t.Fatal("refund beyond the amount left was accepted")
		}
	})

	t.Run("MeteredSwap", func(t *testing.T) {
		if !hasMgr {
			t.Skip("provider has no subscription management")
		}
		s, err := mgr.CreateSubscription(ctx, tally.CreateSubscription{
			Customer: cust, Prices: []tally.SubscriptionPrice{{PriceID: price(t, "api.api_calls.v1"), Metered: true}},
		})
		if err != nil || len(s.Items) != 1 || !s.Items[0].Metered {
			t.Fatalf("Create metered = %+v, %v", s, err)
		}
		created = append(created, s.ProviderID)
		s, err = mgr.SwapSubscription(ctx, tally.SwapRequest{
			SubscriptionID: s.ProviderID, Prices: []tally.SubscriptionPrice{{PriceID: price(t, "basic.monthly.v2"), Quantity: 1}},
		})
		if err != nil || len(s.Items) != 1 || s.Items[0].Metered || s.Items[0].PriceLookupKey != "basic.monthly.v2" {
			t.Fatalf("metered swap = %+v, %v", s, err)
		}
	})

	t.Run("Metering", func(t *testing.T) {
		m, ok := p.(tally.Meterer)
		if !ok {
			t.Skip("provider has no metering")
		}
		now := h.Now()
		for _, e := range []tally.MeterEvent{
			{Customer: cust, EventName: "api_calls", Quantity: 5, Identifier: "contract-u1", Timestamp: now},
			{Customer: cust, EventName: "api_calls", Quantity: 5, Identifier: "contract-u1", Timestamp: now},
			{Customer: cust, EventName: "api_calls", Quantity: 2, Identifier: "contract-u2", Timestamp: now},
		} {
			if err := m.ReportUsage(ctx, e); err != nil {
				t.Fatal(err)
			}
		}
		sum, err := m.UsageSummary(ctx, tally.UsageQuery{Customer: cust, EventName: "api_calls", Start: now.Add(-time.Hour), End: now.Add(time.Hour)})
		if err != nil || sum.Quantity != 7 {
			t.Fatalf("UsageSummary = %+v, %v; want 7 (duplicate identifier counted once)", sum, err)
		}
	})

	t.Run("PaymentMethod", func(t *testing.T) {
		pm, ok := p.(tally.PaymentMethods)
		if !ok {
			t.Skip("provider has no payment methods")
		}
		if _, err := pm.DefaultPaymentMethod(ctx, cust); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("ListSubscriptions", func(t *testing.T) {
		l, ok := p.(tally.SubscriptionLister)
		if !ok || len(created) == 0 {
			t.Skip("provider cannot list subscriptions")
		}
		var seen []string
		if err := l.ListSubscriptionsSince(ctx, time.Time{}, func(s tally.Subscription) error {
			seen = append(seen, s.ProviderID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, id := range created {
			if !slices.Contains(seen, id) {
				t.Fatalf("listing missed %s: %v", id, seen)
			}
		}
	})

	t.Run("Webhook", func(t *testing.T) {
		body := h.EventBody("evt_contract_1", "customer.subscription.updated", tally.ObjectSubscription, "sub_contract")
		e, err := p.Webhook().Decode(h.Sign(body, h.Now()), body)
		if err != nil {
			t.Fatal(err)
		}
		if e.ID != "evt_contract_1" || e.Type != "customer.subscription.updated" || e.ObjectType != tally.ObjectSubscription || e.ObjectID != "sub_contract" {
			t.Fatalf("decoded %+v", e)
		}
		tampered := append(slices.Clone(body), ' ')
		if _, err := p.Webhook().Decode(h.Sign(body, h.Now()), tampered); !errors.Is(err, tally.ErrBadSignature) {
			t.Fatalf("tampered body: %v, want ErrBadSignature", err)
		}
		if _, err := p.Webhook().Decode(h.Sign(body, h.Now().Add(-time.Hour)), body); !errors.Is(err, tally.ErrBadSignature) {
			t.Fatalf("stale signature: %v, want ErrBadSignature", err)
		}
		if _, err := p.Webhook().Decode(http.Header{}, body); !errors.Is(err, tally.ErrBadSignature) {
			t.Fatalf("missing signature: %v, want ErrBadSignature", err)
		}
	})
}
