package nock

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	nockdb "github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/tally"
)

var _ tally.CreditStore = (*Store)(nil)

const creditSelect = `SELECT id, billable_type, billable_id, seq, delta, balance_after, reason, ref, idempotency_key, expires_at,
	created_at FROM billing_credit_ledger`

type creditRow struct {
	tally.CreditEntry
	seq int64
}

func scanCredit(r *sql.Rows) (creditRow, error) {
	var c creditRow
	var key sql.NullString
	var exp, created nockdb.NullTime
	err := r.Scan(&c.ID, &c.Billable.Type, &c.Billable.ID, &c.seq, &c.Delta, &c.BalanceAfter, &c.Reason, &c.Ref, &key, &exp, &created)
	c.IdempotencyKey, c.CreatedAt = key.String, ut(created)
	if exp.Valid {
		t := ut(exp)
		c.ExpiresAt = &t
	}
	return c, err
}

func (s *Store) credits(ctx context.Context, where string, args ...any) ([]creditRow, error) {
	var out []creditRow
	err := s.query(ctx, creditSelect+" WHERE "+where, args, func(r *sql.Rows) error {
		c, err := scanCredit(r)
		out = append(out, c)
		return err
	})
	return out, err
}

func entries(rows []creditRow) []tally.CreditEntry {
	out := make([]tally.CreditEntry, len(rows))
	for i, r := range rows {
		out[i] = r.CreditEntry
	}
	return out
}

func (s *Store) ledger(ctx context.Context, ref tally.BillableRef) ([]creditRow, error) {
	return s.credits(ctx, "billable_type = ? AND billable_id = ? ORDER BY seq", ref.Type, ref.ID)
}

func (s *Store) creditByKey(ctx context.Context, key string) (tally.CreditEntry, bool, error) {
	rows, err := s.credits(ctx, "idempotency_key = ?", key)
	if err != nil || len(rows) == 0 {
		return tally.CreditEntry{}, false, err
	}
	return rows[0].CreditEntry, true, nil
}

// lockLedger serializes writers of one billable's ledger. On Postgres it
// takes a transaction-scoped advisory lock. SQLite needs none: Nock opens
// SQLite transactions with BEGIN IMMEDIATE, which already admits one
// writer at a time; under a deferred transaction a racing writer fails
// with SQLITE_BUSY rather than overdrawing.
func (s *Store) lockLedger(ctx context.Context, ref tally.BillableRef) error {
	if !s.pg {
		return nil
	}
	_, err := s.exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "tally_credits:"+ref.String())
	return err
}

func (s *Store) recordCredit(ctx context.Context, e *tally.CreditEntry, debit bool) (bool, error) {
	created := false
	err := s.InTx(ctx, func(ctx context.Context, _ any) error {
		if err := s.lockLedger(ctx, e.Billable); err != nil {
			return err
		}
		if e.IdempotencyKey != "" {
			prev, found, err := s.creditByKey(ctx, e.IdempotencyKey)
			if found {
				*e = prev
			}
			if err != nil || found {
				return err
			}
		}
		rows, err := s.ledger(ctx, e.Billable)
		if err != nil {
			return err
		}
		e.CreatedAt = norm(e.CreatedAt)
		if e.ExpiresAt != nil {
			t := norm(*e.ExpiresAt)
			e.ExpiresAt = &t
		}
		var seq int64 = 1
		if n := len(rows); n > 0 {
			seq = rows[n-1].seq + 1
			if last := rows[n-1].CreatedAt; e.CreatedAt.Before(last) {
				e.CreatedAt = last
			}
		}
		led := entries(rows)
		if debit && tally.AvailableCredits(led, e.CreatedAt) < -e.Delta {
			return tally.ErrInsufficientCredits
		}
		e.BalanceAfter = tally.AvailableCredits(append(led, *e), e.CreatedAt)
		id := newUUID()
		var exp time.Time
		if e.ExpiresAt != nil {
			exp = *e.ExpiresAt
		}
		res, err := s.exec(ctx, `INSERT INTO billing_credit_ledger (id, billable_type, billable_id, seq, delta, balance_after, reason, ref,
			idempotency_key, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (idempotency_key) DO NOTHING`,
			id, e.Billable.Type, e.Billable.ID, seq, e.Delta, e.BalanceAfter, e.Reason, e.Ref, nullable(e.IdempotencyKey), tv(exp), tv(e.CreatedAt))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 1 {
			e.ID, created = id, n == 1
			return err
		}
		// Another billable's writer took the key between the lookup and
		// the insert.
		prev, found, err := s.creditByKey(ctx, e.IdempotencyKey)
		if err == nil && !found {
			err = errors.New("tally/nock: credit entry " + strconv.Quote(e.IdempotencyKey) + " vanished")
		}
		*e = prev
		return err
	})
	return created, err
}

// RecordCreditGrant implements tally.CreditStore.
func (s *Store) RecordCreditGrant(ctx context.Context, e *tally.CreditEntry) (bool, error) {
	return s.recordCredit(ctx, e, false)
}

// RecordCreditDebit implements tally.CreditStore.
func (s *Store) RecordCreditDebit(ctx context.Context, e *tally.CreditEntry) (bool, error) {
	return s.recordCredit(ctx, e, true)
}

// CreditBalance implements tally.CreditStore.
func (s *Store) CreditBalance(ctx context.Context, ref tally.BillableRef, asOf time.Time) (int64, error) {
	rows, err := s.ledger(ctx, ref)
	if err != nil {
		return 0, err
	}
	return tally.AvailableCredits(entries(rows), asOf), nil
}

// ListCreditEntries implements tally.CreditStore.
func (s *Store) ListCreditEntries(ctx context.Context, ref tally.BillableRef, p tally.Page) ([]tally.CreditEntry, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = 50
	}
	where := "billable_type = ? AND billable_id = ?"
	args := []any{ref.Type, ref.ID}
	if p.After != "" {
		if !s.validID(p.After) {
			return nil, nil
		}
		where += " AND seq < (SELECT seq FROM billing_credit_ledger WHERE id = ? AND billable_type = ? AND billable_id = ?)"
		args = append(args, p.After, ref.Type, ref.ID)
	}
	rows, err := s.credits(ctx, where+" ORDER BY seq DESC LIMIT "+strconv.Itoa(limit), args...)
	if err != nil {
		return nil, err
	}
	return entries(rows), nil
}
