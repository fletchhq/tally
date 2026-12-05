package tally

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

var (
	// ErrInsufficientCredits means a debit is larger than the available
	// credit balance. Nothing is recorded.
	ErrInsufficientCredits = errors.New("tally: insufficient credits")
	// ErrCreditAmount means a grant or debit amount is not positive.
	ErrCreditAmount = errors.New("tally: credit amount must be positive")
)

// CreditEntry is one line of a billable's prepaid credit ledger: a grant
// (positive Delta) or a debit (negative Delta). Entries are never changed
// or deleted; an expired grant simply stops counting.
type CreditEntry struct {
	ID       string
	Billable BillableRef
	Delta    int64
	// BalanceAfter is the available balance right after the entry, at
	// CreatedAt.
	BalanceAfter int64
	Reason       string
	// Ref ties the entry to something in the app, such as an order or a
	// request ID.
	Ref string
	// IdempotencyKey, when set, is unique across the ledger: recording it
	// again returns the first entry.
	IdempotencyKey string
	// ExpiresAt ends a grant: from then on what is left of it is not
	// available. Debits never expire.
	ExpiresAt *time.Time
	CreatedAt time.Time
}

// CreditGrantParams adds credits to a billable.
type CreditGrantParams struct {
	Amount         int64
	Reason         string
	Ref            string
	IdempotencyKey string
	ExpiresAt      *time.Time
}

// CreditDebitParams spends a billable's credits.
type CreditDebitParams struct {
	Amount         int64
	Reason         string
	Ref            string
	IdempotencyKey string
}

// CreditStore is the optional Store capability that keeps the prepaid
// credit ledger. Recording methods lock the billable's ledger (or join the
// InTx transaction holding it), so concurrent debits can never overdraw.
// They raise an entry's CreatedAt to the billable's newest entry's when it
// is earlier, so ledger order is time order.
type CreditStore interface {
	// RecordCreditGrant appends a grant and fills in ID and BalanceAfter.
	// When e.IdempotencyKey is already recorded it sets *e to the stored
	// entry and reports false.
	RecordCreditGrant(ctx context.Context, e *CreditEntry) (bool, error)
	// RecordCreditDebit appends a debit (e.Delta < 0) when the balance
	// available at e.CreatedAt covers it, and ErrInsufficientCredits
	// otherwise. A repeated IdempotencyKey behaves as in
	// RecordCreditGrant, whatever the balance is now.
	RecordCreditDebit(ctx context.Context, e *CreditEntry) (bool, error)
	// CreditBalance is the balance available at asOf.
	CreditBalance(ctx context.Context, ref BillableRef, asOf time.Time) (int64, error)
	// ListCreditEntries returns the billable's entries, newest first.
	// Page.After is the ID of the last entry of the previous page; Limit
	// 0 means 50.
	ListCreditEntries(ctx context.Context, ref BillableRef, p Page) ([]CreditEntry, error)
}

// AvailableCredits replays a billable's ledger, oldest entry first, and
// returns the balance available at asOf. Each debit draws on the grants
// still unexpired at its time, the soonest to expire first and grants that
// never expire last; what is left of a grant stops counting when it
// expires. Entries created after asOf are ignored. Stores share it so they
// agree on expiry.
func AvailableCredits(entries []CreditEntry, asOf time.Time) int64 {
	type lot struct {
		left int64
		exp  *time.Time
	}
	usable := func(l lot, at time.Time) bool { return l.left > 0 && (l.exp == nil || l.exp.After(at)) }
	var lots []lot
	var debt int64
	for _, e := range entries {
		if e.CreatedAt.After(asOf) {
			continue
		}
		if e.Delta >= 0 {
			lots = append(lots, lot{e.Delta, e.ExpiresAt})
			continue
		}
		var order []int
		for i, l := range lots {
			if usable(l, e.CreatedAt) {
				order = append(order, i)
			}
		}
		slices.SortStableFunc(order, func(a, b int) int {
			ea, eb := lots[a].exp, lots[b].exp
			switch {
			case ea == nil && eb == nil:
				return 0
			case ea == nil:
				return 1
			case eb == nil:
				return -1
			}
			return ea.Compare(*eb)
		})
		need := -e.Delta
		for _, i := range order {
			take := min(need, lots[i].left)
			lots[i].left -= take
			need -= take
			if need == 0 {
				break
			}
		}
		debt += need
	}
	var total int64
	for _, l := range lots {
		if usable(l, asOf) {
			total += l.left
		}
	}
	return total - debt
}

// CreditEvent is the common part of credit events.
type CreditEvent struct {
	Entry CreditEntry
	At    time.Time
}

// BillableRef implements DomainEvent.
func (e CreditEvent) BillableRef() BillableRef { return e.Entry.Billable }

// CreditsGranted is sent when credits are granted.
type CreditsGranted struct{ CreditEvent }

// CreditsDebited is sent when credits are spent.
type CreditsDebited struct{ CreditEvent }

// CreditsLowBalance is sent with the debit that takes the balance from at
// least Threshold to below it (see WithLowBalanceThreshold).
type CreditsLowBalance struct {
	CreditEvent
	Threshold int64
	Balance   int64
}

// EventName implements DomainEvent.
func (CreditsGranted) EventName() string { return "credits.granted" }

// EventName implements DomainEvent.
func (CreditsDebited) EventName() string { return "credits.debited" }

// EventName implements DomainEvent.
func (CreditsLowBalance) EventName() string { return "credits.low_balance" }

// WithLowBalanceThreshold sends CreditsLowBalance when a debit takes a
// billable's credit balance below n. Zero, the default, never sends it.
func WithLowBalanceThreshold(n int64) Option { return func(s *Service) { s.lowCredits = n } }

func (s *Service) credits() (CreditStore, error) {
	cs, ok := s.store.(CreditStore)
	if !ok {
		return nil, fmt.Errorf("%w: the store keeps no credit ledger", ErrUnsupported)
	}
	return cs, nil
}

// GrantCredits adds prepaid credits to the billable. A repeated
// IdempotencyKey returns the first grant and sends no event.
func (s *Service) GrantCredits(ctx context.Context, ref BillableRef, p CreditGrantParams) (CreditEntry, error) {
	cs, err := s.credits()
	if err != nil {
		return CreditEntry{}, err
	}
	if p.Amount <= 0 {
		return CreditEntry{}, fmt.Errorf("%w: %d", ErrCreditAmount, p.Amount)
	}
	e := CreditEntry{
		Billable: ref, Delta: p.Amount, Reason: p.Reason, Ref: p.Ref,
		IdempotencyKey: p.IdempotencyKey, ExpiresAt: p.ExpiresAt, CreatedAt: s.now(),
	}
	err = s.store.InTx(ctx, func(ctx context.Context, tx any) error {
		created, err := cs.RecordCreditGrant(ctx, &e)
		if err != nil || !created {
			return err
		}
		return s.fire(ctx, tx, []DomainEvent{CreditsGranted{CreditEvent{e, e.CreatedAt}}})
	})
	if err != nil {
		return CreditEntry{}, err
	}
	return e, nil
}

// DebitCredits spends the billable's credits. It fails with
// ErrInsufficientCredits, recording nothing, when the available balance
// (unexpired grants less earlier debits) is smaller than Amount. A
// repeated IdempotencyKey returns the first entry and sends no event.
func (s *Service) DebitCredits(ctx context.Context, ref BillableRef, p CreditDebitParams) (CreditEntry, error) {
	cs, err := s.credits()
	if err != nil {
		return CreditEntry{}, err
	}
	if p.Amount <= 0 {
		return CreditEntry{}, fmt.Errorf("%w: %d", ErrCreditAmount, p.Amount)
	}
	e := CreditEntry{
		Billable: ref, Delta: -p.Amount, Reason: p.Reason, Ref: p.Ref,
		IdempotencyKey: p.IdempotencyKey, CreatedAt: s.now(),
	}
	err = s.store.InTx(ctx, func(ctx context.Context, tx any) error {
		created, err := cs.RecordCreditDebit(ctx, &e)
		if err != nil || !created {
			return err
		}
		events := []DomainEvent{CreditsDebited{CreditEvent{e, e.CreatedAt}}}
		if n := s.lowCredits; n > 0 && e.BalanceAfter < n && e.BalanceAfter-e.Delta >= n {
			events = append(events, CreditsLowBalance{CreditEvent{e, e.CreatedAt}, n, e.BalanceAfter})
		}
		return s.fire(ctx, tx, events)
	})
	if err != nil {
		return CreditEntry{}, err
	}
	return e, nil
}

// CreditBalance is the billable's available credit balance now.
func (s *Service) CreditBalance(ctx context.Context, ref BillableRef) (int64, error) {
	cs, err := s.credits()
	if err != nil {
		return 0, err
	}
	return cs.CreditBalance(ctx, ref, s.now())
}

// CreditLedger returns a page of the billable's credit entries, newest
// first.
func (s *Service) CreditLedger(ctx context.Context, ref BillableRef, p Page) ([]CreditEntry, error) {
	cs, err := s.credits()
	if err != nil {
		return nil, err
	}
	return cs.ListCreditEntries(ctx, ref, p)
}
