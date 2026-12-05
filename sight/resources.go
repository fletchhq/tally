package tallysight

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/fletchhq/sight"
	"github.com/fletchhq/tally"
)

// Resource kinds; panel permissions are "<kind>:<verb>".
const (
	kindSubscription = "tally_subscription"
	kindCustomer     = "tally_customer"
	kindInvoice      = "tally_invoice"
	kindWebhook      = "tally_webhook_event"
)

func notFound(err error) error {
	if errors.Is(err, tally.ErrNotFound) {
		return sight.ErrNotFound
	}
	return err
}

func pageSize(q sight.ListQuery) int {
	if q.PerPage > 0 {
		return q.PerPage
	}
	return 25
}

func filterValue(q sight.ListQuery, key string) string {
	for _, f := range q.Filters {
		if f.Key == key && len(f.Values) > 0 {
			return f.Values[0]
		}
	}
	return ""
}

func billableBadge(ref tally.BillableRef) (string, sight.Tone) {
	if ref.Type == "user" {
		return strings.ToUpper(ref.Type), sight.Neutral
	}
	return strings.ToUpper(ref.Type), sight.Info
}

// subRow is a subscription with its customer, for display.
type subRow struct {
	tally.Subscription
	Customer tally.Customer
	// Trail is filled on the detail view only.
	Trail string
}

func (r *subRow) title() string {
	if r.Customer.Name != "" {
		return r.Customer.Name
	}
	return r.Billable.String()
}

type subRepo struct{ p *plugin }

func (r subRepo) row(ctx context.Context, s tally.Subscription) subRow {
	row := subRow{Subscription: s}
	if s.CustomerID != "" {
		row.Customer, _ = r.p.svc.Store().Customer(ctx, s.CustomerID)
	}
	return row
}

var subLenses = map[string]tally.Lens{
	"trialing": tally.LensTrialing, "active": tally.LensActive, "past_due": tally.LensPastDue,
	"grace": tally.LensGrace, "comped": tally.LensComped, "ended": tally.LensEnded,
}

func (r subRepo) List(ctx context.Context, q sight.ListQuery) (sight.Page[subRow], error) {
	sq := tally.SubscriptionQuery{
		Search: q.Search, Now: r.p.now(), Lens: subLenses[filterValue(q, "state")],
		Plan: filterValue(q, "plan"), Limit: pageSize(q), Offset: q.Offset(),
	}
	if q.Parent != nil {
		c, err := r.p.svc.Store().Customer(ctx, q.Parent.ID.(string))
		if err != nil {
			return sight.Page[subRow]{}, notFound(err)
		}
		sq.Billable = c.Billable
	}
	subs, total, err := r.p.svc.Store().ListSubscriptions(ctx, sq)
	if err != nil {
		return sight.Page[subRow]{}, err
	}
	rows := make([]subRow, 0, len(subs))
	for _, s := range subs {
		rows = append(rows, r.row(ctx, s))
	}
	return sight.NewPage(rows, q, int64(total)), nil
}

func (r subRepo) Find(ctx context.Context, id string) (subRow, error) {
	s, err := r.p.svc.Store().Subscription(ctx, id)
	if err != nil {
		return subRow{}, notFound(err)
	}
	row := r.row(ctx, s)
	row.Trail = r.p.trail(ctx, kindSubscription+"/"+id)
	return row, nil
}

// state is the subscription's state as an operator reads it.
func (p *plugin) state(s *tally.Subscription) string {
	now := p.now()
	switch {
	case s.Comped(now):
		return "comped"
	case s.Incomplete():
		return "incomplete"
	case s.PastDue():
		return "past_due"
	case s.OnGracePeriod(now):
		return "grace"
	case s.OnTrial(now):
		return "trialing"
	case s.Ended(now):
		return "ended"
	}
	return string(s.Status)
}

var subStates = []sight.Option{
	sight.Opt("active", "Active").Tone(sight.Success),
	sight.Opt("trialing", "Trialing").Tone(sight.Info),
	sight.Opt("past_due", "Past due").Tone(sight.Danger),
	sight.Opt("incomplete", "Action required").Tone(sight.Warning),
	sight.Opt("grace", "On grace").Tone(sight.Neutral),
	sight.Opt("comped", "Comped").Tone(sight.Warning),
	sight.Opt("paused", "Paused").Tone(sight.Neutral),
	sight.Opt("ended", "Canceled").Tone(sight.Neutral),
}

// monthly is the subscription's licensed price per month, in currency.
func monthly(s *tally.Subscription, currency string) int64 {
	var v int64
	for _, it := range s.Items {
		if it.Metered || it.UnitAmount.Currency != currency {
			continue
		}
		switch it.Interval {
		case tally.IntervalYear:
			v += it.UnitAmount.Amount * it.Quantity / 12
		default:
			v += it.UnitAmount.Amount * it.Quantity
		}
	}
	return v
}

func (p *plugin) planName(key string) string {
	for _, d := range p.svc.Catalog().Plans() {
		if d.Key == key {
			return d.Name
		}
	}
	return key
}

func (p *plugin) planOptions() []sight.Option {
	var out []sight.Option
	for _, d := range p.svc.Catalog().Plans() {
		out = append(out, sight.Opt(d.Key, d.Name))
	}
	return out
}

func (p *plugin) subscriptionResource(invoices *sight.Resource[invoiceRow, string]) *sight.Resource[subRow, string] {
	when := func(r *subRow) time.Time {
		now := p.now()
		switch {
		case r.OnGracePeriod(now):
			return r.EndsAt
		case r.Comped(now):
			return r.CompedUntil
		case r.OnTrial(now):
			return r.TrialEndsAt
		}
		return r.CurrentPeriodEnd
	}
	fields := []sight.FieldDef[subRow]{
		sight.Badge("kind", func(r *subRow) (string, sight.Tone) { return billableBadge(r.Billable) }).Label("Billable"),
		sight.Text("billable", sight.Get(func(r *subRow) string { return r.title() })).Label("Name"),
		sight.Text("ref", sight.Get(func(r *subRow) string { return r.Billable.String() })).Label("Billable ID"),
		sight.Status("state", sight.Get(func(r *subRow) string { return p.state(&r.Subscription) }), subStates...).Label("Status"),
		sight.Text("plan", sight.Get(func(r *subRow) string { return p.planName(r.Plan) })),
		sight.Number("seats", sight.Get(func(r *subRow) int64 { return r.Quantity })),
		sight.Money("mrr", sight.Get(func(r *subRow) int64 { return monthly(&r.Subscription, p.currency) }), p.currency).Label("MRR"),
		sight.DateTime("renews", optTime(when)).Label("Renews / ends"),
		sight.Text("provider_id", sight.Get(func(r *subRow) string { return r.ProviderID })).Label("Provider subscription").OnlyOnDetail(),
		sight.Text("items", sight.Get(func(r *subRow) string { return itemsText(r.Items) })).Label("Price keys").OnlyOnDetail(),
		sight.DateTime("period_start", optTime(func(r *subRow) time.Time { return r.CurrentPeriodStart })).Label("Period start").OnlyOnDetail(),
		sight.DateTime("period_end", optTime(func(r *subRow) time.Time { return r.CurrentPeriodEnd })).Label("Period end").OnlyOnDetail(),
		sight.Boolean("cancel_at_period_end", sight.Get(func(r *subRow) bool { return r.CancelAtPeriodEnd })).OnlyOnDetail(),
		sight.Text("billing_mode", sight.Get(func(r *subRow) string { return r.BillingMode })).OnlyOnDetail(),
		sight.DateTime("reconciled", optTime(func(r *subRow) time.Time { return r.UpdatedAt })).Label("Last reconciled").OnlyOnDetail(),
	}
	if _, ok := p.rec.(AuditReader); ok {
		fields = append(fields, sight.Textarea("audit_trail", sight.Get(func(r *subRow) string { return r.Trail })).Label("Audit trail").OnlyOnDetail())
	}
	res := sight.NewResource("tally_subscriptions", subRepo{p}, sight.Labels("Subscription", "Subscriptions"),
		sight.Icon("zap"), sight.InGroup("Billing"), sight.Kind(kindSubscription), sight.PerPage(25)).
		Key(func(r *subRow) string { return r.ID }).
		Title(func(r *subRow) string { return r.title() }).
		Subtitle(func(r *subRow) string { return r.Billable.String() + " · " + r.ProviderCustomerID }).
		Fields(fields...).
		Filters(
			sight.FilterSelect("state", "Status", sight.Opt("trialing", "Trialing"), sight.Opt("active", "Active"),
				sight.Opt("past_due", "Past due"), sight.Opt("grace", "On grace"), sight.Opt("comped", "Comped"), sight.Opt("ended", "Ended")),
			sight.FilterSelect("plan", "Plan", p.planOptions()...),
		).
		Lenses(
			sight.Lens("trialing", "Trialing", sight.FilterPreset("state", "trialing")),
			sight.Lens("past_due", "Past due", sight.FilterPreset("state", "past_due")),
			sight.Lens("grace", "On grace", sight.FilterPreset("state", "grace")),
			sight.Lens("comped", "Comped", sight.FilterPreset("state", "comped")),
		).
		Relations(sight.HasManyVia[string]("invoices", invoices).Label("Invoices")).
		Actions(p.subscriptionActions()...)
	return res
}

func itemsText(items []tally.SubscriptionItem) string {
	var parts []string
	for _, it := range items {
		s := it.PriceLookupKey
		if !it.Metered && it.Quantity > 1 {
			s += " × " + itoa(it.Quantity)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

type customerRepo struct{ p *plugin }

func (r customerRepo) List(ctx context.Context, q sight.ListQuery) (sight.Page[tally.Customer], error) {
	cs, total, err := r.p.svc.Store().ListCustomers(ctx, tally.CustomerQuery{Search: q.Search, Limit: pageSize(q), Offset: q.Offset()})
	if err != nil {
		return sight.Page[tally.Customer]{}, err
	}
	return sight.NewPage(cs, q, int64(total)), nil
}

func (r customerRepo) Find(ctx context.Context, id string) (tally.Customer, error) {
	c, err := r.p.svc.Store().Customer(ctx, id)
	return c, notFound(err)
}

func (p *plugin) customerResource() *sight.Resource[tally.Customer, string] {
	return sight.NewResource("tally_customers", customerRepo{p}, sight.Labels("Customer", "Customers"),
		sight.Icon("users"), sight.InGroup("Billing"), sight.Kind(kindCustomer), sight.PerPage(25)).
		Key(func(c *tally.Customer) string { return c.ID }).
		Title(func(c *tally.Customer) string { return c.Name }).
		Subtitle(func(c *tally.Customer) string { return c.Billable.String() }).
		Fields(
			sight.Badge("kind", func(c *tally.Customer) (string, sight.Tone) { return billableBadge(c.Billable) }).Label("Billable"),
			sight.Text("name", sight.Get(func(c *tally.Customer) string { return c.Name })).Searchable(),
			sight.Text("email", sight.Get(func(c *tally.Customer) string { return c.Email })).Searchable(),
			sight.Text("ref", sight.Get(func(c *tally.Customer) string { return c.Billable.String() })).Label("Billable ID").Searchable(),
			sight.Text("provider", sight.Get(func(c *tally.Customer) string { return string(c.Provider) })),
			sight.Text("provider_id", sight.Get(func(c *tally.Customer) string { return c.ProviderID })).Label("Provider customer"),
			sight.Boolean("tax_exempt", sight.Get(func(c *tally.Customer) bool { return c.TaxExempt })).OnlyOnDetail(),
			sight.DateTime("created", optTime(func(c *tally.Customer) time.Time { return c.CreatedAt })),
		).
		Actions(p.customerActions()...)
}

// invoiceRow is an invoice with what the refund action needs.
type invoiceRow struct{ tally.Invoice }

func (r *invoiceRow) refundable() int64 { return r.AmountPaid.Amount - r.AmountRefunded.Amount }

type invoiceRepo struct{ p *plugin }

func (r invoiceRepo) List(ctx context.Context, q sight.ListQuery) (sight.Page[invoiceRow], error) {
	iq := tally.InvoiceQuery{Status: tally.InvoiceStatus(filterValue(q, "status")), Limit: pageSize(q), Offset: q.Offset()}
	if q.Parent != nil {
		id := q.Parent.ID.(string)
		switch q.Parent.Relation {
		case "invoices":
			iq.SubscriptionID = id
		case "customer_invoices":
			iq.CustomerID = id
		}
	}
	invs, total, err := r.p.svc.Store().ListInvoices(ctx, iq)
	if err != nil {
		return sight.Page[invoiceRow]{}, err
	}
	rows := make([]invoiceRow, len(invs))
	for i, inv := range invs {
		rows[i] = invoiceRow{inv}
	}
	return sight.NewPage(rows, q, int64(total)), nil
}

func (r invoiceRepo) Find(ctx context.Context, id string) (invoiceRow, error) {
	inv, err := r.p.svc.Store().Invoice(ctx, id)
	return invoiceRow{inv}, notFound(err)
}

var invoiceStatuses = []sight.Option{
	sight.Opt(string(tally.InvoicePaidStatus), "Paid").Tone(sight.Success),
	sight.Opt(string(tally.InvoiceOpen), "Open").Tone(sight.Warning),
	sight.Opt(string(tally.InvoiceVoid), "Void").Tone(sight.Neutral),
	sight.Opt(string(tally.InvoiceUncollectible), "Uncollectible").Tone(sight.Danger),
	sight.Opt(string(tally.InvoiceDraft), "Draft").Tone(sight.Neutral),
}

func (p *plugin) invoiceResource() *sight.Resource[invoiceRow, string] {
	money := func(name string, get func(*invoiceRow) tally.Money) *sight.Field[invoiceRow, int64] {
		return sight.Money(name, sight.Get(func(r *invoiceRow) int64 { return get(r).Amount }), p.currency).
			CurrencyFrom(func(r *invoiceRow) string { return get(r).Currency })
	}
	return sight.NewResource("tally_invoices", invoiceRepo{p}, sight.Labels("Invoice", "Invoices"),
		sight.Icon("file-text"), sight.InGroup("Billing"), sight.Kind(kindInvoice), sight.PerPage(25)).
		Key(func(r *invoiceRow) string { return r.ID }).
		Title(func(r *invoiceRow) string {
			if r.Number != "" {
				return r.Number
			}
			return r.ProviderID
		}).
		Subtitle(func(r *invoiceRow) string { return r.Billable.String() }).
		Fields(
			sight.Text("number", sight.Get(func(r *invoiceRow) string { return r.Number })),
			sight.Text("billable", sight.Get(func(r *invoiceRow) string { return r.Billable.String() })),
			sight.Status("status", sight.Get(func(r *invoiceRow) string { return string(r.Status) }), invoiceStatuses...),
			money("total", func(r *invoiceRow) tally.Money { return r.Total }),
			money("refunded", func(r *invoiceRow) tally.Money { return r.AmountRefunded }),
			money("amount_paid", func(r *invoiceRow) tally.Money { return r.AmountPaid }).OnlyOnDetail(),
			money("amount_due", func(r *invoiceRow) tally.Money { return r.AmountDue }).OnlyOnDetail(),
			sight.DateTime("created", optTime(func(r *invoiceRow) time.Time { return r.CreatedAt })),
			sight.Text("hosted", sight.Get(func(r *invoiceRow) string { return linkText(r.HostedURL, "Hosted invoice ↗") })).
				Label("Invoice page").Link(func(r *invoiceRow) string { return r.HostedURL }),
			sight.Text("pdf", sight.Get(func(r *invoiceRow) string { return linkText(r.PDFURL, "PDF ↗") })).
				Label("PDF").Link(func(r *invoiceRow) string { return r.PDFURL }),
			sight.Text("provider_id", sight.Get(func(r *invoiceRow) string { return r.ProviderID })).Label("Provider invoice").OnlyOnDetail(),
		).
		Filters(sight.FilterSelect("status", "Status", invoiceStatuses...)).
		Actions(p.invoiceActions()...)
}

func linkText(url, label string) string {
	if url == "" {
		return ""
	}
	return label
}

type webhookRepo struct{ p *plugin }

func (r webhookRepo) List(ctx context.Context, q sight.ListQuery) (sight.Page[tally.WebhookEvent], error) {
	wq := tally.WebhookEventQuery{Provider: tally.ProviderName(filterValue(q, "provider")), Limit: pageSize(q), Offset: q.Offset()}
	switch filterValue(q, "state") {
	case "failed":
		wq.Failed = true
	case "unprocessed":
		wq.Unprocessed = true
	}
	evs, total, err := r.p.svc.Store().ListWebhookEvents(ctx, wq)
	if err != nil {
		return sight.Page[tally.WebhookEvent]{}, err
	}
	return sight.NewPage(evs, q, int64(total)), nil
}

func (r webhookRepo) Find(ctx context.Context, id string) (tally.WebhookEvent, error) {
	e, err := r.p.svc.Store().WebhookEvent(ctx, id)
	return e, notFound(err)
}

func eventState(e *tally.WebhookEvent) string {
	switch {
	case !e.ProcessedAt.IsZero():
		return "processed"
	case e.LastError != "":
		return "failed"
	}
	return "unprocessed"
}

func (p *plugin) failedEvents(ctx context.Context) (int, error) {
	_, n, err := p.svc.Store().ListWebhookEvents(ctx, tally.WebhookEventQuery{Failed: true, Limit: 1})
	return n, err
}

func (p *plugin) webhookResource() *sight.Resource[tally.WebhookEvent, string] {
	badge := sight.NavBadge(func(ctx context.Context) (sight.BadgeValue, error) {
		n, err := p.failedEvents(ctx)
		if err != nil || n == 0 {
			return sight.BadgeValue{}, err
		}
		return sight.BadgeValue{Text: itoa(int64(n)), Tone: sight.Danger}, nil
	})
	return sight.NewResource("tally_webhooks", webhookRepo{p}, sight.Labels("Webhook event", "Webhooks"),
		sight.Icon("inbox"), sight.InGroup("Billing"), sight.Kind(kindWebhook), sight.PerPage(25), badge).
		Key(func(e *tally.WebhookEvent) string { return e.ID }).
		Title(func(e *tally.WebhookEvent) string { return e.EventID }).
		Subtitle(func(e *tally.WebhookEvent) string { return string(e.Provider) + " · " + e.Type }).
		Fields(
			sight.Text("event_id", sight.Get(func(e *tally.WebhookEvent) string { return e.EventID })).Label("Event ID"),
			sight.Text("provider", sight.Get(func(e *tally.WebhookEvent) string { return string(e.Provider) })),
			sight.Text("type", sight.Get(func(e *tally.WebhookEvent) string { return e.Type })),
			sight.Status("state", sight.Get(eventState),
				sight.Opt("processed", "Processed").Tone(sight.Success), sight.Opt("failed", "Failed").Tone(sight.Danger),
				sight.Opt("unprocessed", "Unprocessed").Tone(sight.Warning)).Label("Status"),
			sight.Number("attempts", sight.Get(func(e *tally.WebhookEvent) int { return e.Attempts })),
			sight.DateTime("received", optTime(func(e *tally.WebhookEvent) time.Time { return e.ReceivedAt })),
			sight.DateTime("processed", optTime(func(e *tally.WebhookEvent) time.Time { return e.ProcessedAt })).OnlyOnDetail(),
			sight.Text("object", sight.Get(func(e *tally.WebhookEvent) string { return string(e.ObjectType) + " " + e.ObjectID })).OnlyOnDetail(),
			sight.Textarea("last_error", sight.Get(func(e *tally.WebhookEvent) string { return e.LastError })).Label("Last error").OnlyOnDetail(),
			sight.Text("replayed_by", sight.Get(func(e *tally.WebhookEvent) string { return e.ReplayedBy })).Label("Replayed by").OnlyOnDetail(),
			sight.JSON("payload", sight.Get(func(e *tally.WebhookEvent) []byte { return e.Payload })).OnlyOnDetail(),
		).
		Filters(
			sight.FilterSelect("state", "Status", sight.Opt("failed", "Failed"), sight.Opt("unprocessed", "Unprocessed")),
			sight.FilterSelect("provider", "Provider", sight.Opt("stripe", "Stripe"), sight.Opt("paddle", "Paddle"), sight.Opt("fake", "Fake")),
		).
		Lenses(
			sight.Lens("failed", "Failed", sight.FilterPreset("state", "failed")),
			sight.Lens("unprocessed", "Unprocessed", sight.FilterPreset("state", "unprocessed")),
		).
		Actions(p.replayAction())
}

// optTime shows a zero time as empty, not year 1.
func optTime[T any](fn func(*T) time.Time) sight.Getter[T, time.Time] {
	return sight.GetNull(func(r *T) *time.Time {
		if t := fn(r); !t.IsZero() {
			return &t
		}
		return nil
	})
}

func itoa(n int64) string { return sight.FormatCount(n) }
