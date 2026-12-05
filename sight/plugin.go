// Package tallysight is tally's operator dashboard: a Sight plugin with
// billing KPIs, subscriptions, customers, invoices, and the webhook log,
// plus audited admin actions (refund, comp, trial extension, cancel and
// resume, seats, webhook replay, provider sync, pause, prepaid credit
// grants).
//
// Every figure comes from the local tally.Store; no page calls the
// provider. Every action is confirmed, checked against an rbac permission,
// and audited by the panel; actions a provider cannot do are not
// registered at all.
//
//	panel := sight.New("admin", sight.WithPlugins(tallysight.Plugin(svc,
//		tallysight.WithCurrency("USD"),
//		tallysight.WithRefundLimit(50_00, "tally:refund-large"))))
package tallysight

import (
	"context"
	"strings"
	"time"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/sight"
	"github.com/fletchhq/tally"
)

// The permissions the plugin's actions and dashboard check.
const (
	PermDashboard   rbac.Permission = "tally:dashboard"
	PermRefund      rbac.Permission = "tally:refund"
	PermComp        rbac.Permission = "tally:comp"
	PermExtendTrial rbac.Permission = "tally:extend-trial"
	PermCancel      rbac.Permission = "tally:cancel"
	PermSeats       rbac.Permission = "tally:seats"
	PermReplay      rbac.Permission = "tally:replay"
	PermSync        rbac.Permission = "tally:sync"
	PermPause       rbac.Permission = "tally:pause"
	// PermGrantCredits is registered only when the store keeps the credit
	// ledger (tally.CreditStore).
	PermGrantCredits rbac.Permission = "tally:grant-credits"
)

// AuditReader is an audit.Recorder that can read back the events of one
// resource ("tally_subscription/<id>"), newest first. Given one with
// WithAuditRecorder, subscription and customer pages show their trail.
type AuditReader interface {
	audit.Recorder
	Trail(ctx context.Context, resource string, limit int) ([]audit.Event, error)
}

// Option configures the plugin.
type Option func(*plugin)

// WithCurrency sets the currency of MRR, ARR, and refund amounts. Default
// USD.
func WithCurrency(code string) Option {
	return func(p *plugin) { p.currency = strings.ToUpper(code) }
}

// WithRefundLimit lets refunds up to cents through with tally:refund alone;
// larger ones also need largePerm.
func WithRefundLimit(cents int64, largePerm rbac.Permission) Option {
	return func(p *plugin) { p.refundLimit, p.refundLarge = cents, largePerm }
}

// WithStylesheet adds a same-origin stylesheet for plugin pages; the app
// serves it.
func WithStylesheet(href string) Option { return func(p *plugin) { p.styles = append(p.styles, href) } }

// WithAuditRecorder records a tally.<action> event, with the amounts and
// reason, beside the panel's own admin.<kind>.<action> event.
func WithAuditRecorder(rec audit.Recorder) Option { return func(p *plugin) { p.rec = rec } }

// WithPanelPath is the path the panel is served at, for the dashboard's
// links. Default "/admin".
func WithPanelPath(path string) Option {
	return func(p *plugin) { p.panelPath = "/" + strings.Trim(path, "/") }
}

type plugin struct {
	svc         *tally.Service
	currency    string
	refundLimit int64
	refundLarge rbac.Permission
	styles      []string
	rec         audit.Recorder
	panelPath   string
}

// Plugin returns the billing plugin for svc. Its PluginID is "tally".
func Plugin(svc *tally.Service, opts ...Option) sight.Plugin {
	p := &plugin{svc: svc, currency: "USD", panelPath: "/admin"}
	for _, o := range opts {
		o(p)
	}
	if p.panelPath == "/" {
		p.panelPath = ""
	}
	return p
}

func (p *plugin) PluginID() string { return "tally" }

func (p *plugin) Install(in *sight.Installer) error {
	in.Nav(sight.Group("Billing", "wallet"))
	for _, href := range p.styles {
		in.Stylesheet(href)
	}
	in.Dashboard(p.dashboard()...)
	invoices := p.invoiceResource()
	subs := p.subscriptionResource(invoices)
	customers := p.customerResource()
	customers.Relations(
		sight.HasManyVia[string]("customer_subscriptions", subs).Label("Subscriptions"),
		sight.HasManyVia[string]("customer_invoices", invoices).Label("Invoices"),
	)
	return in.Register(customers, subs, invoices, p.webhookResource())
}

func (p *plugin) now() time.Time { return p.svc.Now() }

func (p *plugin) href(slug string) string { return p.panelPath + "/" + slug }

// record writes the plugin's own audit event for a successful action.
func (p *plugin) record(ctx context.Context, action, resource string, meta map[string]any) {
	if p.rec == nil {
		return
	}
	_ = p.rec.Record(ctx, audit.Event{
		Actor: sight.Actor(ctx), Action: "tally." + action, Resource: resource,
		Outcome: audit.Success, Time: p.now(), Metadata: meta,
	})
}

// trail is the audit trail of a resource, one event per line, when the
// recorder can read it back.
func (p *plugin) trail(ctx context.Context, resource string) string {
	r, ok := p.rec.(AuditReader)
	if !ok {
		return ""
	}
	evs, err := r.Trail(ctx, resource, 20)
	if err != nil {
		return "The audit trail could not be read."
	}
	var b strings.Builder
	for _, e := range evs {
		b.WriteString(e.Time.UTC().Format("Jan 2 15:04"))
		b.WriteString(" · ")
		b.WriteString(e.Actor)
		b.WriteString(" · ")
		b.WriteString(e.Action)
		if reason, ok := e.Metadata["reason"].(string); ok && reason != "" {
			b.WriteString(" · “" + reason + "”")
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}
