package portal

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/portal/internal/views"
)

const invoicesPerPage = 10

var invoiceStatuses = []struct {
	status tally.InvoiceStatus
	label  string
	tone   string
}{
	{tally.InvoiceOpen, "Open", "warn"},
	{tally.InvoicePaidStatus, "Paid", "ok"},
	{tally.InvoiceVoid, "Void", "neutral"},
	{tally.InvoiceUncollectible, "Uncollectible", "danger"},
	{tally.InvoiceDraft, "Draft", "neutral"},
}

func invoiceStatus(s tally.InvoiceStatus) (label, tone string) {
	for _, st := range invoiceStatuses {
		if st.status == s {
			return st.label, st.tone
		}
	}
	return humanize(string(s)), "neutral"
}

func (p *Portal) invoices(rc *reqCtx) {
	q := rc.r.URL.Query()
	status := tally.InvoiceStatus(q.Get("status"))
	known := status == ""
	opts := []views.StatusOption{{Value: "", Label: "All statuses", Selected: status == ""}}
	for _, st := range invoiceStatuses {
		known = known || st.status == status
		opts = append(opts, views.StatusOption{Value: string(st.status), Label: st.label, Selected: st.status == status})
	}
	if !known {
		status = ""
	}
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(page, 1)
	invs, total, err := p.svc.Store().ListInvoices(rc.ctx, tally.InvoiceQuery{
		Billable: rc.ref, Status: status, Limit: invoicesPerPage, Offset: (page - 1) * invoicesPerPage,
	})
	if err != nil {
		p.fail(rc, "listing invoices", err)
		return
	}
	v := views.Invoices{Action: rc.href("invoices"), Statuses: opts, Email: rc.b.BillingEmail()}
	for _, inv := range invs {
		label, tone := invoiceStatus(inv.Status)
		row := views.InvoiceRow{
			Date: fmtDate(inv.CreatedAt, rc.loc), Number: inv.Number, Status: label, StatusTone: tone,
			Amount: inv.Total.Format(), PDFURL: inv.PDFURL,
			Open: inv.Status == tally.InvoiceOpen, Void: inv.Status == tally.InvoiceVoid,
		}
		if row.Number == "" {
			row.Number = inv.ProviderID
		}
		if !inv.PeriodStart.IsZero() && !inv.PeriodEnd.IsZero() {
			row.Period = fmtRange(inv.PeriodStart, inv.PeriodEnd, rc.loc)
		}
		if row.Open {
			row.PayURL = inv.HostedURL
		}
		if p.receipt != nil && inv.Status == tally.InvoicePaidStatus {
			row.ReceiptURL = rc.href("receipt") + "/" + url.PathEscape(inv.ID)
		}
		v.Rows = append(v.Rows, row)
	}
	pages := (total + invoicesPerPage - 1) / invoicesPerPage
	v.Showing = fmt.Sprintf("Showing %d of %d invoices", len(invs), total)
	if pages > 1 {
		v.PageText = fmt.Sprintf("%d / %d", page, pages)
		link := func(n int) string {
			u := url.Values{"page": {strconv.Itoa(n)}}
			if status != "" {
				u.Set("status", string(status))
			}
			return rc.href("invoices") + "?" + u.Encode()
		}
		if page > 1 {
			v.PrevHref = link(page - 1)
		}
		if page < pages {
			v.NextHref = link(page + 1)
		}
	}
	v.Empty = "Invoices appear here after your first payment."
	if sub, err := p.current(rc); err == nil && sub != nil && sub.OnTrial(rc.now) {
		v.Empty = "Your first invoice will appear here on " + fmtDate(sub.TrialEndsAt, rc.loc) + ", when the trial ends."
	}
	if status != "" && total == 0 {
		v.Empty = "No invoices match this filter."
	}
	p.render(rc, pageOpts{tab: "invoices", title: "Invoices & receipts",
		lead: "PDFs are " + p.providerName() + "'s own legal invoices, with tax lines — they are linked, never re-rendered."}, v)
}

func (p *Portal) serveReceipt(rc *reqCtx, id string) {
	if p.receipt == nil {
		http.NotFound(rc.w, rc.r)
		return
	}
	inv, err := p.svc.Store().Invoice(rc.ctx, id)
	if err != nil || inv.Billable != rc.ref || inv.Status != tally.InvoicePaidStatus {
		http.NotFound(rc.w, rc.r)
		return
	}
	pdf, err := p.receipt(rc.ctx, rc.b, inv)
	if err != nil {
		p.fail(rc, "rendering a receipt", err)
		return
	}
	name := inv.Number
	if name == "" {
		name = inv.ID
	}
	h := rc.w.Header()
	h.Set("Content-Type", "application/pdf")
	h.Set("Content-Disposition", `inline; filename="receipt-`+safeFileName(name)+`.pdf"`)
	h.Set("Cache-Control", "private, no-store")
	if rc.r.Method != http.MethodHead {
		_, _ = rc.w.Write(pdf)
	}
}

func safeFileName(s string) string {
	b := []byte(s)
	for i, c := range b {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		if !ok {
			b[i] = '-'
		}
	}
	return string(b)
}
