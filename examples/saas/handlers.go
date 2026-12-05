package main

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/tally"
)

type handlers struct {
	app   *App
	cfg   Config
	authn auth.Authenticator
}

var pages = template.Must(template.New("layout").Parse(`{{define "top"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} · Homelytics</title>
<style>body{font:15px/1.5 system-ui,sans-serif;max-width:44rem;margin:2rem auto;padding:0 1rem}nav a{margin-right:1rem}
table{border-collapse:collapse}td,th{padding:.25rem .75rem .25rem 0;text-align:left}.num{text-align:right;font-variant-numeric:tabular-nums}</style>
</head><body><nav><a href="/">Homelytics</a>{{with .User}}<a href="/billing">Billing</a><a href="/credits">API credits</a>{{if .Staff}}<a href="/admin">Admin</a>{{end}}{{end}}</nav>
<h1>{{.Title}}</h1>{{end}}
{{define "bottom"}}</body></html>{{end}}

{{define "home"}}{{template "top" .}}
<p>Signed in as {{.User.Name}}{{with .Team}} of {{.Name}}{{end}}.</p>
{{if .Team}}<p>Plan: <strong>{{.Plan}}</strong>. API credits: <strong>{{.Balance}}</strong>.</p>
<ul><li><a href="/reports/market">Market report</a> (Pro and Team)</li>
<li><a href="/api/v1/listings/stats">Listings API</a> (one credit per call)</li></ul>{{end}}
<form method="post" action="/logout"><input type="hidden" name="_csrf" value="{{.CSRF}}"><button>Sign out</button></form>
{{template "bottom"}}{{end}}

{{define "login"}}{{template "top" .}}
<p>Demo sign-in. Pick a user:</p>
{{range .Users}}<form method="post" action="/login"><input type="hidden" name="_csrf" value="{{$.CSRF}}">
<button name="as" value="{{.ID}}">{{.Name}}{{if .Staff}} (staff){{else}} ({{.Team}}){{end}}</button></form>{{end}}
{{template "bottom"}}{{end}}

{{define "upgrade"}}{{template "top" .}}
<p>Your plan does not include this. <a href="/billing">Choose a plan</a> to unlock it.</p>
{{template "bottom"}}{{end}}

{{define "report"}}{{template "top" .}}
<p>Median days on market for {{.Team.Name}}'s area: 23. Active listings up 4% month over month.</p>
{{template "bottom"}}{{end}}

{{define "credits"}}{{template "top" .}}
<p>Balance: <strong>{{.Balance}}</strong> credits. Each API call spends one.</p>
<form method="post" action="/credits/buy"><input type="hidden" name="_csrf" value="{{.CSRF}}">
<button>Buy {{.PackSize}} credits for {{.PackPrice}}</button></form>
{{with .Ledger}}<h2>Ledger</h2><table><tr><th>When</th><th>Reason</th><th class="num">Change</th><th class="num">Balance</th></tr>
{{range .}}<tr><td>{{.CreatedAt.Format "Jan 2 15:04"}}</td><td>{{.Reason}}</td><td class="num">{{.Delta}}</td><td class="num">{{.BalanceAfter}}</td></tr>{{end}}
</table>{{end}}
{{template "bottom"}}{{end}}

{{define "fakecheckout"}}{{template "top" .}}
<p>This is the fake provider's checkout. No card is needed.</p>
<form method="post"><input type="hidden" name="_csrf" value="{{.CSRF}}"><input type="hidden" name="return" value="{{.Return}}">
<button>Pay</button></form>
{{template "bottom"}}{{end}}`))

type page struct {
	Title     string
	User      *user
	Team      *team
	CSRF      string
	Plan      string
	Balance   int64
	Users     []user
	Ledger    []tally.CreditEntry
	PackSize  int
	PackPrice string
	Return    string
}

func (h *handlers) render(w http.ResponseWriter, r *http.Request, status int, name string, p page) {
	p.CSRF = auth.CSRFTokenFromRequest(r)
	if u, ok := currentUser(r.Context()); ok {
		p.User = &u
		if t, ok := teams[u.Team]; ok && p.Team == nil {
			p.Team = &t
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := pages.ExecuteTemplate(w, name, p); err != nil {
		slog.Error("render", "page", name, "err", err)
	}
}

func (h *handlers) fail(w http.ResponseWriter, what string, err error) {
	slog.Error(what, "err", err)
	http.Error(w, "something went wrong while "+what, http.StatusInternalServerError)
}

func (h *handlers) home(w http.ResponseWriter, r *http.Request) {
	u, ok := currentUser(r.Context())
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	p := page{Title: "Dashboard", Plan: "none"}
	if u.Team != "" {
		ref := tally.Ref("team", u.Team)
		if sub, err := h.app.Billing.Current(r.Context(), ref, ""); err == nil {
			p.Plan = sub.Plan
		}
		p.Balance, _ = h.app.Billing.CreditBalance(r.Context(), ref)
	}
	h.render(w, r, http.StatusOK, "home", p)
}

func (h *handlers) loginPage(w http.ResponseWriter, r *http.Request) {
	p := page{Title: "Sign in"}
	for _, id := range []string{"ada", "bob", "opal"} {
		p.Users = append(p.Users, users[id])
	}
	h.render(w, r, http.StatusOK, "login", p)
}

func (h *handlers) login(w http.ResponseWriter, r *http.Request) {
	u, ok := users[r.PostFormValue("as")]
	ca, isCookie := h.authn.(cookieAuth)
	if !ok || !isCookie {
		http.Error(w, "unknown user", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: ca.sign(u.ID), Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: strings.HasPrefix(h.cfg.PublicURL, "https://")})
	to := "/"
	if u.Staff {
		to = "/admin"
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (h *handlers) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// upgrade answers requests a plan does not cover.
func (h *handlers) upgrade(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "your plan does not include API access", "upgrade": "/billing"})
		return
	}
	h.render(w, r, http.StatusPaymentRequired, "upgrade", page{Title: "Upgrade to continue"})
}

func (h *handlers) marketReport(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, http.StatusOK, "report", page{Title: "Market report"})
}

// apiStats spends one prepaid credit per call. An Idempotency-Key header
// makes a retried call free.
func (h *handlers) apiStats(w http.ResponseWriter, r *http.Request) {
	ref, _ := teamOf(r)
	key := r.Header.Get("Idempotency-Key")
	if key != "" {
		key = "api:" + ref.ID + ":" + key
	}
	e, err := h.app.Billing.DebitCredits(r.Context(), ref, tally.CreditDebitParams{
		Amount: 1, Reason: "API call", Ref: r.URL.Path, IdempotencyKey: key,
	})
	switch {
	case errors.Is(err, tally.ErrInsufficientCredits):
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "out of API credits", "buy": "/credits"})
		return
	case err != nil:
		h.fail(w, "spending an API credit", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"team": ref.ID, "active_listings": 62, "median_days_on_market": 23, "credits_left": e.BalanceAfter,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *handlers) team(w http.ResponseWriter, r *http.Request) (tally.BillableRef, bool) {
	ref, ok := teamOf(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}
	return ref, ok
}

func (h *handlers) creditsPage(w http.ResponseWriter, r *http.Request) {
	ref, ok := h.team(w, r)
	if !ok {
		return
	}
	if err := h.app.settleTopUps(r.Context(), ref); err != nil {
		slog.Warn("settling credit packs", "team", ref.ID, "err", err)
	}
	bal, err := h.app.Billing.CreditBalance(r.Context(), ref)
	if err != nil {
		h.fail(w, "reading the credit balance", err)
		return
	}
	led, err := h.app.Billing.CreditLedger(r.Context(), ref, tally.Page{Limit: 10})
	if err != nil {
		h.fail(w, "reading the credit ledger", err)
		return
	}
	h.render(w, r, http.StatusOK, "credits", page{Title: "API credits", Balance: bal, Ledger: led,
		PackSize: creditsPerTopUp, PackPrice: topUpPrice.Format()})
}

func (h *handlers) absolute(r *http.Request, path string) string {
	if h.cfg.PublicURL != "" {
		return strings.TrimRight(h.cfg.PublicURL, "/") + path
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + path
}

// buyCredits starts a one-off checkout for a credit pack and remembers it,
// so the return page can grant the credits once the provider says paid.
func (h *handlers) buyCredits(w http.ResponseWriter, r *http.Request) {
	ref, ok := h.team(w, r)
	if !ok {
		return
	}
	red, err := h.app.Billing.Checkout(r.Context(), ref, tally.CheckoutRequest{
		Mode:       tally.CheckoutPayment,
		Items:      []tally.CheckoutItem{{Name: strconv.Itoa(creditsPerTopUp) + " API credits", Amount: topUpPrice, Quantity: 1}},
		SuccessURL: h.absolute(r, "/credits/return"), CancelURL: h.absolute(r, "/credits"),
		Metadata: map[string]string{"saas_credits": strconv.Itoa(creditsPerTopUp)},
	})
	if err != nil {
		h.fail(w, "starting the checkout", err)
		return
	}
	if _, err := h.app.db.ExecContext(r.Context(),
		"INSERT INTO saas_credit_topups (checkout_id, team_id, credits, created_at) VALUES (?, ?, ?, ?)",
		red.ID, ref.ID, creditsPerTopUp, time.Now().UTC()); err != nil {
		h.fail(w, "recording the checkout", err)
		return
	}
	http.Redirect(w, r, red.URL, http.StatusSeeOther)
}

func (h *handlers) creditsReturn(w http.ResponseWriter, r *http.Request) {
	ref, ok := h.team(w, r)
	if !ok {
		return
	}
	if err := h.app.settleTopUps(r.Context(), ref); err != nil {
		h.fail(w, "settling the credit purchase", err)
		return
	}
	http.Redirect(w, r, "/credits", http.StatusSeeOther)
}

// settleTopUps grants the credits of the team's paid checkouts, asking the
// provider rather than trusting the redirect. tally sends no domain event
// for a completed one-off checkout, so the return page and every credits
// page view settle what is pending. The grant is idempotent per checkout,
// so a reload or a second tab grants once.
func (a *App) settleTopUps(ctx context.Context, ref tally.BillableRef) error {
	type pending struct {
		id      string
		credits int64
	}
	rows, err := a.db.QueryContext(ctx, "SELECT checkout_id, credits FROM saas_credit_topups WHERE team_id = ?", ref.ID)
	if err != nil {
		return err
	}
	var ps []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.credits); err != nil {
			rows.Close()
			return err
		}
		ps = append(ps, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range ps {
		res, err := a.Billing.Provider().CheckoutSession(ctx, p.id)
		if err != nil {
			return err
		}
		switch {
		case res.PaymentStatus == "paid":
			if _, err := a.Billing.GrantCredits(ctx, ref, tally.CreditGrantParams{
				Amount: p.credits, Reason: "Credit pack", Ref: p.id, IdempotencyKey: "topup:" + p.id,
			}); err != nil {
				return err
			}
		case res.Status != "expired":
			continue
		}
		if _, err := a.db.ExecContext(ctx, "DELETE FROM saas_credit_topups WHERE checkout_id = ?", p.id); err != nil {
			return err
		}
	}
	return nil
}

func (h *handlers) fakeCheckoutPage(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, http.StatusOK, "fakecheckout", page{Title: "Checkout", Return: r.URL.Query().Get("return")})
}

// fakeCheckoutPay completes a fake checkout and delivers its webhooks to
// the app's own endpoint, as the provider would.
func (h *handlers) fakeCheckoutPay(w http.ResponseWriter, r *http.Request) {
	if err := h.app.fake.CompleteCheckout(r.PathValue("id")); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err := h.app.fake.Deliver(h.app.Billing.WebhookHandler()); err != nil {
		h.fail(w, "delivering the fake webhooks", err)
		return
	}
	to := r.PostFormValue("return")
	if !strings.HasPrefix(to, h.absolute(r, "/")) {
		to = "/"
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}
