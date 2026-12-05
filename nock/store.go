package nock

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	nockdb "github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/tally"
)

// EnsureSchema creates or upgrades the billing tables, recording its
// migrations in MigrationTable.
func EnsureSchema(ctx context.Context, db *nockdb.Database) error {
	fsys, err := Migrations(db.Dialect())
	if err != nil {
		return err
	}
	_, err = migrate.New(db, fsys, migrate.WithTable(MigrationTable)).Up(ctx)
	return err
}

// Store is a tally.Store on a Nock database. Its InTx passes the
// *nockdb.Transaction as tx, so a Dispatcher can enqueue jobs in the same
// transaction (quiver.EnqueueTx takes it).
type Store struct {
	db nockdb.DB
	pg bool
}

var _ tally.Store = (*Store)(nil)

// NewStore returns a Store over db, whose tables EnsureSchema (or the app's
// migrations) created.
func NewStore(db nockdb.DB) *Store {
	return &Store{db: db, pg: db.Dialect() == nockdb.Postgres}
}

type txKey struct{ s *Store }

// InTx implements tally.Store.
func (s *Store) InTx(ctx context.Context, fn func(ctx context.Context, tx any) error) (err error) {
	if tx, ok := ctx.Value(txKey{s}).(*nockdb.Transaction); ok {
		return fn(ctx, tx)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
	}()
	if err := fn(context.WithValue(ctx, txKey{s}, tx), tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) inTx(ctx context.Context) bool { return ctx.Value(txKey{s}) != nil }

func (s *Store) ex(ctx context.Context) nockdb.Executor {
	if tx, ok := ctx.Value(txKey{s}).(*nockdb.Transaction); ok {
		return tx
	}
	return s.db
}

// bind rewrites ? placeholders to $n on Postgres. The statements here have
// no ? inside literals.
func (s *Store) bind(q string) string {
	if !s.pg {
		return q
	}
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *Store) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return s.ex(ctx).ExecContext(ctx, s.bind(q), args...)
}

func (s *Store) query(ctx context.Context, q string, args []any, each func(*sql.Rows) error) error {
	rows, err := s.ex(ctx).QueryContext(ctx, s.bind(q), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := each(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("tally/nock: no randomness: " + err.Error())
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func norm(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Microsecond)
}

func tv(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return norm(t)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func metaValue(m map[string]string) (any, error) {
	if len(m) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(m)
	return string(b), err
}

type metaCol struct{ m map[string]string }

func (c *metaCol) Scan(src any) error {
	var b []byte
	switch v := src.(type) {
	case nil:
		c.m = nil
		return nil
	case string:
		b = []byte(v)
	case []byte:
		b = v
	default:
		return fmt.Errorf("tally/nock: cannot scan %T into metadata", src)
	}
	c.m = nil
	if err := json.Unmarshal(b, &c.m); err != nil {
		return err
	}
	if len(c.m) == 0 {
		c.m = nil
	}
	return nil
}

func ut(n nockdb.NullTime) time.Time {
	if !n.Valid {
		return time.Time{}
	}
	return n.Time.UTC()
}

func (s *Store) upsert(ctx context.Context, id *string, update string, insert string, args []any) error {
	if *id != "" {
		res, err := s.exec(ctx, update, append(args, *id)...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
	} else {
		*id = newUUID()
	}
	_, err := s.exec(ctx, insert, append([]any{*id}, args...)...)
	return err
}

func setList(cols []string) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = c + " = ?"
	}
	return strings.Join(parts, ", ")
}

func insertSQL(table string, cols []string) string {
	return "INSERT INTO " + table + " (id, " + strings.Join(cols, ", ") + ") VALUES (?" + strings.Repeat(", ?", len(cols)) + ")"
}

var customerCols = []string{"billable_type", "billable_id", "provider", "provider_customer_id", "email", "name",
	"tax_exempt", "metadata", "created_at", "updated_at"}

// SaveCustomer implements tally.Store.
func (s *Store) SaveCustomer(ctx context.Context, c *tally.Customer) error {
	c.CreatedAt, c.UpdatedAt = norm(c.CreatedAt), norm(c.UpdatedAt)
	if len(c.Metadata) == 0 {
		c.Metadata = nil
	}
	meta, err := metaValue(c.Metadata)
	if err != nil {
		return err
	}
	return s.upsert(ctx, &c.ID,
		"UPDATE billing_customers SET "+setList(customerCols)+" WHERE id = ?",
		insertSQL("billing_customers", customerCols),
		[]any{c.Billable.Type, c.Billable.ID, string(c.Provider), c.ProviderID, c.Email, c.Name, c.TaxExempt, meta, tv(c.CreatedAt), tv(c.UpdatedAt)})
}

const customerSelect = "SELECT id, billable_type, billable_id, provider, provider_customer_id, email, name, tax_exempt, metadata, created_at, updated_at FROM billing_customers"

func scanCustomer(r *sql.Rows) (tally.Customer, error) {
	var c tally.Customer
	var meta metaCol
	var created, updated nockdb.NullTime
	var provider string
	err := r.Scan(&c.ID, &c.Billable.Type, &c.Billable.ID, &provider, &c.ProviderID, &c.Email, &c.Name, &c.TaxExempt, &meta, &created, &updated)
	c.Provider, c.Metadata, c.CreatedAt, c.UpdatedAt = tally.ProviderName(provider), meta.m, ut(created), ut(updated)
	return c, err
}

func (s *Store) oneCustomer(ctx context.Context, where string, args ...any) (tally.Customer, error) {
	var out []tally.Customer
	err := s.query(ctx, customerSelect+" WHERE "+where, args, func(r *sql.Rows) error {
		c, err := scanCustomer(r)
		out = append(out, c)
		return err
	})
	if err != nil {
		return tally.Customer{}, err
	}
	if len(out) == 0 {
		return tally.Customer{}, tally.ErrNotFound
	}
	return out[0], nil
}

// Customer implements tally.Store.
func (s *Store) Customer(ctx context.Context, id string) (tally.Customer, error) {
	if !s.validID(id) {
		return tally.Customer{}, tally.ErrNotFound
	}
	return s.oneCustomer(ctx, "id = ?", id)
}

// validID guards UUID columns on Postgres, which reject malformed text
// instead of matching nothing.
func (s *Store) validID(id string) bool {
	if !s.pg {
		return true
	}
	if len(id) != 36 {
		return false
	}
	for i, r := range id {
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if r != '-' {
				return false
			}
		case !strings.ContainsRune("0123456789abcdefABCDEF", r):
			return false
		}
	}
	return true
}

// CustomerByBillable implements tally.Store.
func (s *Store) CustomerByBillable(ctx context.Context, ref tally.BillableRef, p tally.ProviderName) (tally.Customer, error) {
	return s.oneCustomer(ctx, "billable_type = ? AND billable_id = ? AND provider = ?", ref.Type, ref.ID, string(p))
}

// CustomerByProviderID implements tally.Store.
func (s *Store) CustomerByProviderID(ctx context.Context, p tally.ProviderName, pid string) (tally.Customer, error) {
	return s.oneCustomer(ctx, "provider = ? AND provider_customer_id = ?", string(p), pid)
}

func likeArg(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + strings.ToLower(r.Replace(q)) + "%"
}

func like(col string) string { return "LOWER(" + col + ") LIKE ? ESCAPE '\\'" }

func limitOffset(limit, offset int) string {
	if limit <= 0 {
		limit = 50
	}
	return " LIMIT " + strconv.Itoa(limit) + " OFFSET " + strconv.Itoa(max(0, offset))
}

func (s *Store) count(ctx context.Context, from, where string, args []any) (int, error) {
	var n int
	err := s.query(ctx, "SELECT COUNT(*) FROM "+from+where, args, func(r *sql.Rows) error { return r.Scan(&n) })
	return n, err
}

func whereClause(conds []string) string {
	if len(conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(conds, " AND ")
}

// ListCustomers implements tally.Store.
func (s *Store) ListCustomers(ctx context.Context, q tally.CustomerQuery) ([]tally.Customer, int, error) {
	var conds []string
	var args []any
	if q.Provider != "" {
		conds, args = append(conds, "provider = ?"), append(args, string(q.Provider))
	}
	if q.Search != "" {
		a := likeArg(q.Search)
		conds = append(conds, "("+like("email")+" OR "+like("name")+" OR "+like("billable_id")+")")
		args = append(args, a, a, a)
	}
	where := whereClause(conds)
	total, err := s.count(ctx, "billing_customers", where, args)
	if err != nil {
		return nil, 0, err
	}
	var out []tally.Customer
	err = s.query(ctx, customerSelect+where+" ORDER BY created_at DESC, id DESC"+limitOffset(q.Limit, q.Offset), args, func(r *sql.Rows) error {
		c, err := scanCustomer(r)
		out = append(out, c)
		return err
	})
	return out, total, err
}

var subCols = []string{"customer_id", "billable_type", "billable_id", "name", "plan", "provider", "provider_subscription_id",
	"provider_customer_id", "status", "quantity", "trial_ends_at", "ends_at", "current_period_start", "current_period_end",
	"cancel_at_period_end", "canceled_at", "past_due_since", "comped_until", "billing_mode", "metadata", "created_at", "updated_at"}

func normSub(x *tally.Subscription) {
	for _, t := range []*time.Time{&x.TrialEndsAt, &x.EndsAt, &x.CurrentPeriodStart, &x.CurrentPeriodEnd,
		&x.CanceledAt, &x.PastDueSince, &x.CompedUntil, &x.CreatedAt, &x.UpdatedAt} {
		*t = norm(*t)
	}
	if len(x.Metadata) == 0 {
		x.Metadata = nil
	}
	if len(x.Items) == 0 {
		x.Items = nil
	}
}

// SaveSubscription implements tally.Store.
func (s *Store) SaveSubscription(ctx context.Context, x *tally.Subscription) error {
	normSub(x)
	meta, err := metaValue(x.Metadata)
	if err != nil {
		return err
	}
	return s.InTx(ctx, func(ctx context.Context, _ any) error {
		err := s.upsert(ctx, &x.ID,
			"UPDATE billing_subscriptions SET "+setList(subCols)+" WHERE id = ?",
			insertSQL("billing_subscriptions", subCols),
			[]any{nullable(x.CustomerID), x.Billable.Type, x.Billable.ID, x.Name, x.Plan, string(x.Provider), nullable(x.ProviderID),
				nullable(x.ProviderCustomerID), string(x.Status), x.Quantity, tv(x.TrialEndsAt), tv(x.EndsAt), tv(x.CurrentPeriodStart),
				tv(x.CurrentPeriodEnd), x.CancelAtPeriodEnd, tv(x.CanceledAt), tv(x.PastDueSince), tv(x.CompedUntil),
				nullable(x.BillingMode), meta, tv(x.CreatedAt), tv(x.UpdatedAt)})
		if err != nil {
			return err
		}
		if _, err := s.exec(ctx, "DELETE FROM billing_subscription_items WHERE subscription_id = ?", x.ID); err != nil {
			return err
		}
		for i := range x.Items {
			it := &x.Items[i]
			it.ID = newUUID()
			if _, err := s.exec(ctx, `INSERT INTO billing_subscription_items (id, subscription_id, "position", provider_item_id,
				price_lookup_key, provider_price_id, quantity, metered, unit_amount, currency, "interval") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				it.ID, x.ID, i, nullable(it.ProviderItemID), it.PriceLookupKey, it.ProviderPriceID, it.Quantity, it.Metered,
				it.UnitAmount.Amount, it.UnitAmount.Currency, string(it.Interval)); err != nil {
				return err
			}
		}
		return nil
	})
}

const subSelect = `SELECT s.id, s.customer_id, s.billable_type, s.billable_id, s.name, s.plan, s.provider, s.provider_subscription_id,
	s.provider_customer_id, s.status, s.quantity, s.trial_ends_at, s.ends_at, s.current_period_start, s.current_period_end,
	s.cancel_at_period_end, s.canceled_at, s.past_due_since, s.comped_until, s.billing_mode, s.metadata, s.created_at, s.updated_at
	FROM billing_subscriptions s`

func scanSub(r *sql.Rows) (tally.Subscription, error) {
	var x tally.Subscription
	var customer, providerID, providerCustomer, mode sql.NullString
	var provider, status string
	var trial, ends, ps, pe, canceled, pastDue, comped, created, updated nockdb.NullTime
	var meta metaCol
	err := r.Scan(&x.ID, &customer, &x.Billable.Type, &x.Billable.ID, &x.Name, &x.Plan, &provider, &providerID, &providerCustomer,
		&status, &x.Quantity, &trial, &ends, &ps, &pe, &x.CancelAtPeriodEnd, &canceled, &pastDue, &comped, &mode, &meta, &created, &updated)
	x.CustomerID, x.ProviderID, x.ProviderCustomerID, x.BillingMode = customer.String, providerID.String, providerCustomer.String, mode.String
	x.Provider, x.Status, x.Metadata = tally.ProviderName(provider), tally.Status(status), meta.m
	x.TrialEndsAt, x.EndsAt, x.CurrentPeriodStart, x.CurrentPeriodEnd = ut(trial), ut(ends), ut(ps), ut(pe)
	x.CanceledAt, x.PastDueSince, x.CompedUntil, x.CreatedAt, x.UpdatedAt = ut(canceled), ut(pastDue), ut(comped), ut(created), ut(updated)
	return x, err
}

func (s *Store) subs(ctx context.Context, q string, args []any) ([]tally.Subscription, error) {
	var out []tally.Subscription
	if err := s.query(ctx, q, args, func(r *sql.Rows) error {
		x, err := scanSub(r)
		out = append(out, x)
		return err
	}); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	idx := map[string]int{}
	ids := make([]any, len(out))
	for i, x := range out {
		idx[x.ID], ids[i] = i, x.ID
	}
	err := s.query(ctx, `SELECT subscription_id, id, provider_item_id, price_lookup_key, provider_price_id, quantity, metered,
		unit_amount, currency, "interval" FROM billing_subscription_items WHERE subscription_id IN (?`+strings.Repeat(", ?", len(ids)-1)+
		`) ORDER BY subscription_id, "position"`, ids, func(r *sql.Rows) error {
		var sid, interval string
		var it tally.SubscriptionItem
		var pid sql.NullString
		if err := r.Scan(&sid, &it.ID, &pid, &it.PriceLookupKey, &it.ProviderPriceID, &it.Quantity, &it.Metered,
			&it.UnitAmount.Amount, &it.UnitAmount.Currency, &interval); err != nil {
			return err
		}
		it.ProviderItemID, it.Interval = pid.String, tally.Interval(interval)
		x := &out[idx[sid]]
		x.Items = append(x.Items, it)
		return nil
	})
	return out, err
}

func (s *Store) oneSub(ctx context.Context, where string, lock bool, args ...any) (tally.Subscription, error) {
	q := subSelect + " WHERE " + where
	if lock && s.pg && s.inTx(ctx) {
		q += " FOR UPDATE"
	}
	out, err := s.subs(ctx, q, args)
	if err != nil {
		return tally.Subscription{}, err
	}
	if len(out) == 0 {
		return tally.Subscription{}, tally.ErrNotFound
	}
	return out[0], nil
}

// Subscription implements tally.Store.
func (s *Store) Subscription(ctx context.Context, id string) (tally.Subscription, error) {
	if !s.validID(id) {
		return tally.Subscription{}, tally.ErrNotFound
	}
	return s.oneSub(ctx, "s.id = ?", false, id)
}

// SubscriptionByProviderID implements tally.Store. Inside a Postgres
// transaction it locks the row, so concurrent webhook jobs for one
// subscription apply in turn.
func (s *Store) SubscriptionByProviderID(ctx context.Context, p tally.ProviderName, pid string) (tally.Subscription, error) {
	if pid == "" {
		return tally.Subscription{}, tally.ErrNotFound
	}
	return s.oneSub(ctx, "s.provider = ? AND s.provider_subscription_id = ?", true, string(p), pid)
}

// SubscriptionsFor implements tally.Store.
func (s *Store) SubscriptionsFor(ctx context.Context, ref tally.BillableRef) ([]tally.Subscription, error) {
	return s.subs(ctx, subSelect+" WHERE s.billable_type = ? AND s.billable_id = ? ORDER BY s.created_at DESC, s.id DESC", []any{ref.Type, ref.ID})
}

const endedSQL = "('canceled', 'incomplete_expired')"

func compedSQL(alias string) string {
	return "(" + alias + "comped_until IS NOT NULL AND " + alias + "comped_until > ?)"
}

func lensSQL(l tally.Lens, now time.Time) (string, []any) {
	n := norm(now)
	switch l {
	case tally.LensTrialing:
		return "s.status = 'trialing' AND s.trial_ends_at > ?", []any{n}
	case tally.LensActive:
		return "s.status = 'active'", nil
	case tally.LensPastDue:
		return "s.status IN ('past_due', 'unpaid')", nil
	case tally.LensGrace:
		return "s.cancel_at_period_end AND s.ends_at > ? AND s.status NOT IN " + endedSQL, []any{n}
	case tally.LensComped:
		return compedSQL("s."), []any{n}
	case tally.LensEnded:
		return "s.status IN " + endedSQL, nil
	}
	return "", nil
}

// ListSubscriptions implements tally.Store.
func (s *Store) ListSubscriptions(ctx context.Context, q tally.SubscriptionQuery) ([]tally.Subscription, int, error) {
	var conds []string
	var args []any
	if len(q.Status) > 0 {
		conds = append(conds, "s.status IN (?"+strings.Repeat(", ?", len(q.Status)-1)+")")
		for _, st := range q.Status {
			args = append(args, string(st))
		}
	}
	if q.Plan != "" {
		conds, args = append(conds, "s.plan = ?"), append(args, q.Plan)
	}
	if !q.Billable.IsZero() {
		conds, args = append(conds, "s.billable_type = ? AND s.billable_id = ?"), append(args, q.Billable.Type, q.Billable.ID)
	}
	if c, a := lensSQL(q.Lens, q.Now); c != "" {
		conds, args = append(conds, c), append(args, a...)
	}
	if q.Search != "" {
		a := likeArg(q.Search)
		conds = append(conds, "("+like("c.email")+" OR "+like("c.name")+" OR "+like("s.billable_id")+" OR "+like("s.plan")+")")
		args = append(args, a, a, a, a)
	}
	from := "billing_subscriptions s LEFT JOIN billing_customers c ON c.id = s.customer_id"
	where := whereClause(conds)
	total, err := s.count(ctx, from, where, args)
	if err != nil {
		return nil, 0, err
	}
	out, err := s.subs(ctx, subSelect+" LEFT JOIN billing_customers c ON c.id = s.customer_id"+where+
		" ORDER BY s.created_at DESC, s.id DESC"+limitOffset(q.Limit, q.Offset), args)
	return out, total, err
}

var invoiceCols = []string{"customer_id", "billable_type", "billable_id", "subscription_id", "provider", "provider_invoice_id",
	"provider_customer_id", "provider_subscription_id", "number", "status", "currency", "total", "amount_paid", "amount_due",
	"amount_refunded", "hosted_url", "pdf_url", "period_start", "period_end", "paid_at", "action_required", "created_at"}

func normInvoice(in *tally.Invoice) {
	for _, t := range []*time.Time{&in.PeriodStart, &in.PeriodEnd, &in.PaidAt, &in.CreatedAt} {
		*t = norm(*t)
	}
	amounts := []*tally.Money{&in.Total, &in.AmountPaid, &in.AmountDue, &in.AmountRefunded}
	cur := ""
	for _, m := range amounts {
		if cur == "" {
			cur = m.Currency
		}
	}
	for _, m := range amounts {
		m.Currency = cur
	}
}

// SaveInvoice implements tally.Store.
func (s *Store) SaveInvoice(ctx context.Context, in *tally.Invoice) error {
	normInvoice(in)
	return s.upsert(ctx, &in.ID,
		"UPDATE billing_invoices SET "+setList(invoiceCols)+" WHERE id = ?",
		insertSQL("billing_invoices", invoiceCols),
		[]any{nullable(in.CustomerID), in.Billable.Type, in.Billable.ID, nullable(in.SubscriptionID), string(in.Provider), in.ProviderID,
			nullable(in.ProviderCustomerID), nullable(in.ProviderSubscriptionID), nullable(in.Number), string(in.Status), in.Total.Currency,
			in.Total.Amount, in.AmountPaid.Amount, in.AmountDue.Amount, in.AmountRefunded.Amount, nullable(in.HostedURL), nullable(in.PDFURL),
			tv(in.PeriodStart), tv(in.PeriodEnd), tv(in.PaidAt), in.ActionRequired, tv(in.CreatedAt)})
}

const invoiceSelect = `SELECT id, customer_id, billable_type, billable_id, subscription_id, provider, provider_invoice_id,
	provider_customer_id, provider_subscription_id, number, status, currency, total, amount_paid, amount_due, amount_refunded,
	hosted_url, pdf_url, period_start, period_end, paid_at, action_required, created_at FROM billing_invoices`

func scanInvoice(r *sql.Rows) (tally.Invoice, error) {
	var in tally.Invoice
	var customer, sub, pcust, psub, number, hosted, pdf sql.NullString
	var provider, status, cur string
	var ps, pe, paid, created nockdb.NullTime
	err := r.Scan(&in.ID, &customer, &in.Billable.Type, &in.Billable.ID, &sub, &provider, &in.ProviderID, &pcust, &psub, &number,
		&status, &cur, &in.Total.Amount, &in.AmountPaid.Amount, &in.AmountDue.Amount, &in.AmountRefunded.Amount, &hosted, &pdf,
		&ps, &pe, &paid, &in.ActionRequired, &created)
	in.CustomerID, in.SubscriptionID, in.ProviderCustomerID, in.ProviderSubscriptionID = customer.String, sub.String, pcust.String, psub.String
	in.Number, in.HostedURL, in.PDFURL = number.String, hosted.String, pdf.String
	in.Provider, in.Status = tally.ProviderName(provider), tally.InvoiceStatus(status)
	in.Total.Currency, in.AmountPaid.Currency, in.AmountDue.Currency, in.AmountRefunded.Currency = cur, cur, cur, cur
	in.PeriodStart, in.PeriodEnd, in.PaidAt, in.CreatedAt = ut(ps), ut(pe), ut(paid), ut(created)
	return in, err
}

func (s *Store) invoices(ctx context.Context, q string, args []any) ([]tally.Invoice, error) {
	var out []tally.Invoice
	err := s.query(ctx, q, args, func(r *sql.Rows) error {
		in, err := scanInvoice(r)
		out = append(out, in)
		return err
	})
	return out, err
}

func (s *Store) oneInvoice(ctx context.Context, where string, args ...any) (tally.Invoice, error) {
	out, err := s.invoices(ctx, invoiceSelect+" WHERE "+where, args)
	if err != nil {
		return tally.Invoice{}, err
	}
	if len(out) == 0 {
		return tally.Invoice{}, tally.ErrNotFound
	}
	return out[0], nil
}

// Invoice implements tally.Store.
func (s *Store) Invoice(ctx context.Context, id string) (tally.Invoice, error) {
	if !s.validID(id) {
		return tally.Invoice{}, tally.ErrNotFound
	}
	return s.oneInvoice(ctx, "id = ?", id)
}

// InvoiceByProviderID implements tally.Store.
func (s *Store) InvoiceByProviderID(ctx context.Context, p tally.ProviderName, pid string) (tally.Invoice, error) {
	return s.oneInvoice(ctx, "provider = ? AND provider_invoice_id = ?", string(p), pid)
}

// ListInvoices implements tally.Store.
func (s *Store) ListInvoices(ctx context.Context, q tally.InvoiceQuery) ([]tally.Invoice, int, error) {
	var conds []string
	var args []any
	if q.CustomerID != "" {
		if !s.validID(q.CustomerID) {
			return nil, 0, nil
		}
		conds, args = append(conds, "customer_id = ?"), append(args, q.CustomerID)
	}
	if !q.Billable.IsZero() {
		conds, args = append(conds, "billable_type = ? AND billable_id = ?"), append(args, q.Billable.Type, q.Billable.ID)
	}
	if q.SubscriptionID != "" {
		if !s.validID(q.SubscriptionID) {
			return nil, 0, nil
		}
		conds, args = append(conds, "subscription_id = ?"), append(args, q.SubscriptionID)
	}
	if q.Status != "" {
		conds, args = append(conds, "status = ?"), append(args, string(q.Status))
	}
	where := whereClause(conds)
	total, err := s.count(ctx, "billing_invoices", where, args)
	if err != nil {
		return nil, 0, err
	}
	out, err := s.invoices(ctx, invoiceSelect+where+" ORDER BY created_at DESC, id DESC"+limitOffset(q.Limit, q.Offset), args)
	return out, total, err
}

// SavePriceMapping implements tally.Store.
func (s *Store) SavePriceMapping(ctx context.Context, m tally.PriceMapping) error {
	_, err := s.exec(ctx, `INSERT INTO billing_prices (lookup_key, provider, provider_price_id, provider_product_id, active)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (lookup_key, provider) DO UPDATE SET provider_price_id = excluded.provider_price_id,
		provider_product_id = excluded.provider_product_id, active = excluded.active`,
		m.LookupKey, string(m.Provider), m.ProviderPriceID, m.ProviderProductID, m.Active)
	return err
}

// PriceMappings implements tally.Store.
func (s *Store) PriceMappings(ctx context.Context, p tally.ProviderName) ([]tally.PriceMapping, error) {
	var out []tally.PriceMapping
	err := s.query(ctx, "SELECT lookup_key, provider_price_id, provider_product_id, active FROM billing_prices WHERE provider = ? ORDER BY lookup_key",
		[]any{string(p)}, func(r *sql.Rows) error {
			m := tally.PriceMapping{Provider: p}
			err := r.Scan(&m.LookupKey, &m.ProviderPriceID, &m.ProviderProductID, &m.Active)
			out = append(out, m)
			return err
		})
	return out, err
}

// InsertWebhookEvent implements tally.Store with INSERT ... ON CONFLICT DO
// NOTHING on (provider, event_id).
func (s *Store) InsertWebhookEvent(ctx context.Context, e *tally.WebhookEvent) (bool, error) {
	e.ReceivedAt, e.ProcessedAt = norm(e.ReceivedAt), norm(e.ProcessedAt)
	id := newUUID()
	res, err := s.exec(ctx, `INSERT INTO billing_webhook_events (id, provider, event_id, type, object_type, object_id, payload,
		received_at, processed_at, attempts, last_error, replayed_by) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (provider, event_id) DO NOTHING`,
		id, string(e.Provider), e.EventID, e.Type, string(e.ObjectType), e.ObjectID, e.Payload, tv(e.ReceivedAt), tv(e.ProcessedAt),
		e.Attempts, e.LastError, e.ReplayedBy)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 {
		e.ID = id
		return true, nil
	}
	return false, s.query(ctx, "SELECT id FROM billing_webhook_events WHERE provider = ? AND event_id = ?",
		[]any{string(e.Provider), e.EventID}, func(r *sql.Rows) error { return r.Scan(&e.ID) })
}

const eventSelect = `SELECT id, provider, event_id, type, object_type, object_id, payload, received_at, processed_at, attempts,
	last_error, replayed_by FROM billing_webhook_events`

func scanEvent(r *sql.Rows) (tally.WebhookEvent, error) {
	var e tally.WebhookEvent
	var provider, ot string
	var received, processed nockdb.NullTime
	err := r.Scan(&e.ID, &provider, &e.EventID, &e.Type, &ot, &e.ObjectID, &e.Payload, &received, &processed, &e.Attempts, &e.LastError, &e.ReplayedBy)
	e.Provider, e.ObjectType, e.ReceivedAt, e.ProcessedAt = tally.ProviderName(provider), tally.ObjectType(ot), ut(received), ut(processed)
	return e, err
}

// WebhookEvent implements tally.Store.
func (s *Store) WebhookEvent(ctx context.Context, id string) (tally.WebhookEvent, error) {
	if !s.validID(id) {
		return tally.WebhookEvent{}, tally.ErrNotFound
	}
	var out []tally.WebhookEvent
	err := s.query(ctx, eventSelect+" WHERE id = ?", []any{id}, func(r *sql.Rows) error {
		e, err := scanEvent(r)
		out = append(out, e)
		return err
	})
	if err != nil {
		return tally.WebhookEvent{}, err
	}
	if len(out) == 0 {
		return tally.WebhookEvent{}, tally.ErrNotFound
	}
	return out[0], nil
}

func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return tally.ErrNotFound
	}
	return err
}

// UpdateWebhookEvent implements tally.Store.
func (s *Store) UpdateWebhookEvent(ctx context.Context, e tally.WebhookEvent) error {
	if !s.validID(e.ID) {
		return tally.ErrNotFound
	}
	return affected(s.exec(ctx, "UPDATE billing_webhook_events SET processed_at = ?, attempts = ?, last_error = ?, replayed_by = ? WHERE id = ?",
		tv(e.ProcessedAt), e.Attempts, e.LastError, e.ReplayedBy, e.ID))
}

// ListWebhookEvents implements tally.Store.
func (s *Store) ListWebhookEvents(ctx context.Context, q tally.WebhookEventQuery) ([]tally.WebhookEvent, int, error) {
	var conds []string
	var args []any
	if q.Provider != "" {
		conds, args = append(conds, "provider = ?"), append(args, string(q.Provider))
	}
	if q.Type != "" {
		conds, args = append(conds, "type = ?"), append(args, q.Type)
	}
	if q.Unprocessed || q.Failed {
		conds = append(conds, "processed_at IS NULL")
	}
	if q.Failed {
		conds = append(conds, "last_error <> ''")
	}
	where := whereClause(conds)
	total, err := s.count(ctx, "billing_webhook_events", where, args)
	if err != nil {
		return nil, 0, err
	}
	var out []tally.WebhookEvent
	err = s.query(ctx, eventSelect+where+" ORDER BY received_at DESC, id DESC"+limitOffset(q.Limit, q.Offset), args, func(r *sql.Rows) error {
		e, err := scanEvent(r)
		out = append(out, e)
		return err
	})
	return out, total, err
}

// InsertUsage implements tally.Store.
func (s *Store) InsertUsage(ctx context.Context, u *tally.UsageRecord) (bool, error) {
	u.OccurredAt, u.ReportedAt = norm(u.OccurredAt), norm(u.ReportedAt)
	id := newUUID()
	res, err := s.exec(ctx, `INSERT INTO billing_usage (id, customer_id, billable_type, billable_id, meter, quantity, idempotency_key,
		occurred_at, reported_at, attempts, last_error) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (idempotency_key) DO NOTHING`,
		id, u.CustomerID, u.Billable.Type, u.Billable.ID, u.Meter, u.Quantity, u.IdempotencyKey, tv(u.OccurredAt), tv(u.ReportedAt), u.Attempts, u.LastError)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 {
		u.ID = id
		return true, nil
	}
	return false, s.query(ctx, "SELECT id FROM billing_usage WHERE idempotency_key = ?", []any{u.IdempotencyKey},
		func(r *sql.Rows) error { return r.Scan(&u.ID) })
}

// PendingUsage implements tally.Store.
func (s *Store) PendingUsage(ctx context.Context, limit int) ([]tally.UsageRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	var out []tally.UsageRecord
	err := s.query(ctx, `SELECT id, customer_id, billable_type, billable_id, meter, quantity, idempotency_key, occurred_at, attempts,
		last_error FROM billing_usage WHERE reported_at IS NULL ORDER BY occurred_at, id LIMIT `+strconv.Itoa(limit), nil, func(r *sql.Rows) error {
		var u tally.UsageRecord
		var at nockdb.NullTime
		err := r.Scan(&u.ID, &u.CustomerID, &u.Billable.Type, &u.Billable.ID, &u.Meter, &u.Quantity, &u.IdempotencyKey, &at, &u.Attempts, &u.LastError)
		u.OccurredAt = ut(at)
		out = append(out, u)
		return err
	})
	return out, err
}

// UpdateUsage implements tally.Store.
func (s *Store) UpdateUsage(ctx context.Context, u tally.UsageRecord) error {
	if !s.validID(u.ID) {
		return tally.ErrNotFound
	}
	return affected(s.exec(ctx, "UPDATE billing_usage SET reported_at = ?, attempts = ?, last_error = ? WHERE id = ?",
		tv(u.ReportedAt), u.Attempts, u.LastError, u.ID))
}

// SaveGenericTrial implements tally.Store.
func (s *Store) SaveGenericTrial(ctx context.Context, g tally.GenericTrial) error {
	_, err := s.exec(ctx, `INSERT INTO billing_generic_trials (billable_type, billable_id, plan, trial_ends_at, created_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (billable_type, billable_id) DO UPDATE SET plan = excluded.plan,
		trial_ends_at = excluded.trial_ends_at`,
		g.Billable.Type, g.Billable.ID, g.Plan, tv(g.TrialEndsAt), tv(g.CreatedAt))
	return err
}

// GenericTrial implements tally.Store.
func (s *Store) GenericTrial(ctx context.Context, ref tally.BillableRef) (tally.GenericTrial, error) {
	var out []tally.GenericTrial
	err := s.query(ctx, "SELECT plan, trial_ends_at, created_at FROM billing_generic_trials WHERE billable_type = ? AND billable_id = ?",
		[]any{ref.Type, ref.ID}, func(r *sql.Rows) error {
			g := tally.GenericTrial{Billable: ref}
			var ends, created nockdb.NullTime
			err := r.Scan(&g.Plan, &ends, &created)
			g.TrialEndsAt, g.CreatedAt = ut(ends), ut(created)
			out = append(out, g)
			return err
		})
	if err != nil {
		return tally.GenericTrial{}, err
	}
	if len(out) == 0 {
		return tally.GenericTrial{}, tally.ErrNotFound
	}
	return out[0], nil
}

// Metrics implements tally.Store with aggregate queries over the local
// tables, following the definitions on tally.Metrics.
func (s *Store) Metrics(ctx context.Context, q tally.MetricsQuery) (tally.Metrics, error) {
	cur := q.Currency
	if cur == "" {
		cur = "USD"
	}
	window := q.ChurnWindow
	if window == 0 {
		window = 30 * 24 * time.Hour
	}
	now := norm(q.Now)
	// created is far in the future unless CreatedBy is set, so the filter
	// keeps every row by default.
	created := norm(time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC))
	if !q.CreatedBy.IsZero() {
		created = norm(q.CreatedBy)
	}
	comped := compedSQL("")
	var out tally.Metrics
	var counts [6]sql.NullInt64
	err := s.query(ctx, `SELECT
		SUM(CASE WHEN `+comped+` THEN 1 ELSE 0 END),
		SUM(CASE WHEN NOT `+comped+` AND status = 'active' THEN 1 ELSE 0 END),
		SUM(CASE WHEN NOT `+comped+` AND status = 'trialing' THEN 1 ELSE 0 END),
		SUM(CASE WHEN NOT `+comped+` AND status IN ('past_due', 'unpaid') THEN 1 ELSE 0 END),
		SUM(CASE WHEN cancel_at_period_end AND ends_at > ? AND status NOT IN `+endedSQL+` THEN 1 ELSE 0 END),
		SUM(CASE WHEN status = 'canceled' AND ends_at >= ? AND ends_at <= ? THEN 1 ELSE 0 END)
		FROM billing_subscriptions WHERE created_at <= ?`,
		[]any{now, now, now, now, now, now.Add(-window), now, created}, func(r *sql.Rows) error {
			return r.Scan(&counts[0], &counts[1], &counts[2], &counts[3], &counts[4], &counts[5])
		})
	if err != nil {
		return out, err
	}
	out.Comped, out.Active, out.Trialing, out.PastDue = int(counts[0].Int64), int(counts[1].Int64), int(counts[2].Int64), int(counts[3].Int64)
	out.OnGrace, out.Churned = int(counts[4].Int64), int(counts[5].Int64)

	var monthly, yearly int64
	err = s.query(ctx, `SELECT i."interval", CAST(SUM(i.unit_amount * i.quantity) AS BIGINT)
		FROM billing_subscription_items i JOIN billing_subscriptions s ON s.id = i.subscription_id
		WHERE NOT i.metered AND i.currency = ? AND s.status IN ('active', 'past_due') AND NOT `+compedSQL("s.")+` AND s.created_at <= ?
		GROUP BY i."interval"`, []any{cur, now, created}, func(r *sql.Rows) error {
		var iv string
		var sum sql.NullInt64
		if err := r.Scan(&iv, &sum); err != nil {
			return err
		}
		switch tally.Interval(iv) {
		case tally.IntervalMonth:
			monthly += sum.Int64
		case tally.IntervalYear:
			yearly += sum.Int64
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	out.MRR = tally.Money{Amount: monthly + yearly/12, Currency: cur}
	out.ARR = out.MRR.Mul(12)

	err = s.query(ctx, `SELECT plan, COUNT(*) FROM billing_subscriptions
		WHERE (status IN ('trialing', 'active', 'past_due', 'unpaid', 'paused') OR `+comped+`) AND created_at <= ? GROUP BY plan`,
		[]any{now, created}, func(r *sql.Rows) error {
			var pc tally.PlanCount
			err := r.Scan(&pc.Plan, &pc.Count)
			out.PlanMix = append(out.PlanMix, pc)
			return err
		})
	slices.SortFunc(out.PlanMix, func(a, b tally.PlanCount) int {
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		return strings.Compare(a.Plan, b.Plan)
	})
	return out, err
}
