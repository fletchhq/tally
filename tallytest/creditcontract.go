package tallytest

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/tally"
)

// runCreditContract is the tally.CreditStore part of RunStoreContract.
func runCreditContract(t *testing.T, newStore func(t *testing.T) tally.Store, now time.Time) {
	t.Helper()
	ctx := context.Background()
	creditStore := func(t *testing.T) tally.CreditStore {
		t.Helper()
		cs, ok := newStore(t).(tally.CreditStore)
		if !ok {
			t.Skip("the store is not a tally.CreditStore")
		}
		return cs
	}
	ada, bob := tally.Ref("user", "ada"), tally.Ref("user", "bob")
	at := func(d time.Duration) *time.Time { x := now.Add(d); return &x }
	grant := func(t *testing.T, cs tally.CreditStore, e tally.CreditEntry) tally.CreditEntry {
		t.Helper()
		if ok, err := cs.RecordCreditGrant(ctx, &e); err != nil || !ok || e.ID == "" {
			t.Fatalf("RecordCreditGrant = %v, %v, id %q", ok, err, e.ID)
		}
		return e
	}
	balance := func(t *testing.T, cs tally.CreditStore, ref tally.BillableRef, asOf time.Time) int64 {
		t.Helper()
		n, err := cs.CreditBalance(ctx, ref, asOf)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("CreditLedger", func(t *testing.T) {
		cs := creditStore(t)
		g1 := grant(t, cs, tally.CreditEntry{Billable: ada, Delta: 100, Reason: "top-up", Ref: "order_1", CreatedAt: now})
		g2 := grant(t, cs, tally.CreditEntry{Billable: ada, Delta: 50, Reason: "promo", ExpiresAt: at(time.Hour), CreatedAt: now.Add(time.Second)})
		grant(t, cs, tally.CreditEntry{Billable: bob, Delta: 7, CreatedAt: now})
		if g1.BalanceAfter != 100 || g2.BalanceAfter != 150 {
			t.Fatalf("grant balances = %d, %d", g1.BalanceAfter, g2.BalanceAfter)
		}
		d := tally.CreditEntry{Billable: ada, Delta: -30, Reason: "api", Ref: "req_1", CreatedAt: now.Add(2 * time.Second)}
		if ok, err := cs.RecordCreditDebit(ctx, &d); err != nil || !ok || d.BalanceAfter != 120 {
			t.Fatalf("debit = %v, %v, %+v", ok, err, d)
		}
		over := tally.CreditEntry{Billable: ada, Delta: -121, CreatedAt: now.Add(3 * time.Second)}
		if ok, err := cs.RecordCreditDebit(ctx, &over); !errors.Is(err, tally.ErrInsufficientCredits) || ok {
			t.Fatalf("overdraw = %v, %v", ok, err)
		}
		if got := balance(t, cs, ada, now.Add(time.Minute)); got != 120 {
			t.Fatalf("balance = %d, want 120", got)
		}
		// The debit drew on the expiring promo first, so 20 of it lapses.
		if got := balance(t, cs, ada, now.Add(2*time.Hour)); got != 100 {
			t.Fatalf("balance after the promo expired = %d, want 100", got)
		}
		if got := balance(t, cs, ada, now.Add(time.Millisecond)); got != 100 {
			t.Fatalf("balance as of before the promo = %d, want 100", got)
		}
		if got := balance(t, cs, bob, now.Add(time.Minute)); got != 7 {
			t.Fatalf("bob's balance = %d, want 7", got)
		}
		all, err := cs.ListCreditEntries(ctx, ada, tally.Page{})
		if err != nil || len(all) != 3 {
			t.Fatalf("ListCreditEntries = %d entries, %v", len(all), err)
		}
		if !reflect.DeepEqual(all, []tally.CreditEntry{d, g2, g1}) {
			t.Fatalf("ledger =\n%+v\nwant\n%+v", all, []tally.CreditEntry{d, g2, g1})
		}
		first, err := cs.ListCreditEntries(ctx, ada, tally.Page{Limit: 2})
		if err != nil || len(first) != 2 || first[1].ID != g2.ID {
			t.Fatalf("first page = %+v, %v", first, err)
		}
		rest, err := cs.ListCreditEntries(ctx, ada, tally.Page{Limit: 2, After: first[1].ID})
		if err != nil || len(rest) != 1 || rest[0].ID != g1.ID {
			t.Fatalf("second page = %+v, %v", rest, err)
		}
	})

	t.Run("CreditExpiry", func(t *testing.T) {
		cs := creditStore(t)
		grant(t, cs, tally.CreditEntry{Billable: ada, Delta: 40, ExpiresAt: at(time.Hour), CreatedAt: now})
		late := tally.CreditEntry{Billable: ada, Delta: -10, CreatedAt: now.Add(2 * time.Hour)}
		if _, err := cs.RecordCreditDebit(ctx, &late); !errors.Is(err, tally.ErrInsufficientCredits) {
			t.Fatalf("debit against an expired grant = %v", err)
		}
		grant(t, cs, tally.CreditEntry{Billable: ada, Delta: 5, CreatedAt: now.Add(2 * time.Hour)})
		late = tally.CreditEntry{Billable: ada, Delta: -5, CreatedAt: now.Add(2*time.Hour + time.Second)}
		if ok, err := cs.RecordCreditDebit(ctx, &late); err != nil || !ok || late.BalanceAfter != 0 {
			t.Fatalf("debit of the fresh grant = %v, %v, balance %d", ok, err, late.BalanceAfter)
		}
	})

	t.Run("CreditIdempotency", func(t *testing.T) {
		cs := creditStore(t)
		g := grant(t, cs, tally.CreditEntry{Billable: ada, Delta: 20, IdempotencyKey: "grant-1", CreatedAt: now})
		again := tally.CreditEntry{Billable: ada, Delta: 20, IdempotencyKey: "grant-1", CreatedAt: now.Add(time.Second)}
		if ok, err := cs.RecordCreditGrant(ctx, &again); err != nil || ok || !reflect.DeepEqual(again, g) {
			t.Fatalf("replayed grant = %v, %v, %+v; want %+v", ok, err, again, g)
		}
		d := tally.CreditEntry{Billable: ada, Delta: -15, IdempotencyKey: "debit-1", CreatedAt: now.Add(time.Second)}
		if ok, err := cs.RecordCreditDebit(ctx, &d); err != nil || !ok {
			t.Fatalf("debit = %v, %v", ok, err)
		}
		// The replay returns the first debit even though 5 credits could
		// not cover it now.
		replay := tally.CreditEntry{Billable: ada, Delta: -15, IdempotencyKey: "debit-1", CreatedAt: now.Add(time.Minute)}
		if ok, err := cs.RecordCreditDebit(ctx, &replay); err != nil || ok || !reflect.DeepEqual(replay, d) {
			t.Fatalf("replayed debit = %v, %v, %+v; want %+v", ok, err, replay, d)
		}
		if got := balance(t, cs, ada, now.Add(time.Hour)); got != 5 {
			t.Fatalf("balance = %d, want 5", got)
		}
		entries, err := cs.ListCreditEntries(ctx, ada, tally.Page{})
		if err != nil || len(entries) != 2 {
			t.Fatalf("ledger has %d entries, %v; want 2", len(entries), err)
		}
	})

	t.Run("CreditRollback", func(t *testing.T) {
		st := newStore(t)
		cs, ok := st.(tally.CreditStore)
		if !ok {
			t.Skip("the store is not a tally.CreditStore")
		}
		grant(t, cs, tally.CreditEntry{Billable: ada, Delta: 10, CreatedAt: now})
		err := st.InTx(ctx, func(ctx context.Context, _ any) error {
			d := tally.CreditEntry{Billable: ada, Delta: -10, CreatedAt: now.Add(time.Second)}
			if _, err := cs.RecordCreditDebit(ctx, &d); err != nil {
				return err
			}
			return errRollback
		})
		if !errors.Is(err, errRollback) {
			t.Fatalf("InTx = %v", err)
		}
		if got := balance(t, cs, ada, now.Add(time.Minute)); got != 10 {
			t.Fatalf("balance after rollback = %d, want 10", got)
		}
	})

	t.Run("CreditConcurrentOverdraw", func(t *testing.T) {
		cs := creditStore(t)
		grant(t, cs, tally.CreditEntry{Billable: ada, Delta: 100, CreatedAt: now})
		const workers = 30
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := range workers {
			wg.Go(func() {
				d := tally.CreditEntry{Billable: ada, Delta: -10, CreatedAt: now.Add(time.Duration(i+1) * time.Millisecond)}
				_, err := cs.RecordCreditDebit(ctx, &d)
				errs <- err
			})
		}
		wg.Wait()
		close(errs)
		var ok, short int
		for err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, tally.ErrInsufficientCredits):
				short++
			default:
				t.Errorf("debit: %v", err)
			}
		}
		if ok != 10 || short != 20 {
			t.Fatalf("%d debits succeeded and %d were refused; want 10 and 20", ok, short)
		}
		if got := balance(t, cs, ada, now.Add(time.Minute)); got != 0 {
			t.Fatalf("final balance = %d, want 0", got)
		}
		entries, err := cs.ListCreditEntries(ctx, ada, tally.Page{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		for _, e := range entries {
			sum += e.Delta
			if e.BalanceAfter < 0 {
				t.Errorf("entry %s left a negative balance %d", e.ID, e.BalanceAfter)
			}
		}
		if len(entries) != 11 || sum != 0 {
			t.Fatalf("ledger has %d entries summing to %d; want 11 summing to 0", len(entries), sum)
		}
	})
}
