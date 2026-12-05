package tallytest

import (
	"context"
	"slices"
	"time"

	"github.com/fletchhq/tally"
)

func normCredit(e tally.CreditEntry) tally.CreditEntry {
	e.CreatedAt = Norm(e.CreatedAt)
	if e.ExpiresAt != nil {
		t := Norm(*e.ExpiresAt)
		e.ExpiresAt = &t
	}
	return e
}

func (m *MemoryStore) ledger(ref tally.BillableRef) []tally.CreditEntry {
	var out []tally.CreditEntry
	for _, e := range m.credits {
		if e.Billable == ref {
			out = append(out, e)
		}
	}
	return out
}

func (m *MemoryStore) creditByKey(key string) (tally.CreditEntry, bool) {
	if key == "" {
		return tally.CreditEntry{}, false
	}
	i := slices.IndexFunc(m.credits, func(e tally.CreditEntry) bool { return e.IdempotencyKey == key })
	if i < 0 {
		return tally.CreditEntry{}, false
	}
	return normCredit(m.credits[i]), true
}

func (m *MemoryStore) recordCredit(ctx context.Context, e *tally.CreditEntry, debit bool) (bool, error) {
	defer m.lock(ctx)()
	if prev, ok := m.creditByKey(e.IdempotencyKey); ok {
		*e = prev
		return false, nil
	}
	*e = normCredit(*e)
	led := m.ledger(e.Billable)
	if n := len(led); n > 0 && e.CreatedAt.Before(led[n-1].CreatedAt) {
		e.CreatedAt = led[n-1].CreatedAt
	}
	avail := tally.AvailableCredits(led, e.CreatedAt)
	if debit && avail < -e.Delta {
		return false, tally.ErrInsufficientCredits
	}
	e.ID = m.id("cred")
	e.BalanceAfter = tally.AvailableCredits(append(led, *e), e.CreatedAt)
	m.credits = append(m.credits, normCredit(*e))
	return true, nil
}

// RecordCreditGrant implements tally.CreditStore.
func (m *MemoryStore) RecordCreditGrant(ctx context.Context, e *tally.CreditEntry) (bool, error) {
	return m.recordCredit(ctx, e, false)
}

// RecordCreditDebit implements tally.CreditStore.
func (m *MemoryStore) RecordCreditDebit(ctx context.Context, e *tally.CreditEntry) (bool, error) {
	return m.recordCredit(ctx, e, true)
}

// CreditBalance implements tally.CreditStore.
func (m *MemoryStore) CreditBalance(ctx context.Context, ref tally.BillableRef, asOf time.Time) (int64, error) {
	defer m.lock(ctx)()
	return tally.AvailableCredits(m.ledger(ref), asOf), nil
}

// ListCreditEntries implements tally.CreditStore.
func (m *MemoryStore) ListCreditEntries(ctx context.Context, ref tally.BillableRef, p tally.Page) ([]tally.CreditEntry, error) {
	defer m.lock(ctx)()
	led := m.ledger(ref)
	slices.Reverse(led)
	if p.After != "" {
		i := slices.IndexFunc(led, func(e tally.CreditEntry) bool { return e.ID == p.After })
		if i < 0 {
			return nil, nil
		}
		led = led[i+1:]
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 50
	}
	led = led[:min(limit, len(led))]
	out := make([]tally.CreditEntry, len(led))
	for i, e := range led {
		out[i] = normCredit(e)
	}
	return out, nil
}
