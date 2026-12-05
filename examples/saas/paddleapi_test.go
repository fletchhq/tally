package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/tally"
	"github.com/fletchhq/tally/paddle"
)

const paddleWebhookSecret = "pdl_ntfset_saas_swap"

// paddleAPI is a stand-in for the slice of the Paddle Billing API the
// app's flow touches: catalog sync, customers, checkout transactions, and
// subscription reads. The adapter's full behavior is proven against its own
// mock in tally/paddle.
type paddleAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	seq       int
	products  []paddle.Product
	prices    map[string]paddle.Price
	customers map[string]*paddle.Customer
	txs       map[string]*paddle.Transaction
	txPrices  map[string][]paddle.TransactionItem
	subs      map[string]*paddle.Subscription
	order     []string
}

func newPaddleAPI(t *testing.T) billingAPI {
	t.Helper()
	p := &paddleAPI{t: t, prices: map[string]paddle.Price{}, customers: map[string]*paddle.Customer{},
		txs: map[string]*paddle.Transaction{}, txPrices: map[string][]paddle.TransactionItem{}, subs: map[string]*paddle.Subscription{}}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *paddleAPI) name() tally.ProviderName { return tally.ProviderPaddle }

func (p *paddleAPI) configure(cfg *Config) {
	cfg.Provider, cfg.PaddleKey, cfg.PaddleWebhookSecret, cfg.PaddleAPIBase = "paddle", "pdl_sdbx_apikey_saas", paddleWebhookSecret, p.srv.URL
}

func (p *paddleAPI) id(prefix string) string {
	p.seq++
	return fmt.Sprintf("%s_swap%04d", prefix, p.seq)
}

func (p *paddleAPI) lookupKeys() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, pr := range p.prices {
		out = append(out, pr.CustomData[paddle.CustomLookupKey])
	}
	return out
}

func (p *paddleAPI) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	decode := func(v any) {
		if err := json.Unmarshal(raw, v); err != nil {
			p.t.Errorf("paddle fake: %s %s: %v", r.Method, r.URL.Path, err)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	reply := func(data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "meta": map[string]any{"request_id": "req_swap",
			"pagination": map[string]any{"per_page": 200, "has_more": false}}})
	}
	missing := func() {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"type": "request_error", "code": "not_found", "detail": "not found"}})
	}
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/prices":
		out := []paddle.Price{}
		for _, pr := range p.prices {
			out = append(out, pr)
		}
		reply(out)
	case r.Method == http.MethodGet && path == "/products":
		reply(append([]paddle.Product{}, p.products...))
	case r.Method == http.MethodPost && path == "/products":
		var pp paddle.ProductParams
		decode(&pp)
		pd := paddle.Product{ID: p.id("pro"), Name: pp.Name, Description: pp.Description, Status: "active", CustomData: pp.CustomData}
		p.products = append(p.products, pd)
		reply(pd)
	case r.Method == http.MethodPost && path == "/prices":
		var pp paddle.PriceParams
		decode(&pp)
		pr := paddle.Price{ID: p.id("pri"), ProductID: pp.ProductID, Description: pp.Description, Status: "active",
			UnitPrice: pp.UnitPrice, BillingCycle: pp.BillingCycle, CustomData: pp.CustomData}
		p.prices[pr.ID] = pr
		reply(pr)
	case r.Method == http.MethodPost && path == "/customers":
		var cp paddle.CustomerParams
		decode(&cp)
		c := &paddle.Customer{ID: p.id("ctm"), Name: cp.Name, Email: cp.Email, Status: "active", CustomData: cp.CustomData, CreatedAt: time.Now().UTC()}
		p.customers[c.ID] = c
		reply(c)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/customers/") && strings.HasSuffix(path, "/payment-methods"):
		reply([]paddle.PaymentMethod{})
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/customers/"):
		c, ok := p.customers[strings.TrimPrefix(path, "/customers/")]
		if !ok {
			missing()
			return
		}
		var cp paddle.CustomerParams
		decode(&cp)
		c.Name, c.Email = cp.Name, cp.Email
		reply(c)
	case r.Method == http.MethodPost && path == "/transactions":
		var tp paddle.TransactionParams
		decode(&tp)
		tx := &paddle.Transaction{ID: p.id("txn"), Status: "ready", CustomerID: tp.CustomerID, CollectionMode: tp.CollectionMode,
			CustomData: tp.CustomData, CreatedAt: time.Now().UTC()}
		if tp.Checkout != nil {
			tx.Checkout = &struct {
				URL string `json:"url"`
			}{URL: tp.Checkout.URL + "?_ptxn=" + tx.ID}
		}
		p.txs[tx.ID], p.txPrices[tx.ID] = tx, tp.Items
		p.order = append(p.order, tx.ID)
		reply(tx)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/transactions/"):
		tx, ok := p.txs[strings.TrimPrefix(path, "/transactions/")]
		if !ok {
			missing()
			return
		}
		reply(tx)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/subscriptions/"):
		s, ok := p.subs[strings.TrimPrefix(path, "/subscriptions/")]
		if !ok {
			missing()
			return
		}
		reply(s)
	default:
		p.t.Errorf("paddle fake: unexpected %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}
}

// pay completes the newest transaction as Paddle Checkout does: a
// transaction with recurring prices creates a subscription. It returns the
// webhook deliveries that follow.
func (p *paddleAPI) pay(t *testing.T) []delivery {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.order) == 0 {
		t.Fatal("paddle fake: no transaction to pay")
	}
	tx := p.txs[p.order[len(p.order)-1]]
	tx.Status = "completed"
	now := time.Now().UTC().Truncate(time.Second)
	sub := &paddle.Subscription{ID: p.id("sub"), Status: "active", CustomerID: tx.CustomerID, CurrencyCode: "USD",
		CollectionMode: "automatic", CreatedAt: now, StartedAt: now, CustomData: tx.CustomData,
		CurrentBillingPeriod: &paddle.Period{StartsAt: now, EndsAt: now.AddDate(0, 1, 0)}}
	var trial *paddle.Period
	if te, _ := strconv.ParseInt(tx.CustomData[paddle.CustomTrialEnd], 10, 64); te > now.Unix() {
		sub.Status, trial = "trialing", &paddle.Period{StartsAt: now, EndsAt: time.Unix(te, 0).UTC()}
	}
	for _, it := range p.txPrices[tx.ID] {
		pr, ok := p.prices[it.PriceID]
		if !ok || pr.BillingCycle == nil {
			continue
		}
		sub.BillingCycle = pr.BillingCycle
		sub.Items = append(sub.Items, paddle.SubscriptionItem{Status: "active", Quantity: it.Quantity, Recurring: true,
			TrialDates: trial, Price: pr})
	}
	if len(sub.Items) == 0 {
		return nil
	}
	p.subs[sub.ID], tx.SubscriptionID = sub, sub.ID
	body, err := json.Marshal(map[string]any{
		"event_id": p.id("evt"), "event_type": "subscription.created", "occurred_at": now.Format(time.RFC3339Nano),
		"notification_id": p.id("ntf"), "data": map[string]string{"id": sub.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	return []delivery{{body: body, header: http.Header{"Paddle-Signature": {paddle.SignPayload(body, paddleWebhookSecret, time.Now())}}}}
}
