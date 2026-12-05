package tally_test

import (
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/tally"
)

func TestMoneyFormat(t *testing.T) {
	for _, tc := range []struct {
		m    tally.Money
		want string
	}{
		{tally.USD(4900), "$49.00"},
		{tally.USD(123456789), "$1,234,567.89"},
		{tally.USD(-5), "-$0.05"},
		{tally.EUR(1250), "€12.50"},
		{tally.NewMoney(500, "jpy"), "¥500"},
		{tally.NewMoney(1200, "CHF"), "12.00 CHF"},
	} {
		if got := tc.m.Format(); got != tc.want {
			t.Errorf("%+v.Format() = %q, want %q", tc.m, got, tc.want)
		}
	}
	if _, err := tally.USD(1).Add(tally.EUR(1)); err == nil {
		t.Error("adding USD to EUR succeeded")
	}
}

func TestCatalogVersionsAndLookupKeys(t *testing.T) {
	c := tally.NewCatalog(
		tally.Plan("seller", "Seller", tally.Version(2), tally.TrialDays(14),
			tally.Monthly(tally.USD(5900)), tally.Yearly(tally.USD(59000)),
			tally.Monthly(tally.USD(4900), tally.Version(1)), tally.Yearly(tally.USD(49000), tally.Version(1)),
			tally.Features("seller_tools"), tally.Limit("active_listings", 40)),
		tally.Plan("team", "Team", tally.PerSeat(), tally.MinSeats(2), tally.MaxSeats(50), tally.Monthly(tally.USD(1200))),
		tally.Plan("api", "API", tally.Metered("api_calls", tally.PerUnit(tally.USD(1)))),
		tally.Addon("support", "Priority support", tally.Monthly(tally.USD(2000))),
	)
	var keys []string
	for _, p := range c.Prices() {
		keys = append(keys, p.LookupKey())
	}
	want := "seller.monthly.v2 seller.yearly.v2 seller.monthly.v1 seller.yearly.v1 team.monthly.v1 api.api_calls.v1 support.monthly.v1"
	if got := strings.Join(keys, " "); got != want {
		t.Fatalf("lookup keys = %s\nwant %s", got, want)
	}
	seller, _ := c.Plan("seller")
	cur, _ := seller.Price(tally.IntervalMonth)
	if cur.Version != 2 || cur.Amount != tally.USD(5900) || cur.Legacy {
		t.Fatalf("current monthly = %+v", cur)
	}
	if old, _ := c.Price("seller.monthly.v1"); !old.Legacy || old.Plan != "seller" {
		t.Fatalf("v1 = %+v, want legacy seller price", old)
	}
	team, _ := c.Plan("team")
	if p, _ := team.Price(tally.IntervalMonth); !p.PerSeat {
		t.Fatal("plan-level PerSeat did not reach the price")
	}
	api, _ := c.Plan("api")
	if m := api.MeteredPrices(); len(m) != 1 || m[0].MeterEvent != "api_calls" {
		t.Fatalf("metered = %+v", m)
	}
	if v, ok := seller.LimitValue("active_listings"); !ok || v != 40 || !seller.HasFeature("seller_tools") {
		t.Fatal("entitlements lost")
	}
}

func TestCatalogRejectsInvalid(t *testing.T) {
	for name, plans := range map[string][]*tally.PlanDef{
		"bad key":        {tally.Plan("Seller.Pro", "x")},
		"duplicate plan": {tally.Plan("a", "A"), tally.Plan("a", "A")},
		"duplicate key":  {tally.Plan("a", "A", tally.Monthly(tally.USD(1)), tally.Monthly(tally.USD(2)))},
		"no unit price":  {tally.Plan("a", "A", tally.Metered("calls"))},
		"no currency":    {tally.Plan("a", "A", tally.Monthly(tally.Money{Amount: 5}))},
		"seat bounds":    {tally.Plan("a", "A", tally.MinSeats(5), tally.MaxSeats(2))},
	} {
		if _, err := tally.BuildCatalog(plans...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSubscriptionPredicates(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	for _, tc := range []struct {
		name                  string
		s                     tally.Subscription
		policy                tally.PastDuePolicy
		valid, trial, grace   bool
		ended, pastDue, recur bool
	}{
		{"trialing", tally.Subscription{Status: tally.StatusTrialing, TrialEndsAt: now.Add(day)}, tally.PastDueBlock, true, true, false, false, false, true},
		{"trial lapsed", tally.Subscription{Status: tally.StatusTrialing, TrialEndsAt: now.Add(-day)}, tally.PastDueBlock, false, false, false, false, false, false},
		{"active", tally.Subscription{Status: tally.StatusActive}, tally.PastDueBlock, true, false, false, false, false, true},
		{"grace", tally.Subscription{Status: tally.StatusActive, CancelAtPeriodEnd: true, EndsAt: now.Add(day)}, tally.PastDueBlock, true, false, true, false, false, false},
		{"grace over", tally.Subscription{Status: tally.StatusActive, CancelAtPeriodEnd: true, EndsAt: now.Add(-day)}, tally.PastDueBlock, false, false, false, true, false, false},
		{"past due allowed", tally.Subscription{Status: tally.StatusPastDue, PastDueSince: now.Add(-3 * day)}, tally.PastDueAllow, true, false, false, false, true, false},
		{"past due blocked", tally.Subscription{Status: tally.StatusPastDue, PastDueSince: now.Add(-3 * day)}, tally.PastDueBlock, false, false, false, false, true, false},
		{"past due within 7d", tally.Subscription{Status: tally.StatusPastDue, PastDueSince: now.Add(-3 * day)}, tally.PastDueAllowFor(7 * day), true, false, false, false, true, false},
		{"past due beyond 7d", tally.Subscription{Status: tally.StatusPastDue, PastDueSince: now.Add(-8 * day)}, tally.PastDueAllowFor(7 * day), false, false, false, false, true, false},
		{"canceled", tally.Subscription{Status: tally.StatusCanceled, EndsAt: now.Add(-day)}, tally.PastDueAllow, false, false, false, true, false, false},
		{"comped canceled", tally.Subscription{Status: tally.StatusCanceled, CompedUntil: now.Add(day)}, tally.PastDueBlock, true, false, false, false, false, false},
		{"incomplete", tally.Subscription{Status: tally.StatusIncomplete}, tally.PastDueAllow, false, false, false, false, false, false},
	} {
		s := tc.s
		got := []bool{s.Valid(now, tc.policy), s.OnTrial(now), s.OnGracePeriod(now), s.Ended(now), s.PastDue(), s.Recurring(now)}
		want := []bool{tc.valid, tc.trial, tc.grace, tc.ended, tc.pastDue, tc.recur}
		for i, name := range []string{"Valid", "OnTrial", "OnGracePeriod", "Ended", "PastDue", "Recurring"} {
			if got[i] != want[i] {
				t.Errorf("%s: %s = %v, want %v", tc.name, name, got[i], want[i])
			}
		}
	}
}

func names(evs []tally.DomainEvent) string {
	var out []string
	for _, e := range evs {
		out = append(out, e.EventName())
	}
	return strings.Join(out, ",")
}

func TestApply(t *testing.T) {
	base := tally.Subscription{Plan: "seller", Status: tally.StatusTrialing, Quantity: 1}
	with := func(f func(*tally.Subscription)) tally.Subscription {
		s := base.Clone()
		f(&s)
		return s
	}
	for _, tc := range []struct {
		name string
		prev *tally.Subscription
		next tally.Subscription
		want string
	}{
		{"new trial", nil, base, "subscription.started"},
		{"new incomplete", nil, with(func(s *tally.Subscription) { s.Status = tally.StatusIncomplete }), ""},
		{"same state", &base, base, ""},
		{"incomplete paid", ptr(with(func(s *tally.Subscription) { s.Status = tally.StatusIncomplete })), with(func(s *tally.Subscription) { s.Status = tally.StatusActive }), "subscription.started"},
		{"swap and seats", &base, with(func(s *tally.Subscription) { s.Plan, s.Quantity = "both", 3 }), "subscription.swapped,subscription.quantity_changed"},
		{"payment failed", &base, with(func(s *tally.Subscription) { s.Status = tally.StatusPastDue }), "subscription.payment_failed"},
		{"cancel at period end", &base, with(func(s *tally.Subscription) { s.CancelAtPeriodEnd = true }), "subscription.canceled"},
		{"resume", ptr(with(func(s *tally.Subscription) { s.CancelAtPeriodEnd = true })), base, "subscription.resumed"},
		{"grace ends", ptr(with(func(s *tally.Subscription) { s.CancelAtPeriodEnd = true })), with(func(s *tally.Subscription) { s.CancelAtPeriodEnd, s.Status = true, tally.StatusCanceled }), "subscription.ended"},
		{"cancel now", &base, with(func(s *tally.Subscription) { s.Status = tally.StatusCanceled }), "subscription.canceled,subscription.ended"},
		{"comp", &base, with(func(s *tally.Subscription) { s.CompedUntil = time.Unix(1e10, 0) }), "subscription.comped"},
		{"unpause", ptr(with(func(s *tally.Subscription) { s.Status = tally.StatusPaused })), with(func(s *tally.Subscription) { s.Status = tally.StatusActive }), "subscription.resumed"},
	} {
		if got := names(tally.Apply(tc.prev, tc.next)); got != tc.want {
			t.Errorf("%s: events %q, want %q", tc.name, got, tc.want)
		}
	}
}

func ptr[T any](v T) *T { return &v }
