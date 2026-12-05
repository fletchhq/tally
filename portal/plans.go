package portal

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/portal/internal/views"
)

// change is what the plan picker and seat stepper ask for.
type change struct {
	plan     string
	interval tally.Interval
	seats    int64
}

func currentInterval(sub *tally.Subscription) tally.Interval {
	for _, it := range sub.Items {
		if !it.Metered && it.Interval != "" {
			return it.Interval
		}
	}
	return tally.IntervalMonth
}

// readChange reads plan, interval, and seats from the query or form,
// defaulting to the current subscription's.
func readChange(r *http.Request, sub *tally.Subscription) (change, error) {
	c := change{plan: r.FormValue("plan"), interval: tally.Interval(r.FormValue("interval"))}
	if sub != nil {
		if c.plan == "" {
			c.plan = sub.Plan
		}
		if c.interval == "" {
			c.interval = currentInterval(sub)
		}
		c.seats = sub.Quantity
	}
	if c.interval == "" {
		c.interval = tally.IntervalMonth
	}
	if c.interval != tally.IntervalMonth && c.interval != tally.IntervalYear {
		return c, fmt.Errorf("%w: interval %q", tally.ErrUnknownPlan, c.interval)
	}
	if s := r.FormValue("seats"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 1 {
			return c, fmt.Errorf("%w: %q", tally.ErrQuantity, s)
		}
		c.seats = n
	}
	return c, nil
}

func perSeat(d *tally.PlanDef, i tally.Interval) bool {
	pr, ok := d.Price(i)
	return ok && pr.PerSeat
}

// pickerPlans are the plans offered: visible plans in catalog order, plus
// the current plan when it is hidden (grandfathered).
func (p *Portal) pickerPlans(sub *tally.Subscription) []*tally.PlanDef {
	var out []*tally.PlanDef
	for _, d := range p.svc.Catalog().Plans() {
		if d.Addon || (d.Hidden && (sub == nil || sub.Plan != d.Key)) {
			continue
		}
		out = append(out, d)
	}
	return out
}

func (p *Portal) plans(rc *reqCtx, confirm *views.Confirm, errMsg string, status int) {
	sub, err := p.current(rc)
	if err != nil {
		p.fail(rc, "loading the subscription", err)
		return
	}
	pm, _ := p.paymentMethod(rc)
	yearly := rc.r.URL.Query().Get("interval") == string(tally.IntervalYear)
	if confirm != nil {
		yearly = confirm.Interval == string(tally.IntervalYear)
	} else if sub != nil && rc.r.URL.Query().Get("interval") == "" {
		yearly = currentInterval(sub) == tally.IntervalYear
	}
	v := views.Plans{
		Yearly:          yearly,
		MonthlyHref:     rc.href("plans") + "?interval=month",
		YearlyHref:      rc.href("plans") + "?interval=year",
		Confirm:         confirm,
		ProviderNote:    "The charge is " + p.providerName() + "'s own proration preview, not an estimate of ours.",
		ProviderCaption: p.secureCaption(),
	}
	pastDue := sub != nil && (sub.PastDue() || sub.Incomplete())
	v.PastDue = pastDue
	swappable := sub != nil && sub.ProviderID != "" && p.manager() && p.mode != Hosted
	plans := p.pickerPlans(sub)
	var curMonthly int64
	if sub != nil {
		if d, ok := p.svc.Catalog().Plan(sub.Plan); ok {
			if pr, ok := d.Price(tally.IntervalMonth); ok {
				curMonthly = pr.Amount.Amount
			}
		}
	}
	saves := -1
	for _, d := range plans {
		col := views.PlanColumn{Key: d.Key, Name: d.Name, Popular: d.Popular, CSRF: rc.csrf(), Summary: p.planSummary(d)}
		mo, hasMo := d.Price(tally.IntervalMonth)
		yr, hasYr := d.Price(tally.IntervalYear)
		col.Monthly, col.Yearly = "—", "—"
		if hasMo {
			col.Monthly = wholeMoney(mo.Amount)
		}
		if hasYr {
			col.Yearly = wholeMoney(yr.Amount)
		}
		if hasMo && hasYr && mo.Amount.Amount > 0 {
			m := int((mo.Amount.Amount*12 - yr.Amount.Amount) / mo.Amount.Amount)
			if saves < 0 || m < saves {
				saves = m
			}
		}
		if perSeat(d, tally.IntervalMonth) || perSeat(d, tally.IntervalYear) {
			col.Per = " per seat"
		}
		if sub == nil && d.TrialDays > 0 {
			col.Trial = strconv.Itoa(d.TrialDays) + "-day free trial"
		}
		col.Current = sub != nil && sub.Plan == d.Key
		eligErr := p.svc.CheckEligible(rc.ctx, rc.b, d)
		switch {
		case col.Current:
			col.CTAKind = "current"
		case eligErr != nil:
			col.CTAKind, col.CTA = "off", "Not available"
			col.Ineligible = ineligibleText(eligErr)
			v.Ineligible = append(v.Ineligible, d.Name+" is unavailable. "+col.Ineligible)
		case pastDue:
			col.CTAKind, col.CTA = "off", "Unavailable while past due"
		case sub != nil && p.mode == Hosted:
			h := p.hosted(rc, "Change in "+p.providerName())
			col.CTAKind, col.Hosted = "hosted", &h
		case swappable:
			col.CTAKind, col.Method, col.Action = "go", "get", rc.href("preview")
			col.CTA = "Switch to " + d.Name
			if hasMo && mo.Amount.Amount > curMonthly {
				col.CTA = "Upgrade to " + d.Name
			}
		case sub != nil:
			col.CTAKind, col.CTA = "off", "Managed by support"
		case p.mode == Native && pm != nil && p.manager():
			col.CTAKind, col.Method, col.Action, col.CTA = "go", "post", rc.href("checkout"), "Start "+d.Name
		default:
			col.CTAKind, col.Action, col.CTA = "checkout", rc.href("checkout"), "Choose "+d.Name
		}
		v.Columns = append(v.Columns, col)
	}
	if saves > 0 {
		v.Saves = fmt.Sprintf("Yearly saves %d months", saves)
		if saves == 1 {
			v.Saves = "Yearly saves a month"
		}
	}
	v.Rows = p.compareRows(plans, sub)
	if swappable && !pastDue {
		if d, ok := p.svc.Catalog().Plan(sub.Plan); ok && perSeat(d, currentInterval(sub)) {
			v.Stepper = p.stepper(rc, sub, d)
		}
	}
	p.render(rc, pageOpts{tab: "plans", title: "Change plan", lead: "Changes take effect immediately and are prorated to the day. Nothing is charged until you confirm.", errMsg: errMsg, status: status}, v)
}

func ineligibleText(err error) string {
	msg := strings.TrimPrefix(err.Error(), tally.ErrIneligible.Error()+": ")
	if msg == "" {
		return "Your account does not qualify for this plan."
	}
	return upperFirst(msg)
}

func (p *Portal) planSummary(d *tally.PlanDef) string {
	var parts []string
	for _, k := range sortedLimitKeys(d) {
		v := d.Limits[k]
		if v == tally.Unlimited {
			parts = append(parts, "Unlimited "+strings.ToLower(humanize(k)))
		} else {
			parts = append(parts, groupInt(v)+" "+strings.ToLower(humanize(k)))
		}
	}
	if d.MaxSeats > 0 {
		parts = append(parts, groupInt(d.MaxSeats)+" seats")
	}
	for _, f := range d.Features {
		parts = append(parts, humanize(f))
	}
	return strings.Join(parts, " · ")
}

func sortedLimitKeys(d *tally.PlanDef) []string {
	keys := make([]string, 0, len(d.Limits))
	for k := range d.Limits {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (p *Portal) compareRows(plans []*tally.PlanDef, sub *tally.Subscription) []views.CompareRow {
	var limits, features []string
	seats := false
	for _, d := range plans {
		for _, k := range sortedLimitKeys(d) {
			if !slices.Contains(limits, k) {
				limits = append(limits, k)
			}
		}
		for _, f := range d.Features {
			if !slices.Contains(features, f) {
				features = append(features, f)
			}
		}
		seats = seats || d.MaxSeats > 0
	}
	cur := func(d *tally.PlanDef) bool { return sub != nil && sub.Plan == d.Key }
	var rows []views.CompareRow
	for _, k := range limits {
		row := views.CompareRow{Label: humanize(k)}
		for _, d := range plans {
			c := views.CompareCell{Current: cur(d)}
			v, ok := d.Limits[k]
			switch {
			case !ok:
				c.None = true
			case v == tally.Unlimited:
				c.Text = "Unlimited"
			default:
				c.Text = groupInt(v)
			}
			row.Values = append(row.Values, c)
		}
		rows = append(rows, row)
	}
	if seats {
		row := views.CompareRow{Label: "Seats"}
		for _, d := range plans {
			c := views.CompareCell{Current: cur(d), None: d.MaxSeats == 0}
			if d.MaxSeats > 0 {
				c.Text = "up to " + groupInt(d.MaxSeats)
			}
			row.Values = append(row.Values, c)
		}
		rows = append(rows, row)
	}
	for _, f := range features {
		row := views.CompareRow{Label: humanize(f)}
		for _, d := range plans {
			row.Values = append(row.Values, views.CompareCell{Current: cur(d), Check: d.HasFeature(f), None: !d.HasFeature(f)})
		}
		rows = append(rows, row)
	}
	return rows
}

func (p *Portal) stepper(rc *reqCtx, sub *tally.Subscription, d *tally.PlanDef) *views.SeatStepper {
	i := currentInterval(sub)
	pr, _ := d.Price(i)
	s := &views.SeatStepper{
		Action: rc.href("preview"), Plan: sub.Plan, Interval: string(i),
		Current: sub.Quantity, Min: max(1, d.MinSeats), Max: d.MaxSeats,
		Unit: pr.Amount.Format(), UnitMinor: pr.Amount.Amount, Currency: pr.Amount.Currency,
	}
	bounds := []string{"min " + strconv.FormatInt(s.Min, 10)}
	if s.Max > 0 {
		bounds = append(bounds, "max "+strconv.FormatInt(s.Max, 10))
	}
	s.Bounds = strings.Join(bounds, " · ")
	s.Summary = strconv.FormatInt(sub.Quantity, 10) + " seats"
	s.Detail = fmt.Sprintf("%s per seat. %s total is %s.", s.Unit, adverb(i), pr.Amount.Mul(sub.Quantity).Format())
	return s
}

// preview renders the plan page with the proration confirm modal open.
func (p *Portal) preview(rc *reqCtx) {
	sub, err := p.current(rc)
	if err != nil {
		p.fail(rc, "loading the subscription", err)
		return
	}
	if sub == nil || sub.ProviderID == "" || !p.manager() {
		http.Redirect(rc.w, rc.r, rc.href("plans"), http.StatusSeeOther)
		return
	}
	if sub.PastDue() || sub.Incomplete() {
		p.plans(rc, nil, "Plan and seat changes are off while a payment is past due.", http.StatusConflict)
		return
	}
	c, err := readChange(rc.r, sub)
	if err != nil {
		p.plans(rc, nil, userMessage(err), http.StatusUnprocessableEntity)
		return
	}
	samePlan := c.plan == sub.Plan && c.interval == currentInterval(sub)
	if samePlan && c.seats == sub.Quantity {
		http.Redirect(rc.w, rc.r, rc.href("plans"), http.StatusSeeOther)
		return
	}
	opts := []tally.CallOption{tally.Billed(c.interval), tally.ProrateNow()}
	if !samePlan {
		if d, ok := p.svc.Catalog().Plan(c.plan); ok && !perSeat(d, c.interval) {
			c.seats = max(1, d.MinSeats)
		}
	}
	opts = append(opts, tally.Seats(c.seats))
	pre, err := p.svc.PreviewSwap(rc.ctx, rc.ref, c.plan, opts...)
	if err != nil {
		if code := userStatus(err); code != 0 {
			p.plans(rc, nil, userMessage(err), code)
			return
		}
		p.fail(rc, "previewing a change", err)
		return
	}
	cur, to := p.planName(sub.Plan), p.planName(c.plan)
	m := &views.Confirm{
		Sub: "Takes effect immediately · " + fmtDate(rc.now, rc.loc), Total: pre.AmountDue.Format(),
		CSRF: rc.csrf(), Plan: c.plan, Interval: string(c.interval), Seats: c.seats, BackHref: rc.href("plans"),
	}
	if samePlan {
		m.Title = fmt.Sprintf("Change seats %d → %d", sub.Quantity, c.seats)
		m.Action = rc.href("seats")
	} else {
		verb := "Switch"
		if d, ok := p.svc.Catalog().Plan(c.plan); ok {
			if np, ok := d.Price(c.interval); ok {
				if op, _, _, _ := p.priceOf(sub); np.Amount.Mul(c.seats).Amount > op.Amount {
					verb = "Upgrade"
				}
			}
		}
		m.Title = verb + " " + cur + " → " + to
		m.Action = rc.href("swap")
		if sub.Quantity > 1 {
			m.Note = fmt.Sprintf("Seats stay at %d. You can change them after.", c.seats)
		}
	}
	for _, ln := range pre.Lines {
		m.Lines = append(m.Lines, views.Line{Label: ln.Description, Amount: ln.Amount.Format(), Credit: ln.Amount.Amount < 0})
	}
	if d, ok := p.svc.Catalog().Plan(c.plan); ok {
		if np, ok := d.Price(c.interval); ok {
			amt := np.Amount
			if np.PerSeat {
				amt = amt.Mul(c.seats)
			}
			end := pre.PeriodEnd
			if end.IsZero() {
				end = sub.CurrentPeriodEnd
			}
			m.Then = "Then " + amt.Format() + " / " + shortPer(c.interval) + " starting " + fmtDate(end, rc.loc)
		}
	}
	if pm, _ := p.paymentMethod(rc); pm != nil {
		m.Payment = "Charged to •••• " + pm.Last4 + " · no card details are entered here"
	}
	m.Submit = "Confirm and pay " + pre.AmountDue.Format()
	if pre.AmountDue.Amount <= 0 {
		m.Submit = "Confirm change"
	}
	p.plans(rc, m, "", http.StatusOK)
}

// userStatus is the status for errors the customer can act on, or 0.
func userStatus(err error) int {
	switch {
	case errors.Is(err, tally.ErrIneligible), errors.Is(err, tally.ErrQuantity), errors.Is(err, tally.ErrUnknownPlan):
		return http.StatusUnprocessableEntity
	case errors.Is(err, tally.ErrCardDeclined):
		return http.StatusPaymentRequired
	case errors.Is(err, tally.ErrAlreadySubscribed), errors.Is(err, tally.ErrNotOnGracePeriod),
		errors.Is(err, tally.ErrNoSubscription), errors.Is(err, tally.ErrPriceNotSynced):
		return http.StatusConflict
	}
	return 0
}

func userMessage(err error) string {
	switch {
	case errors.Is(err, tally.ErrIneligible):
		return ineligibleText(err)
	case errors.Is(err, tally.ErrQuantity):
		return "That seat count is outside what the plan allows."
	case errors.Is(err, tally.ErrUnknownPlan):
		return "That plan is not offered."
	case errors.Is(err, tally.ErrCardDeclined):
		return "Your card was declined. Update your payment method and try again."
	case errors.Is(err, tally.ErrAlreadySubscribed):
		return "You already have a subscription. Change it from the plan page instead."
	case errors.Is(err, tally.ErrNotOnGracePeriod):
		return "Only a subscription that is canceled and still inside its paid period can be resumed."
	case errors.Is(err, tally.ErrNoSubscription):
		return "There is no subscription to change."
	case errors.Is(err, tally.ErrPriceNotSynced):
		return "This plan is not available for checkout yet."
	}
	return "Something went wrong. Try again."
}

func (p *Portal) sca(rc *reqCtx, plan string, ar *tally.ActionRequired) {
	h := views.Hosted{Label: "Confirm payment", Href: ar.URL, Tone: "warn", Caption: p.secureCaption()}
	if ar.URL == "" {
		h = p.hosted(rc, "Confirm payment")
		h.Tone = "warn"
	}
	p.render(rc, pageOpts{tab: "overview", title: "Confirm your payment", status: http.StatusAccepted},
		views.Sca{Plan: p.planName(plan), Confirm: h, Back: rc.href("")})
}

func (p *Portal) done(rc *reqCtx, flash string) {
	http.Redirect(rc.w, rc.r, rc.href("")+"?flash="+url.QueryEscape(flash), http.StatusSeeOther)
}

func (p *Portal) swap(rc *reqCtx) {
	sub, err := p.current(rc)
	if err != nil {
		p.fail(rc, "loading the subscription", err)
		return
	}
	if sub == nil || sub.PastDue() || sub.Incomplete() {
		p.plans(rc, nil, "There is no active subscription to change.", http.StatusConflict)
		return
	}
	c, err := readChange(rc.r, sub)
	if err == nil {
		_, err = p.svc.Swap(rc.ctx, rc.ref, c.plan, tally.Billed(c.interval), tally.Seats(c.seats), tally.ProrateNow())
	}
	p.finish(rc, c.plan, "changed", err)
}

func (p *Portal) seats(rc *reqCtx) {
	sub, err := p.current(rc)
	if err != nil {
		p.fail(rc, "loading the subscription", err)
		return
	}
	if sub == nil || sub.PastDue() || sub.Incomplete() {
		p.plans(rc, nil, "There is no active subscription to change.", http.StatusConflict)
		return
	}
	c, err := readChange(rc.r, sub)
	if err == nil {
		_, err = p.svc.UpdateQuantity(rc.ctx, rc.ref, c.seats, tally.ProrateNow())
	}
	p.finish(rc, sub.Plan, "seats", err)
}

// finish answers a change: the overview with a flash on success, the SCA
// hand-off when the bank must confirm, or the plan page with the reason.
func (p *Portal) finish(rc *reqCtx, plan, flash string, err error) {
	var ar *tally.ActionRequired
	switch {
	case err == nil:
		p.done(rc, flash)
	case errors.As(err, &ar):
		p.sca(rc, plan, ar)
	case userStatus(err) != 0:
		p.plans(rc, nil, userMessage(err), userStatus(err))
	default:
		p.fail(rc, "changing the subscription", err)
	}
}

func (p *Portal) cancelOrResume(rc *reqCtx, action string) {
	var err error
	if action == "cancel" {
		_, err = p.svc.Cancel(rc.ctx, rc.ref)
	} else {
		_, err = p.svc.Resume(rc.ctx, rc.ref)
	}
	switch {
	case err == nil:
		flash := "canceled"
		if action == "resume" {
			flash = "resumed"
		}
		p.done(rc, flash)
	case userStatus(err) != 0:
		p.overviewMsg(rc, "", userMessage(err), userStatus(err))
	default:
		p.fail(rc, action+" the subscription", err)
	}
}

func (p *Portal) checkout(rc *reqCtx) {
	sub, err := p.current(rc)
	if err != nil {
		p.fail(rc, "loading the subscription", err)
		return
	}
	if sub != nil {
		p.plans(rc, nil, userMessage(tally.ErrAlreadySubscribed), http.StatusConflict)
		return
	}
	c, err := readChange(rc.r, nil)
	if err != nil {
		p.plans(rc, nil, userMessage(err), userStatus(err))
		return
	}
	opts := []tally.CallOption{tally.Billed(c.interval)}
	if c.seats > 0 {
		opts = append(opts, tally.Seats(c.seats))
	}
	if p.mode == Native && p.manager() {
		if pm, _ := p.paymentMethod(rc); pm != nil {
			_, err := p.svc.Subscribe(rc.ctx, rc.ref, c.plan, opts...)
			p.finish(rc, c.plan, "subscribed", err)
			return
		}
	}
	red, err := p.svc.Checkout(rc.ctx, rc.ref, tally.CheckoutRequest{
		Plan: c.plan, Interval: c.interval, Quantity: c.seats,
		SuccessURL: p.absolute(rc, "return") + "?session_id={CHECKOUT_SESSION_ID}",
		CancelURL:  p.absolute(rc, "plans"),
	})
	if err != nil {
		p.finish(rc, c.plan, "", err)
		return
	}
	p.leave(rc, red.URL)
}

// leave sends the customer to a provider-hosted page. Only absolute http(s)
// URLs are followed.
func (p *Portal) leave(rc *reqCtx, raw string) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		p.fail(rc, "following the provider redirect", fmt.Errorf("not an absolute URL: %q", raw))
		return
	}
	http.Redirect(rc.w, rc.r, u.String(), http.StatusSeeOther)
}

func (p *Portal) providerPortal(rc *reqCtx) {
	red, err := p.svc.Portal(rc.ctx, rc.ref, p.absolute(rc, ""))
	if errors.Is(err, tally.ErrNotFound) {
		p.overviewMsg(rc, "", "Payment details become available after your first checkout.", http.StatusConflict)
		return
	}
	if err != nil {
		p.fail(rc, "opening the provider portal", err)
		return
	}
	p.leave(rc, red.URL)
}

func (p *Portal) checkoutReturn(rc *reqCtx) {
	id := rc.r.URL.Query().Get("session_id")
	if id == "" {
		http.Redirect(rc.w, rc.r, rc.href(""), http.StatusSeeOther)
		return
	}
	sub, err := p.svc.SyncCheckout(rc.ctx, id)
	if err != nil {
		p.fail(rc, "syncing the checkout", err)
		return
	}
	if sub.ID != "" && sub.Billable != rc.ref {
		http.Error(rc.w, "forbidden", http.StatusForbidden)
		return
	}
	p.done(rc, "subscribed")
}
