package tally_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/tallytest"
)

type creditLog struct{ events []tally.DomainEvent }

func (l *creditLog) listen(_ context.Context, _ any, e tally.DomainEvent) error {
	l.events = append(l.events, e)
	return nil
}

func (l *creditLog) names() []string {
	var out []string
	for _, e := range l.events {
		out = append(out, e.EventName())
	}
	l.events = nil
	return out
}

func TestCreditsGrantDebitAndLowBalance(t *testing.T) {
	clock := tallytest.NewClock(time.Date(2027, 1, 5, 16, 0, 0, 0, time.UTC))
	log := &creditLog{}
	svc := tally.New(tallytest.NewFakeProvider(clock), tallytest.NewMemoryStore(),
		tally.WithClock(clock.Now), tally.WithListener(log.listen), tally.WithLowBalanceThreshold(25))
	ref := tally.Ref("team", "9")

	g, err := svc.GrantCredits(ctx, ref, tally.CreditGrantParams{Amount: 100, Reason: "top-up", IdempotencyKey: "order_1"})
	if err != nil || g.BalanceAfter != 100 || g.Delta != 100 {
		t.Fatalf("GrantCredits = %+v, %v", g, err)
	}
	if got := log.names(); !slices.Equal(got, []string{"credits.granted"}) {
		t.Fatalf("grant events = %v", got)
	}
	if again, err := svc.GrantCredits(ctx, ref, tally.CreditGrantParams{Amount: 100, IdempotencyKey: "order_1"}); err != nil || again.ID != g.ID {
		t.Fatalf("replayed grant = %+v, %v", again, err)
	}
	if got := log.names(); len(got) != 0 {
		t.Fatalf("a replayed grant sent %v", got)
	}

	clock.Advance(time.Minute)
	d, err := svc.DebitCredits(ctx, ref, tally.CreditDebitParams{Amount: 70, Reason: "reports"})
	if err != nil || d.BalanceAfter != 30 || d.Delta != -70 {
		t.Fatalf("DebitCredits = %+v, %v", d, err)
	}
	if got := log.names(); !slices.Equal(got, []string{"credits.debited"}) {
		t.Fatalf("debit above the threshold sent %v", got)
	}
	if _, err := svc.DebitCredits(ctx, ref, tally.CreditDebitParams{Amount: 10}); err != nil {
		t.Fatal(err)
	}
	evs := log.events
	if got := log.names(); !slices.Equal(got, []string{"credits.debited", "credits.low_balance"}) {
		t.Fatalf("debit crossing the threshold sent %v", got)
	}
	if low := evs[1].(tally.CreditsLowBalance); low.Balance != 20 || low.Threshold != 25 || low.BillableRef() != ref {
		t.Fatalf("low balance event = %+v", low)
	}
	if _, err := svc.DebitCredits(ctx, ref, tally.CreditDebitParams{Amount: 5}); err != nil {
		t.Fatal(err)
	}
	if got := log.names(); !slices.Equal(got, []string{"credits.debited"}) {
		t.Fatalf("a debit already below the threshold sent %v", got)
	}

	if _, err := svc.DebitCredits(ctx, ref, tally.CreditDebitParams{Amount: 16}); !errors.Is(err, tally.ErrInsufficientCredits) {
		t.Fatalf("overdraw = %v", err)
	}
	if got := log.names(); len(got) != 0 {
		t.Fatalf("a refused debit sent %v", got)
	}
	if _, err := svc.DebitCredits(ctx, ref, tally.CreditDebitParams{Amount: 0}); !errors.Is(err, tally.ErrCreditAmount) {
		t.Fatalf("zero debit = %v", err)
	}
	if bal, err := svc.CreditBalance(ctx, ref); err != nil || bal != 15 {
		t.Fatalf("CreditBalance = %d, %v", bal, err)
	}
	led, err := svc.CreditLedger(ctx, ref, tally.Page{})
	if err != nil || len(led) != 4 || led[3].ID != g.ID {
		t.Fatalf("CreditLedger = %+v, %v", led, err)
	}
}

func TestCreditsExpireAndFailClosed(t *testing.T) {
	clock := tallytest.NewClock(time.Date(2027, 1, 5, 16, 0, 0, 0, time.UTC))
	svc := tally.New(tallytest.NewFakeProvider(clock), tallytest.NewMemoryStore(), tally.WithClock(clock.Now))
	ref := tally.Ref("user", "1")
	exp := clock.Now().Add(24 * time.Hour)
	if _, err := svc.GrantCredits(ctx, ref, tally.CreditGrantParams{Amount: 50, ExpiresAt: &exp}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(25 * time.Hour)
	if bal, _ := svc.CreditBalance(ctx, ref); bal != 0 {
		t.Fatalf("balance after expiry = %d", bal)
	}
	if _, err := svc.DebitCredits(ctx, ref, tally.CreditDebitParams{Amount: 1}); !errors.Is(err, tally.ErrInsufficientCredits) {
		t.Fatalf("debit of expired credits = %v", err)
	}
}

// noCredits is a Store without the credit ledger capability.
type noCredits struct{ tally.Store }

func TestCreditsNeedACreditStore(t *testing.T) {
	clock := tallytest.NewClock(time.Date(2027, 1, 5, 16, 0, 0, 0, time.UTC))
	svc := tally.New(tallytest.NewFakeProvider(clock), noCredits{tallytest.NewMemoryStore()})
	if _, err := svc.GrantCredits(ctx, tally.Ref("user", "1"), tally.CreditGrantParams{Amount: 1}); !errors.Is(err, tally.ErrUnsupported) {
		t.Fatalf("GrantCredits without a CreditStore = %v", err)
	}
}

func TestAvailableCreditsDrawsSoonestExpiringFirst(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	day := func(n int) *time.Time { x := t0.AddDate(0, 0, n); return &x }
	led := []tally.CreditEntry{
		{Delta: 10, CreatedAt: t0},
		{Delta: 10, ExpiresAt: day(10), CreatedAt: t0},
		{Delta: 10, ExpiresAt: day(5), CreatedAt: t0},
		{Delta: -15, CreatedAt: t0.Add(time.Hour)},
	}
	for _, tc := range []struct {
		at   time.Time
		want int64
	}{
		{t0, 30},
		{t0.Add(2 * time.Hour), 15},
		{*day(6), 15},
		{*day(11), 10},
	} {
		if got := tally.AvailableCredits(led, tc.at); got != tc.want {
			t.Errorf("AvailableCredits at %v = %d, want %d", tc.at, got, tc.want)
		}
	}
}
