package tallysight

import (
	"context"
	"time"

	"github.com/fletchhq/sight"
	"github.com/fletchhq/tally"
)

// metricsAt computes the KPIs as the local store sees them at t, capped at
// now. A past t leaves out subscriptions created later but reads the rest
// in their current state, so it is close, not a ledger.
func (p *plugin) metricsAt(ctx context.Context, t time.Time, window time.Duration) (tally.Metrics, error) {
	q := tally.MetricsQuery{Now: p.now(), Currency: p.currency, ChurnWindow: window}
	if t.Before(q.Now) {
		q.Now, q.CreatedBy = t, t
	}
	return p.svc.Store().Metrics(ctx, q)
}

// kpi is a value metric that reads one figure at the end and the start of
// the range.
func (p *plugin) kpi(key, label string, get func(tally.Metrics) int64) *sight.Metric {
	return sight.ValueMetric(key, label, func(ctx context.Context, r sight.Range) (sight.ValueResult, error) {
		window := r.To.Sub(r.From)
		cur, err := p.metricsAt(ctx, r.To, window)
		if err != nil {
			return sight.ValueResult{}, err
		}
		prev, err := p.metricsAt(ctx, r.From, window)
		if err != nil {
			return sight.ValueResult{}, err
		}
		return sight.ValueResult{Current: get(cur), Previous: get(prev)}, nil
	}).Can(PermDashboard)
}

// weekStart matches sight's week buckets, which start on Monday.
func weekStart(t time.Time) time.Time {
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
}

type attention struct {
	ID, Billable, Name, Issue, Plan string
	When                            time.Time
}

func (p *plugin) needsAttention(ctx context.Context) ([]attention, error) {
	now := p.now()
	var out []attention
	for _, lens := range []struct {
		q     tally.SubscriptionQuery
		issue string
	}{
		{tally.SubscriptionQuery{Lens: tally.LensPastDue}, "Past due"},
		{tally.SubscriptionQuery{Status: []tally.Status{tally.StatusIncomplete}}, "Payment needs action"},
		{tally.SubscriptionQuery{Lens: tally.LensGrace}, "Canceling"},
	} {
		lens.q.Now, lens.q.Limit = now, 10
		subs, _, err := p.svc.Store().ListSubscriptions(ctx, lens.q)
		if err != nil {
			return nil, err
		}
		for i := range subs {
			s := &subs[i]
			when := s.CurrentPeriodEnd
			if s.OnGracePeriod(now) {
				when = s.EndsAt
			}
			row := subRepo{p}.row(ctx, *s)
			out = append(out, attention{ID: s.ID, Billable: s.Billable.String(), Name: row.title(), Issue: lens.issue, Plan: p.planName(s.Plan), When: when})
		}
	}
	return out, nil
}

func (p *plugin) dashboard() []*sight.Metric {
	money := sight.FormatMoney(p.currency)
	mrr := p.kpi("tally-mrr", "MRR", func(m tally.Metrics) int64 { return m.MRR.Amount }).Format(money)
	arr := p.kpi("tally-arr", "ARR", func(m tally.Metrics) int64 { return m.ARR.Amount }).Format(money)
	active := p.kpi("tally-active", "Active subscribers", func(m tally.Metrics) int64 { return int64(m.Active) }).
		Link(p.href("tally_subscriptions"), "View")
	trialing := p.kpi("tally-trialing", "Trialing", func(m tally.Metrics) int64 { return int64(m.Trialing) }).
		Link(p.href("tally_subscriptions?lens=trialing"), "View")
	pastDue := p.kpi("tally-past-due", "Past due", func(m tally.Metrics) int64 { return int64(m.PastDue) }).LowerIsBetter().Width(2).
		Link(p.href("tally_subscriptions?lens=past_due"), "Review")
	churn := p.kpi("tally-churn", "Churn", func(m tally.Metrics) int64 { return int64(m.ChurnRateBP()) }).
		Format(sight.FormatPercentBP).LowerIsBetter().Ranges(sight.Days(30), sight.Days(90)).Width(2)

	trend := sight.TrendMetric("tally-mrr-trend", "MRR trend", func(ctx context.Context, r sight.Range) ([]sight.Point, error) {
		var pts []sight.Point
		for t := weekStart(r.From); t.Before(r.To) && !t.After(p.now()); t = t.AddDate(0, 0, 7) {
			m, err := p.metricsAt(ctx, t.AddDate(0, 0, 7), 0)
			if err != nil {
				return nil, err
			}
			pts = append(pts, sight.Point{At: t, Value: m.MRR.Amount})
		}
		return pts, nil
	}).Format(money).Bucket(sight.Week).Ranges(sight.Days(90), sight.YearToDate).Width(3).Can(PermDashboard)

	mix := sight.PartitionMetric("tally-plan-mix", "Plan mix", func(ctx context.Context, r sight.Range) ([]sight.Slice, error) {
		m, err := p.metricsAt(ctx, r.To, 0)
		if err != nil {
			return nil, err
		}
		out := make([]sight.Slice, 0, len(m.PlanMix))
		for _, pc := range m.PlanMix {
			out = append(out, sight.Slice{Label: p.planName(pc.Plan), Value: int64(pc.Count)})
		}
		return out, nil
	}).Donut().Ranges(sight.Today).Can(PermDashboard)

	todo := sight.TableWidget("tally-attention", "Needs attention", p.needsAttention,
		sight.Column[attention]{Label: "Billable", Cell: func(a *attention) string { return a.Name },
			Link: func(a *attention) string { return p.href("tally_subscriptions/" + a.ID) }},
		sight.Column[attention]{Label: "ID", Cell: func(a *attention) string { return a.Billable }},
		sight.Column[attention]{Label: "Issue", Cell: func(a *attention) string { return a.Issue }},
		sight.Column[attention]{Label: "Plan", Cell: func(a *attention) string { return a.Plan }},
		sight.Column[attention]{Label: "Since / ends", Numeric: true, Cell: func(a *attention) string { return a.When.UTC().Format("Jan 2") }},
	).Width(4).Link(p.href("tally_subscriptions?lens=past_due"), "All past due").Can(PermDashboard)

	return []*sight.Metric{mrr, arr, active, trialing, pastDue, churn, trend, mix, todo}
}
