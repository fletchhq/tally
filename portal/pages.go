package portal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/router/secure"
	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/portal/internal/views"
)

// reqCtx is one authorized request for one billable.
type reqCtx struct {
	w    http.ResponseWriter
	r    *http.Request
	ctx  context.Context
	base string
	ref  tally.BillableRef
	b    tally.Billable
	loc  *time.Location
	now  time.Time
}

// open authorizes the request for ref and resolves its billable. It
// answers 404 for an unknown kind or billable and 403 when the kind's
// Authorizer refuses, and reports whether the request may go on.
func (p *Portal) open(w http.ResponseWriter, r *http.Request, base string, ref tally.BillableRef) (*reqCtx, bool) {
	ctx := r.Context()
	if err := p.svc.Authorize(ctx, ref); err != nil {
		if errors.Is(err, tally.ErrUnknownKind) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "forbidden", http.StatusForbidden)
		}
		return nil, false
	}
	b, err := p.svc.Resolve(ctx, ref)
	if err != nil {
		if errors.Is(err, tally.ErrNotFound) {
			http.NotFound(w, r)
		} else {
			slog.ErrorContext(ctx, "tally/portal: resolving billable", "billable", ref.String(), "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return nil, false
	}
	loc := time.UTC
	if l, ok := b.(tally.BillingLocaler); ok && l.BillingTimeZone() != nil {
		loc = l.BillingTimeZone()
	}
	return &reqCtx{w: w, r: r, ctx: ctx, base: base, ref: ref, b: b, loc: loc, now: p.svc.Now()}, true
}

func (rc *reqCtx) href(page string) string {
	h := rc.base + "/" + url.PathEscape(rc.ref.Type) + "/" + url.PathEscape(rc.ref.ID)
	if page != "" {
		h += "/" + page
	}
	return h
}

func (rc *reqCtx) csrf() string { return auth.CSRFToken(rc.ctx) }

// absolute is href(page) as an absolute URL, for return URLs handed to the
// provider.
func (p *Portal) absolute(rc *reqCtx, page string) string {
	path := rc.href(page)
	if p.public != nil {
		u := *p.public
		u.Path += strings.TrimPrefix(path, rc.base)
		return u.String()
	}
	scheme := "http"
	if rc.r.TLS != nil {
		scheme = "https"
	}
	return (&url.URL{Scheme: scheme, Host: rc.r.Host, Path: path}).String()
}

func (p *Portal) providerName() string {
	n := string(p.svc.Provider().Name())
	if n == "" {
		return "your payment provider"
	}
	return strings.ToUpper(n[:1]) + n[1:]
}

func (p *Portal) secureCaption() string { return "Opens " + p.providerName() + "'s secure page" }

func (p *Portal) brandName() string {
	if p.brand.Name != "" {
		return p.brand.Name
	}
	return "this app"
}

func (p *Portal) manager() bool {
	_, ok := p.svc.Provider().(tally.SubscriptionManager)
	return ok
}

var flashes = map[string]string{
	"changed":    "Your plan was changed.",
	"seats":      "Your seat count was updated.",
	"canceled":   "Your subscription is canceled at the end of the period.",
	"resumed":    "Your subscription was resumed.",
	"subscribed": "You're subscribed.",
}

type pageOpts struct {
	tab    string
	title  string
	lead   string
	errMsg string
	status int
}

func (p *Portal) render(rc *reqCtx, o pageOpts, body crest.Component) {
	name := rc.b.BillingName()
	if name == "" {
		name = rc.ref.String()
	}
	l := views.Layout{
		Title:      o.title + " · " + p.brandName(),
		Nonce:      secure.Nonce(rc.ctx),
		StyleHref:  p.assetURL(rc.base, assetCSS),
		ScriptHref: p.assetURL(rc.base, assetJS),
		AlpineHref: p.assetURL(rc.base, p.assets.alpineName),
		Scheme:     p.theme.Scheme,
		BrandName:  p.brandName(),
		BrandLogo:  p.brand.LogoURL,
		Heading:    o.title,
		Lead:       o.lead,
		Flash:      flashes[rc.r.URL.Query().Get("flash")],
		Error:      o.errMsg,
		Children:   body,
		Switcher:   p.switcher(rc, name),
		Tabs:       p.tabs(rc, o.tab),
	}
	if p.assets.theme != nil {
		l.ThemeHref = p.assetURL(rc.base, assetTheme)
	}
	if l.BrandName != "" {
		l.BrandInitial = strings.ToUpper(string([]rune(l.BrandName)[:1]))
	}
	if o.tab != "overview" {
		l.BackHref = rc.href("")
	}
	var buf bytes.Buffer
	if err := l.Render(rc.ctx, &buf); err != nil {
		slog.ErrorContext(rc.ctx, "tally/portal: rendering", "page", o.tab, "err", err)
		http.Error(rc.w, "internal error", http.StatusInternalServerError)
		return
	}
	h := rc.w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	status := o.status
	if status == 0 {
		status = http.StatusOK
	}
	rc.w.WriteHeader(status)
	if rc.r.Method != http.MethodHead {
		_, _ = rc.w.Write(buf.Bytes())
	}
}

func (p *Portal) switcher(rc *reqCtx, name string) views.Switcher {
	s := views.Switcher{Name: name, Ref: rc.ref.String(), Short: strings.Fields(name + " x")[0]}
	if p.actor == nil {
		return s
	}
	a, ok := p.actor(rc.r)
	if !ok {
		return s
	}
	for _, ref := range a.Billables {
		if ref == rc.ref || !p.allowsKind(ref.Type) || p.svc.Authorize(rc.ctx, ref) != nil {
			continue
		}
		b, err := p.svc.Resolve(rc.ctx, ref)
		if err != nil {
			continue
		}
		s.Others = append(s.Others, views.Entity{
			Name: b.BillingName(), Ref: ref.String(),
			Href: rc.base + "/" + url.PathEscape(ref.Type) + "/" + url.PathEscape(ref.ID),
		})
	}
	return s
}

func (p *Portal) tabs(rc *reqCtx, active string) []views.Tab {
	tabs := []views.Tab{{Key: "overview", Label: "Overview", Short: "Overview", Href: rc.href("")}}
	if p.mode != Hosted {
		tabs = append(tabs, views.Tab{Key: "plans", Label: "Plans & seats", Short: "Plans", Href: rc.href("plans")})
	}
	inv := views.Tab{Key: "invoices", Label: "Invoices", Short: "Invoices", Href: rc.href("invoices")}
	if _, n, err := p.svc.Store().ListInvoices(rc.ctx, tally.InvoiceQuery{Billable: rc.ref, Limit: 1}); err == nil && n > 0 {
		inv.Count = strconv.Itoa(n)
	}
	tabs = append(tabs, inv, views.Tab{Key: "details", Label: "Billing details", Short: "Details", Href: rc.href("details")})
	for i := range tabs {
		tabs[i].Active = tabs[i].Key == active
	}
	return tabs
}

func (p *Portal) lead() string {
	return "Your plan, seats, usage and invoices. Card details are handled by " + p.providerName() + " — never by " + p.brandName() + "."
}

// current returns the billable's default subscription, or nil.
func (p *Portal) current(rc *reqCtx) (*tally.Subscription, error) {
	sub, err := p.svc.Current(rc.ctx, rc.ref, "")
	if errors.Is(err, tally.ErrNoSubscription) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sub, nil
}

func (p *Portal) planName(key string) string {
	if d, ok := p.svc.Catalog().Plan(key); ok && d.Name != "" {
		return d.Name
	}
	return key
}

func (p *Portal) paymentMethod(rc *reqCtx) (pm *tally.PaymentMethod, supported bool) {
	pm, err := p.svc.DefaultPaymentMethod(rc.ctx, rc.ref)
	if errors.Is(err, tally.ErrUnsupported) {
		return nil, false
	}
	if err != nil {
		slog.WarnContext(rc.ctx, "tally/portal: reading the payment method", "billable", rc.ref.String(), "err", err)
		return nil, false
	}
	return pm, true
}

func (p *Portal) fail(rc *reqCtx, what string, err error) {
	slog.ErrorContext(rc.ctx, "tally/portal: "+what, "billable", rc.ref.String(), "err", err)
	http.Error(rc.w, "internal error", http.StatusInternalServerError)
}

func (p *Portal) hosted(rc *reqCtx, label string) views.Hosted {
	return views.Hosted{Label: label, Action: rc.href("provider-portal"), CSRF: rc.csrf(), Caption: p.secureCaption(), Tone: "neutral"}
}

func (p *Portal) overview(rc *reqCtx, modal string) { p.overviewMsg(rc, modal, "", http.StatusOK) }

func (p *Portal) overviewMsg(rc *reqCtx, modal, errMsg string, status int) {
	sub, err := p.current(rc)
	if err != nil {
		p.fail(rc, "loading the subscription", err)
		return
	}
	pm, pmOK := p.paymentMethod(rc)
	o := views.Overview{PlansHref: rc.href("plans"), Hosted: p.mode == Hosted, Provider: p.providerName()}
	o.Banner = p.banner(rc, sub, pm, pmOK)
	if sub == nil {
		o.Empty = &views.Empty{Title: "No plan yet", Message: "Pick a plan to get started. You can change or cancel it any time.", PlansHref: rc.href("plans")}
	} else {
		o.Plan = p.planCard(rc, sub)
		o.PastDue = sub.PastDue() || sub.Incomplete()
		changeable := p.mode != Hosted && sub.ProviderID != "" && p.manager()
		o.CanChange = changeable && !o.PastDue
		if o.Plan.Seats != nil && changeable {
			o.SeatsHref = rc.href("plans") + "#seats"
		}
		o.CanCancel = changeable && !sub.CancelAtPeriodEnd && !sub.Status.Ended()
		o.CancelHref = rc.href("cancel")
		if p.mode == Hosted {
			h := p.hosted(rc, "Manage billing")
			o.Manage = &h
		}
		if o.CanCancel {
			o.Cancel = p.cancelModal(rc, sub, modal == "cancel")
		}
		if changeable && sub.OnGracePeriod(rc.now) {
			o.Resume = p.resumeModal(rc, sub, modal == "resume")
		}
		if modal == "cancel" && o.Cancel == nil || modal == "resume" && o.Resume == nil {
			errMsg, status = "There is nothing to "+modal+" on this subscription.", http.StatusConflict
		}
		o.Usage = p.usage(rc, sub)
	}
	if pmOK {
		o.Payment = &views.Payment{BilledTo: rc.b.BillingEmail(), Provider: p.providerName(), Update: p.hosted(rc, "Update payment method")}
		if pm == nil {
			o.Payment.Update.Label = "Add payment method"
		} else {
			o.Payment.Brand = strings.ToUpper(pm.Brand)
			if o.Payment.Brand == "" {
				o.Payment.Brand = strings.ToUpper(pm.Type)
			}
			o.Payment.Last4 = pm.Last4
			o.Payment.Expiry = fmt.Sprintf("%02d / %d", pm.ExpMonth, pm.ExpYear)
		}
		if p.mode == Hybrid {
			f := p.hosted(rc, "Open "+p.providerName()+" billing portal")
			o.PortalFooter = &f
		}
	}
	p.render(rc, pageOpts{tab: "overview", title: "Billing", lead: p.lead(), errMsg: errMsg, status: status}, o)
}

func (p *Portal) planCard(rc *reqCtx, sub *tally.Subscription) *views.PlanCard {
	c := &views.PlanCard{Name: p.planName(sub.Plan)}
	price, per, parts, seats := p.priceOf(sub)
	c.Price, c.Per = price.Format(), per
	for _, it := range sub.Items {
		if !it.Metered {
			c.LookupKey = it.PriceLookupKey
			break
		}
	}
	c.StatusLabel, c.StatusTone = statusOf(sub, rc.now)
	switch {
	case sub.OnGracePeriod(rc.now):
		c.EndsNote = "Ends in " + daysText(sub.EndsAt.Sub(rc.now))
		c.Rows = append(c.Rows, views.KV{Label: "Access ends", Value: fmtDate(sub.EndsAt, rc.loc), Note: "in " + daysText(sub.EndsAt.Sub(rc.now))})
	case sub.OnTrial(rc.now):
		c.Rows = append(c.Rows, views.KV{Label: "Trial ends", Value: fmtDate(sub.TrialEndsAt, rc.loc), Note: "in " + daysText(sub.TrialEndsAt.Sub(rc.now))})
	case sub.Comped(rc.now):
		c.Rows = append(c.Rows, views.KV{Label: "Comped until", Value: fmtDate(sub.CompedUntil, rc.loc)})
	case !sub.CurrentPeriodEnd.IsZero():
		c.Rows = append(c.Rows, views.KV{Label: "Renews on", Value: fmtDate(sub.CurrentPeriodEnd, rc.loc), Note: "in " + daysText(sub.CurrentPeriodEnd.Sub(rc.now))})
	}
	if !sub.CurrentPeriodStart.IsZero() && !sub.CurrentPeriodEnd.IsZero() {
		c.Rows = append(c.Rows, views.KV{Label: "Current period", Value: fmtRange(sub.CurrentPeriodStart, sub.CurrentPeriodEnd, rc.loc)})
	}
	if len(parts) > 1 || seats != nil {
		c.Rows = append(c.Rows, views.KV{Label: "Breakdown", Value: strings.Join(parts, "  +  ")})
	}
	if seats != nil {
		s := &views.Seats{Quantity: seats.Quantity, Unit: seats.UnitAmount.Format() + " per seat / " + shortPer(seats.Interval)}
		if d, ok := p.svc.Catalog().Plan(sub.Plan); ok && d.MaxSeats > 0 {
			s.Max = d.MaxSeats
			s.Available = strconv.FormatInt(max(0, d.MaxSeats-seats.Quantity), 10) + " available"
			if d.MaxSeats <= 50 {
				for i := range d.MaxSeats {
					s.Segments = append(s.Segments, i < seats.Quantity)
				}
			}
		} else {
			s.Available = "seats"
		}
		c.Seats = s
	}
	return c
}

// priceOf sums a subscription's licensed items into its recurring price,
// with a breakdown, and returns its per-seat item if any.
func (p *Portal) priceOf(sub *tally.Subscription) (total tally.Money, per string, parts []string, seats *tally.SubscriptionItem) {
	per = "month"
	for i, it := range sub.Items {
		if it.Metered {
			continue
		}
		if it.Interval == tally.IntervalYear {
			per = "year"
		}
		amt := it.UnitAmount.Mul(it.Quantity)
		if total.Currency == "" {
			total = amt
		} else if t, err := total.Add(amt); err == nil {
			total = t
		}
		perSeat := false
		if pd, ok := p.svc.Catalog().Price(it.PriceLookupKey); ok {
			perSeat = pd.PerSeat
		}
		if perSeat {
			seats = &sub.Items[i]
			parts = append(parts, strconv.FormatInt(it.Quantity, 10)+" × "+it.UnitAmount.Format()+" seats")
		} else {
			parts = append(parts, amt.Format()+" base")
		}
	}
	return total, per, parts, seats
}

func statusOf(sub *tally.Subscription, now time.Time) (label, tone string) {
	switch {
	case sub.Comped(now):
		return "Comped", "warn"
	case sub.Incomplete():
		return "Action required", "warn"
	case sub.PastDue():
		return "Past due", "danger"
	case sub.OnGracePeriod(now):
		return "Canceled", "neutral"
	case sub.OnTrial(now):
		return "Trialing", "info"
	case sub.Status == tally.StatusPaused:
		return "Paused", "neutral"
	case sub.Status == tally.StatusActive:
		return "Active", "ok"
	}
	return humanize(string(sub.Status)), "neutral"
}

func (p *Portal) banner(rc *reqCtx, sub *tally.Subscription, pm *tally.PaymentMethod, pmOK bool) *views.Banner {
	b, err := p.svc.Banner(rc.ctx, rc.ref)
	if err != nil {
		slog.WarnContext(rc.ctx, "tally/portal: reading the banner", "billable", rc.ref.String(), "err", err)
		return nil
	}
	if b == nil {
		return nil
	}
	plan := "your plan"
	if sub != nil {
		plan = p.planName(sub.Plan)
	} else if g, err := p.svc.Store().GenericTrial(rc.ctx, rc.ref); err == nil {
		plan = p.planName(g.Plan)
	}
	v := &views.Banner{Tone: string(b.Tone), Title: b.Title, Message: b.Message}
	switch b.Tone {
	case tally.BannerTrialing:
		left := b.EndsAt.Sub(rc.now)
		v.Title = daysText(left) + " left in your " + plan + " trial"
		if left < 24*time.Hour {
			v.Title = "Your " + plan + " trial ends today"
		}
		switch {
		case sub == nil:
			v.Message = "Your trial ends on " + fmtDateTime(b.EndsAt, rc.loc) + ". Pick a plan to keep access."
			v.ActionLabel, v.ActionHref = "Choose a plan", rc.href("plans")
		case pmOK && pm == nil:
			v.Message = "Add a payment method before " + fmtDateTime(b.EndsAt, rc.loc) + " to keep access. You will not be charged until then."
			v.Hosted = append(v.Hosted, p.hosted(rc, "Add payment method"))
		default:
			v.Message = "Your first charge is on " + fmtDate(b.EndsAt, rc.loc) + ". Cancel any time before then and you pay nothing."
		}
	case tally.BannerPastDue:
		if inv := p.openInvoice(rc, sub); inv != nil {
			v.Title = "We couldn't charge your card — " + inv.AmountDue.Format() + " is overdue"
		}
		v.Message = "Pay the open invoice or update your card to keep " + plan + "."
		if !b.EndsAt.IsZero() {
			v.Message += " " + upperFirst(plan) + " features stay on until " + fmtDate(b.EndsAt, rc.loc) + "."
		}
		if b.ActionURL != "" {
			v.Hosted = append(v.Hosted, views.Hosted{Label: "Pay invoice", Href: b.ActionURL, Tone: "danger"})
		}
		v.Hosted = append(v.Hosted, views.Hosted{Label: "Update card", Action: rc.href("provider-portal"), CSRF: rc.csrf(), Tone: "neutral"})
	case tally.BannerActionRequired:
		v.Title = "Your bank needs to confirm this payment"
		v.Message = upperFirst(plan) + " starts as soon as you finish the 3-D Secure check on " + p.providerName() + "'s page."
		if b.ActionURL != "" {
			v.Hosted = append(v.Hosted, views.Hosted{Label: "Confirm payment", Href: b.ActionURL, Tone: "warn"})
		} else {
			h := p.hosted(rc, "Confirm payment")
			h.Tone, h.Caption = "warn", ""
			v.Hosted = append(v.Hosted, h)
		}
	case tally.BannerGracePeriod:
		v.Title = "Your subscription is canceled — you keep full access until " + fmtDate(b.EndsAt, rc.loc)
		v.Message = "Nothing more will be charged. Resume any time before then and nothing changes — same plan, same price, same seats."
		if p.mode == Hosted || sub == nil || sub.ProviderID == "" || !p.manager() {
			h := p.hosted(rc, "Resume in "+p.providerName())
			h.Caption = ""
			v.Hosted = append(v.Hosted, h)
		} else {
			v.ActionLabel, v.ActionHref, v.ActionTarget = "Resume subscription", rc.href("resume"), "resume"
		}
	}
	return v
}

func (p *Portal) openInvoice(rc *reqCtx, sub *tally.Subscription) *tally.Invoice {
	if sub == nil {
		return nil
	}
	invs, _, err := p.svc.Store().ListInvoices(rc.ctx, tally.InvoiceQuery{SubscriptionID: sub.ID, Status: tally.InvoiceOpen, Limit: 1})
	if err != nil || len(invs) == 0 {
		return nil
	}
	return &invs[0]
}

func (p *Portal) cancelModal(rc *reqCtx, sub *tally.Subscription, open bool) *views.CancelModal {
	end := sub.CurrentPeriodEnd
	if sub.OnTrial(rc.now) {
		end = sub.TrialEndsAt
	}
	plan := p.planName(sub.Plan)
	m := &views.CancelModal{
		Open: open, Plan: plan, Entity: rc.b.BillingName() + " · " + rc.ref.String(),
		AccessEnd: fmtDate(end, rc.loc), DaysLeft: daysText(end.Sub(rc.now)), EndDay: fmtShort(end, rc.loc),
		Action: rc.href("cancel"), CSRF: rc.csrf(), BackHref: rc.href(""),
	}
	m.Bullets = append(m.Bullets, plan+" features stay on until then, then turn off")
	if sub.Quantity > 1 {
		m.Bullets = append(m.Bullets, fmt.Sprintf("The other %d team seats lose access; your own login stays", sub.Quantity-1))
	}
	m.Bullets = append(m.Bullets, "Invoices and receipts stay downloadable")
	return m
}

func (p *Portal) resumeModal(rc *reqCtx, sub *tally.Subscription, open bool) *views.ResumeModal {
	price, per, _, _ := p.priceOf(sub)
	plan := p.planName(sub.Plan)
	msg := fmt.Sprintf("Because you are still inside the paid period, resuming costs %s today. Billing simply picks back up on %s at %s / %s — same plan, same price",
		tally.Money{Currency: price.Currency}.Format(), fmtDate(sub.EndsAt, rc.loc), price.Format(), per)
	if sub.Quantity > 1 {
		msg += fmt.Sprintf(", same %d seats", sub.Quantity)
	}
	return &views.ResumeModal{Open: open, Plan: plan, Message: msg + ".", Action: rc.href("resume"), CSRF: rc.csrf(), BackHref: rc.href("")}
}

func (p *Portal) usage(rc *reqCtx, sub *tally.Subscription) *views.Usage {
	if _, ok := p.svc.Provider().(tally.Meterer); !ok {
		return nil
	}
	d, ok := p.svc.Catalog().Plan(sub.Plan)
	if !ok {
		return nil
	}
	metered := d.MeteredPrices()
	if len(metered) == 0 {
		return nil
	}
	u := &views.Usage{Period: fmtRange(sub.CurrentPeriodStart, sub.CurrentPeriodEnd, rc.loc)}
	for _, mp := range metered {
		sum, err := p.svc.UsageSummary(rc.ctx, rc.ref, mp.MeterKey, sub.CurrentPeriodStart, rc.now)
		if err != nil {
			slog.WarnContext(rc.ctx, "tally/portal: reading usage", "meter", mp.MeterKey, "err", err)
			continue
		}
		u.Rows = append(u.Rows, views.UsageRow{
			Name: humanize(mp.MeterKey), Meter: mp.MeterKey,
			Quantity: groupInt(sum.Quantity) + " units", Amount: mp.UnitAmount.Mul(sum.Quantity).Format(),
		})
	}
	if inv, ok := p.svc.Provider().(tally.Invoicer); ok && sub.ProviderID != "" {
		if pre, err := inv.UpcomingInvoice(rc.ctx, sub.ProviderCustomerID, sub.ProviderID); err == nil {
			u.Estimate = pre.AmountDue.Format()
		}
	}
	if len(u.Rows) == 0 {
		return nil
	}
	return u
}

func (p *Portal) details(rc *reqCtx) {
	d := views.Details{Rows: []views.KV{
		{Label: "Billing name", Value: rc.b.BillingName()},
		{Label: "Billing email", Value: rc.b.BillingEmail()},
		{Label: "Account", Value: rc.ref.String()},
	}}
	if a, ok := rc.b.(tally.BillingAddresser); ok {
		addr := a.BillingAddress()
		parts := []string{addr.Line1, addr.Line2, addr.City, addr.State, addr.PostalCode, addr.Country}
		var keep []string
		for _, s := range parts {
			if s != "" {
				keep = append(keep, s)
			}
		}
		if len(keep) > 0 {
			d.Rows = append(d.Rows, views.KV{Label: "Address", Value: strings.Join(keep, ", ")})
		}
	}
	if l, ok := rc.b.(tally.BillingLocaler); ok && l.BillingTimeZone() != nil {
		d.Rows = append(d.Rows, views.KV{Label: "Time zone", Value: l.BillingTimeZone().String()})
	}
	h := p.hosted(rc, "Edit in "+p.providerName())
	d.Edit = &h
	p.render(rc, pageOpts{tab: "details", title: "Billing details", lead: "Who invoices are addressed to."}, d)
}
