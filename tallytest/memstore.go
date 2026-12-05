package tallytest

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/tally"
)

// MemoryStore is an in-memory tally.Store. Transactions are serialized and
// roll back on error. Times are stored in UTC at microsecond precision, as
// the SQL stores keep them.
type MemoryStore struct {
	mu        sync.Mutex
	seq       int
	customers map[string]tally.Customer
	subs      map[string]tally.Subscription
	invoices  map[string]tally.Invoice
	prices    map[string]tally.PriceMapping
	events    map[string]tally.WebhookEvent
	usage     map[string]tally.UsageRecord
	trials    map[tally.BillableRef]tally.GenericTrial
	credits   []tally.CreditEntry
}

var (
	_ tally.Store       = (*MemoryStore)(nil)
	_ tally.CreditStore = (*MemoryStore)(nil)
)

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		customers: map[string]tally.Customer{}, subs: map[string]tally.Subscription{},
		invoices: map[string]tally.Invoice{}, prices: map[string]tally.PriceMapping{},
		events: map[string]tally.WebhookEvent{}, usage: map[string]tally.UsageRecord{},
		trials: map[tally.BillableRef]tally.GenericTrial{},
	}
}

// MemoryTx is the tx value MemoryStore.InTx passes on.
type MemoryTx struct{ store *MemoryStore }

type memTxKey struct{ s *MemoryStore }

func (m *MemoryStore) lock(ctx context.Context) func() {
	if ctx.Value(memTxKey{m}) != nil {
		return func() {}
	}
	m.mu.Lock()
	return m.mu.Unlock
}

// InTx implements tally.Store.
func (m *MemoryStore) InTx(ctx context.Context, fn func(ctx context.Context, tx any) error) error {
	if tx, ok := ctx.Value(memTxKey{m}).(*MemoryTx); ok {
		return fn(ctx, tx)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	snap := m.snapshot()
	tx := &MemoryTx{store: m}
	if err := fn(context.WithValue(ctx, memTxKey{m}, tx), tx); err != nil {
		m.restore(snap)
		return err
	}
	return nil
}

type memSnapshot struct {
	seq       int
	customers map[string]tally.Customer
	subs      map[string]tally.Subscription
	invoices  map[string]tally.Invoice
	prices    map[string]tally.PriceMapping
	events    map[string]tally.WebhookEvent
	usage     map[string]tally.UsageRecord
	trials    map[tally.BillableRef]tally.GenericTrial
	credits   []tally.CreditEntry
}

func (m *MemoryStore) snapshot() memSnapshot {
	subs := make(map[string]tally.Subscription, len(m.subs))
	for k, v := range m.subs {
		subs[k] = v.Clone()
	}
	return memSnapshot{
		m.seq, maps.Clone(m.customers), subs, maps.Clone(m.invoices), maps.Clone(m.prices),
		maps.Clone(m.events), maps.Clone(m.usage), maps.Clone(m.trials), slices.Clip(m.credits),
	}
}

func (m *MemoryStore) restore(s memSnapshot) {
	m.seq, m.customers, m.subs, m.invoices, m.prices = s.seq, s.customers, s.subs, s.invoices, s.prices
	m.events, m.usage, m.trials, m.credits = s.events, s.usage, s.trials, s.credits
}

func (m *MemoryStore) id(prefix string) string {
	m.seq++
	return fmt.Sprintf("%s_%06d", prefix, m.seq)
}

// Norm returns t in UTC truncated to microseconds, as stores keep it.
func Norm(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Microsecond)
}

func normSub(s tally.Subscription) tally.Subscription {
	s = s.Clone()
	for _, t := range []*time.Time{&s.TrialEndsAt, &s.EndsAt, &s.CurrentPeriodStart, &s.CurrentPeriodEnd,
		&s.CanceledAt, &s.PastDueSince, &s.CompedUntil, &s.CreatedAt, &s.UpdatedAt} {
		*t = Norm(*t)
	}
	if len(s.Metadata) == 0 {
		s.Metadata = nil
	}
	if len(s.Items) == 0 {
		s.Items = nil
	}
	return s
}

// NormInvoice returns inv as stores keep it: times normalized, and one
// currency for all of its amounts.
func NormInvoice(inv tally.Invoice) tally.Invoice {
	for _, t := range []*time.Time{&inv.PeriodStart, &inv.PeriodEnd, &inv.PaidAt, &inv.CreatedAt} {
		*t = Norm(*t)
	}
	amounts := []*tally.Money{&inv.Total, &inv.AmountPaid, &inv.AmountDue, &inv.AmountRefunded}
	cur := ""
	for _, m := range amounts {
		if cur == "" {
			cur = m.Currency
		}
	}
	for _, m := range amounts {
		m.Currency = cur
	}
	return inv
}

// SaveCustomer implements tally.Store.
func (m *MemoryStore) SaveCustomer(ctx context.Context, c *tally.Customer) error {
	defer m.lock(ctx)()
	for _, o := range m.customers {
		if o.ID == c.ID {
			continue
		}
		if (o.Billable == c.Billable && o.Provider == c.Provider) || (o.Provider == c.Provider && o.ProviderID == c.ProviderID && c.ProviderID != "") {
			return fmt.Errorf("tallytest: customer conflicts with %s", o.ID)
		}
	}
	if c.ID == "" {
		c.ID = m.id("cust")
	}
	c.CreatedAt, c.UpdatedAt = Norm(c.CreatedAt), Norm(c.UpdatedAt)
	cp := *c
	if len(cp.Metadata) == 0 {
		cp.Metadata = nil
	} else {
		cp.Metadata = maps.Clone(cp.Metadata)
	}
	m.customers[c.ID] = cp
	return nil
}

func (m *MemoryStore) findCustomer(pred func(tally.Customer) bool) (tally.Customer, error) {
	for _, c := range m.customers {
		if pred(c) {
			c.Metadata = maps.Clone(c.Metadata)
			return c, nil
		}
	}
	return tally.Customer{}, tally.ErrNotFound
}

// Customer implements tally.Store.
func (m *MemoryStore) Customer(ctx context.Context, id string) (tally.Customer, error) {
	defer m.lock(ctx)()
	return m.findCustomer(func(c tally.Customer) bool { return c.ID == id })
}

// CustomerByBillable implements tally.Store.
func (m *MemoryStore) CustomerByBillable(ctx context.Context, ref tally.BillableRef, p tally.ProviderName) (tally.Customer, error) {
	defer m.lock(ctx)()
	return m.findCustomer(func(c tally.Customer) bool { return c.Billable == ref && c.Provider == p })
}

// CustomerByProviderID implements tally.Store.
func (m *MemoryStore) CustomerByProviderID(ctx context.Context, p tally.ProviderName, pid string) (tally.Customer, error) {
	defer m.lock(ctx)()
	return m.findCustomer(func(c tally.Customer) bool { return c.Provider == p && c.ProviderID == pid })
}

func contains(q string, fields ...string) bool {
	q = strings.ToLower(q)
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), q) {
			return true
		}
	}
	return false
}

func page[T any](items []T, limit, offset int) ([]T, int) {
	total := len(items)
	if limit <= 0 {
		limit = 50
	}
	if offset >= len(items) {
		return nil, total
	}
	items = items[offset:]
	if len(items) > limit {
		items = items[:limit]
	}
	return items, total
}

func newestFirst(a, b time.Time, aid, bid string) int {
	if c := b.Compare(a); c != 0 {
		return c
	}
	return cmp.Compare(bid, aid)
}

// ListCustomers implements tally.Store.
func (m *MemoryStore) ListCustomers(ctx context.Context, q tally.CustomerQuery) ([]tally.Customer, int, error) {
	defer m.lock(ctx)()
	var out []tally.Customer
	for _, c := range m.customers {
		if q.Provider != "" && c.Provider != q.Provider {
			continue
		}
		if q.Search != "" && !contains(q.Search, c.Email, c.Name, c.Billable.ID) {
			continue
		}
		c.Metadata = maps.Clone(c.Metadata)
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b tally.Customer) int { return newestFirst(a.CreatedAt, b.CreatedAt, a.ID, b.ID) })
	items, total := page(out, q.Limit, q.Offset)
	return items, total, nil
}

// SaveSubscription implements tally.Store.
func (m *MemoryStore) SaveSubscription(ctx context.Context, s *tally.Subscription) error {
	defer m.lock(ctx)()
	for _, o := range m.subs {
		if o.ID != s.ID && s.ProviderID != "" && o.Provider == s.Provider && o.ProviderID == s.ProviderID {
			return fmt.Errorf("tallytest: subscription conflicts with %s", o.ID)
		}
	}
	if s.ID == "" {
		s.ID = m.id("sub")
	}
	for i := range s.Items {
		s.Items[i].ID = m.id("item")
	}
	*s = normSub(*s)
	m.subs[s.ID] = s.Clone()
	return nil
}

// Subscription implements tally.Store.
func (m *MemoryStore) Subscription(ctx context.Context, id string) (tally.Subscription, error) {
	defer m.lock(ctx)()
	s, ok := m.subs[id]
	if !ok {
		return tally.Subscription{}, tally.ErrNotFound
	}
	return s.Clone(), nil
}

// SubscriptionByProviderID implements tally.Store.
func (m *MemoryStore) SubscriptionByProviderID(ctx context.Context, p tally.ProviderName, pid string) (tally.Subscription, error) {
	defer m.lock(ctx)()
	for _, s := range m.subs {
		if s.Provider == p && s.ProviderID == pid && pid != "" {
			return s.Clone(), nil
		}
	}
	return tally.Subscription{}, tally.ErrNotFound
}

// SubscriptionsFor implements tally.Store.
func (m *MemoryStore) SubscriptionsFor(ctx context.Context, ref tally.BillableRef) ([]tally.Subscription, error) {
	out, _, err := m.ListSubscriptions(ctx, tally.SubscriptionQuery{Billable: ref, Limit: 1 << 30})
	return out, err
}

func comped(s tally.Subscription, now time.Time) bool {
	return !s.CompedUntil.IsZero() && s.CompedUntil.After(now)
}

// MatchesLens reports whether s is in lens at now: the definition the SQL
// stores follow.
func MatchesLens(s tally.Subscription, lens tally.Lens, now time.Time) bool {
	switch lens {
	case tally.LensTrialing:
		return s.Status == tally.StatusTrialing && s.TrialEndsAt.After(now)
	case tally.LensActive:
		return s.Status == tally.StatusActive
	case tally.LensPastDue:
		return s.Status == tally.StatusPastDue || s.Status == tally.StatusUnpaid
	case tally.LensGrace:
		return s.CancelAtPeriodEnd && s.EndsAt.After(now) && !s.Status.Ended()
	case tally.LensComped:
		return comped(s, now)
	case tally.LensEnded:
		return s.Status.Ended()
	}
	return true
}

// ListSubscriptions implements tally.Store.
func (m *MemoryStore) ListSubscriptions(ctx context.Context, q tally.SubscriptionQuery) ([]tally.Subscription, int, error) {
	defer m.lock(ctx)()
	now := q.Now
	var out []tally.Subscription
	for _, s := range m.subs {
		if len(q.Status) > 0 && !slices.Contains(q.Status, s.Status) {
			continue
		}
		if q.Plan != "" && s.Plan != q.Plan {
			continue
		}
		if !q.Billable.IsZero() && s.Billable != q.Billable {
			continue
		}
		if !MatchesLens(s, q.Lens, now) {
			continue
		}
		if q.Search != "" {
			c := m.customers[s.CustomerID]
			if !contains(q.Search, c.Email, c.Name, s.Billable.ID, s.Plan) {
				continue
			}
		}
		out = append(out, s.Clone())
	}
	slices.SortFunc(out, func(a, b tally.Subscription) int { return newestFirst(a.CreatedAt, b.CreatedAt, a.ID, b.ID) })
	items, total := page(out, q.Limit, q.Offset)
	return items, total, nil
}

// SaveInvoice implements tally.Store.
func (m *MemoryStore) SaveInvoice(ctx context.Context, inv *tally.Invoice) error {
	defer m.lock(ctx)()
	for _, o := range m.invoices {
		if o.ID != inv.ID && o.Provider == inv.Provider && o.ProviderID == inv.ProviderID {
			return fmt.Errorf("tallytest: invoice conflicts with %s", o.ID)
		}
	}
	if inv.ID == "" {
		inv.ID = m.id("inv")
	}
	*inv = NormInvoice(*inv)
	m.invoices[inv.ID] = *inv
	return nil
}

// Invoice implements tally.Store.
func (m *MemoryStore) Invoice(ctx context.Context, id string) (tally.Invoice, error) {
	defer m.lock(ctx)()
	inv, ok := m.invoices[id]
	if !ok {
		return tally.Invoice{}, tally.ErrNotFound
	}
	return inv, nil
}

// InvoiceByProviderID implements tally.Store.
func (m *MemoryStore) InvoiceByProviderID(ctx context.Context, p tally.ProviderName, pid string) (tally.Invoice, error) {
	defer m.lock(ctx)()
	for _, inv := range m.invoices {
		if inv.Provider == p && inv.ProviderID == pid {
			return inv, nil
		}
	}
	return tally.Invoice{}, tally.ErrNotFound
}

// ListInvoices implements tally.Store.
func (m *MemoryStore) ListInvoices(ctx context.Context, q tally.InvoiceQuery) ([]tally.Invoice, int, error) {
	defer m.lock(ctx)()
	var out []tally.Invoice
	for _, inv := range m.invoices {
		if (q.CustomerID != "" && inv.CustomerID != q.CustomerID) ||
			(!q.Billable.IsZero() && inv.Billable != q.Billable) ||
			(q.SubscriptionID != "" && inv.SubscriptionID != q.SubscriptionID) ||
			(q.Status != "" && inv.Status != q.Status) {
			continue
		}
		out = append(out, inv)
	}
	slices.SortFunc(out, func(a, b tally.Invoice) int { return newestFirst(a.CreatedAt, b.CreatedAt, a.ID, b.ID) })
	items, total := page(out, q.Limit, q.Offset)
	return items, total, nil
}

// SavePriceMapping implements tally.Store.
func (m *MemoryStore) SavePriceMapping(ctx context.Context, pm tally.PriceMapping) error {
	defer m.lock(ctx)()
	m.prices[string(pm.Provider)+"|"+pm.LookupKey] = pm
	return nil
}

// PriceMappings implements tally.Store.
func (m *MemoryStore) PriceMappings(ctx context.Context, p tally.ProviderName) ([]tally.PriceMapping, error) {
	defer m.lock(ctx)()
	var out []tally.PriceMapping
	for _, pm := range m.prices {
		if pm.Provider == p {
			out = append(out, pm)
		}
	}
	slices.SortFunc(out, func(a, b tally.PriceMapping) int { return cmp.Compare(a.LookupKey, b.LookupKey) })
	return out, nil
}

// InsertWebhookEvent implements tally.Store.
func (m *MemoryStore) InsertWebhookEvent(ctx context.Context, e *tally.WebhookEvent) (bool, error) {
	defer m.lock(ctx)()
	for _, o := range m.events {
		if o.Provider == e.Provider && o.EventID == e.EventID {
			e.ID = o.ID
			return false, nil
		}
	}
	e.ID = m.id("evt")
	e.ReceivedAt, e.ProcessedAt = Norm(e.ReceivedAt), Norm(e.ProcessedAt)
	cp := *e
	cp.Payload = slices.Clone(e.Payload)
	m.events[e.ID] = cp
	return true, nil
}

// WebhookEvent implements tally.Store.
func (m *MemoryStore) WebhookEvent(ctx context.Context, id string) (tally.WebhookEvent, error) {
	defer m.lock(ctx)()
	e, ok := m.events[id]
	if !ok {
		return tally.WebhookEvent{}, tally.ErrNotFound
	}
	e.Payload = slices.Clone(e.Payload)
	return e, nil
}

// UpdateWebhookEvent implements tally.Store.
func (m *MemoryStore) UpdateWebhookEvent(ctx context.Context, e tally.WebhookEvent) error {
	defer m.lock(ctx)()
	cur, ok := m.events[e.ID]
	if !ok {
		return tally.ErrNotFound
	}
	cur.ProcessedAt, cur.Attempts, cur.LastError, cur.ReplayedBy = Norm(e.ProcessedAt), e.Attempts, e.LastError, e.ReplayedBy
	m.events[e.ID] = cur
	return nil
}

// ListWebhookEvents implements tally.Store.
func (m *MemoryStore) ListWebhookEvents(ctx context.Context, q tally.WebhookEventQuery) ([]tally.WebhookEvent, int, error) {
	defer m.lock(ctx)()
	var out []tally.WebhookEvent
	for _, e := range m.events {
		if (q.Provider != "" && e.Provider != q.Provider) || (q.Type != "" && e.Type != q.Type) ||
			((q.Unprocessed || q.Failed) && !e.ProcessedAt.IsZero()) || (q.Failed && e.LastError == "") {
			continue
		}
		e.Payload = slices.Clone(e.Payload)
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b tally.WebhookEvent) int { return newestFirst(a.ReceivedAt, b.ReceivedAt, a.ID, b.ID) })
	items, total := page(out, q.Limit, q.Offset)
	return items, total, nil
}

// InsertUsage implements tally.Store.
func (m *MemoryStore) InsertUsage(ctx context.Context, u *tally.UsageRecord) (bool, error) {
	defer m.lock(ctx)()
	for _, o := range m.usage {
		if o.IdempotencyKey == u.IdempotencyKey {
			u.ID = o.ID
			return false, nil
		}
	}
	u.ID = m.id("usage")
	u.OccurredAt, u.ReportedAt = Norm(u.OccurredAt), Norm(u.ReportedAt)
	m.usage[u.ID] = *u
	return true, nil
}

// PendingUsage implements tally.Store.
func (m *MemoryStore) PendingUsage(ctx context.Context, limit int) ([]tally.UsageRecord, error) {
	defer m.lock(ctx)()
	var out []tally.UsageRecord
	for _, u := range m.usage {
		if u.ReportedAt.IsZero() {
			out = append(out, u)
		}
	}
	slices.SortFunc(out, func(a, b tally.UsageRecord) int {
		if c := a.OccurredAt.Compare(b.OccurredAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// UpdateUsage implements tally.Store.
func (m *MemoryStore) UpdateUsage(ctx context.Context, u tally.UsageRecord) error {
	defer m.lock(ctx)()
	cur, ok := m.usage[u.ID]
	if !ok {
		return tally.ErrNotFound
	}
	cur.ReportedAt, cur.Attempts, cur.LastError = Norm(u.ReportedAt), u.Attempts, u.LastError
	m.usage[u.ID] = cur
	return nil
}

// SaveGenericTrial implements tally.Store.
func (m *MemoryStore) SaveGenericTrial(ctx context.Context, g tally.GenericTrial) error {
	defer m.lock(ctx)()
	g.TrialEndsAt, g.CreatedAt = Norm(g.TrialEndsAt), Norm(g.CreatedAt)
	m.trials[g.Billable] = g
	return nil
}

// GenericTrial implements tally.Store.
func (m *MemoryStore) GenericTrial(ctx context.Context, ref tally.BillableRef) (tally.GenericTrial, error) {
	defer m.lock(ctx)()
	g, ok := m.trials[ref]
	if !ok {
		return tally.GenericTrial{}, tally.ErrNotFound
	}
	return g, nil
}

// Metrics implements tally.Store.
func (m *MemoryStore) Metrics(ctx context.Context, q tally.MetricsQuery) (tally.Metrics, error) {
	defer m.lock(ctx)()
	cur := q.Currency
	if cur == "" {
		cur = "USD"
	}
	window := q.ChurnWindow
	if window == 0 {
		window = 30 * 24 * time.Hour
	}
	now := q.Now
	var out tally.Metrics
	var monthly, yearly int64
	mix := map[string]int{}
	for _, s := range m.subs {
		if !q.CreatedBy.IsZero() && s.CreatedAt.After(q.CreatedBy) {
			continue
		}
		c := comped(s, now)
		switch {
		case c:
			out.Comped++
		case s.Status == tally.StatusActive:
			out.Active++
		case s.Status == tally.StatusTrialing:
			out.Trialing++
		case s.Status == tally.StatusPastDue || s.Status == tally.StatusUnpaid:
			out.PastDue++
		}
		if MatchesLens(s, tally.LensGrace, now) {
			out.OnGrace++
		}
		if s.Status == tally.StatusCanceled && !s.EndsAt.Before(now.Add(-window)) && !s.EndsAt.After(now) {
			out.Churned++
		}
		switch s.Status {
		case tally.StatusTrialing, tally.StatusActive, tally.StatusPastDue, tally.StatusUnpaid, tally.StatusPaused:
			mix[s.Plan]++
		default:
			if c {
				mix[s.Plan]++
			}
		}
		if c || (s.Status != tally.StatusActive && s.Status != tally.StatusPastDue) {
			continue
		}
		for _, it := range s.Items {
			if it.Metered || it.UnitAmount.Currency != cur {
				continue
			}
			switch it.Interval {
			case tally.IntervalMonth:
				monthly += it.UnitAmount.Amount * it.Quantity
			case tally.IntervalYear:
				yearly += it.UnitAmount.Amount * it.Quantity
			}
		}
	}
	out.MRR = tally.Money{Amount: monthly + yearly/12, Currency: cur}
	out.ARR = out.MRR.Mul(12)
	for p, n := range mix {
		out.PlanMix = append(out.PlanMix, tally.PlanCount{Plan: p, Count: n})
	}
	slices.SortFunc(out.PlanMix, func(a, b tally.PlanCount) int {
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		return cmp.Compare(a.Plan, b.Plan)
	})
	return out, nil
}
