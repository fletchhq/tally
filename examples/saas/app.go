package main

import (
	"context"
	"crypto/rand"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/sight"
	"github.com/fletchhq/tally"
	tallynock "github.com/fletchhq/tally/nock"
	"github.com/fletchhq/tally/paddle"
	"github.com/fletchhq/tally/portal"
	tallysight "github.com/fletchhq/tally/sight"
	"github.com/fletchhq/tally/stripe"
	"github.com/fletchhq/tally/tallytest"
)

// Config is everything the app reads from its environment. The provider
// is chosen here and nowhere else: portal, Sight, the webhook endpoint,
// and the feature gates are wired the same for every provider.
type Config struct {
	Addr string
	// Database is the SQLite file (or ":memory:").
	Database string
	// Provider is "fake" (in-memory, with a local checkout page), "stripe",
	// or "paddle".
	Provider string
	// PublicURL is the app's external URL, for provider return URLs.
	// Empty builds them from each request.
	PublicURL string
	// Secret signs sessions and CSRF tokens; at least 32 bytes.
	Secret []byte
	// SyncCatalog creates the catalog's products and prices at the
	// provider on startup.
	SyncCatalog bool

	StripeKey, StripeWebhookSecret, StripeAPIBase string
	PaddleKey, PaddleWebhookSecret, PaddleAPIBase string
	// PaddleCheckoutURL is the approved page that loads Paddle.js and
	// opens the transaction's checkout.
	PaddleCheckoutURL string
}

// loadConfig reads Config from the environment.
func loadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		Addr:     getenv("FLETCH_ADDR"),
		Database: cmpOr(getenv("DATABASE_PATH"), "saas.db"),
		Provider: cmpOr(getenv("TALLY_PROVIDER"), "fake"), PublicURL: getenv("APP_URL"),
		SyncCatalog: getenv("TALLY_SYNC_CATALOG") != "0",
		StripeKey:   getenv("STRIPE_SECRET_KEY"), StripeWebhookSecret: getenv("STRIPE_WEBHOOK_SECRET"),
		StripeAPIBase: getenv("STRIPE_API_BASE"),
		PaddleKey:     getenv("PADDLE_API_KEY"), PaddleWebhookSecret: getenv("PADDLE_WEBHOOK_SECRET"),
		PaddleAPIBase: getenv("PADDLE_API_BASE"), PaddleCheckoutURL: getenv("PADDLE_CHECKOUT_URL"),
	}
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:" + cmpOr(getenv("PORT"), "8080")
	}
	switch s := getenv("APP_SECRET"); {
	case len(s) >= 32:
		cfg.Secret = []byte(s)
	case s != "":
		return cfg, errors.New("APP_SECRET must be at least 32 bytes")
	case cfg.Provider != "fake":
		return cfg, errors.New("APP_SECRET is required with a real billing provider")
	default:
		cfg.Secret = make([]byte, 32)
		_, _ = rand.Read(cfg.Secret)
	}
	return cfg, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// App is the wired application.
type App struct {
	Billing *tally.Service
	Handler http.Handler
	db      *sqlite.DB
	fake    *tallytest.FakeProvider
	clock   *tallytest.Clock
}

// Close closes the database.
func (a *App) Close() error { return a.db.Close() }

type options struct {
	authn auth.Authenticator
	audit audit.Recorder
}

// Option replaces a default collaborator, for tests.
type Option func(*options)

// WithAuthenticator replaces the demo cookie sign-in.
func WithAuthenticator(a auth.Authenticator) Option { return func(o *options) { o.authn = a } }

// WithAuditRecorder replaces the slog audit recorder.
func WithAuditRecorder(r audit.Recorder) Option { return func(o *options) { o.audit = r } }

//go:embed database/migrations/*.sql
var appMigrations embed.FS

// Build opens the database, applies tally's and the app's migrations,
// connects the provider, syncs the catalog, and mounts every route.
func Build(ctx context.Context, cfg Config, opts ...Option) (*App, error) {
	o := options{authn: cookieAuth{cfg.Secret}, audit: slogAudit{}}
	for _, f := range opts {
		f(&o)
	}
	db, err := sqlite.Open(cfg.Database)
	if err != nil {
		return nil, err
	}
	a := &App{db: db}
	if err := a.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	provider, err := a.provider(cfg)
	if err != nil {
		db.Close()
		return nil, err
	}
	a.Billing = tally.New(provider, tallynock.NewStore(db),
		tally.WithCatalog(billingCatalog()),
		tally.WithKinds(tally.Kind("team", resolveTeam, tally.Authorize(authorizeTeam))),
		tally.WithLowBalanceThreshold(100),
		tally.WithListener(logEvents))
	if cfg.SyncCatalog {
		if _, err := a.Billing.SyncCatalog(ctx, false); err != nil {
			db.Close()
			return nil, fmt.Errorf("sync the catalog with %s: %w", provider.Name(), err)
		}
	}
	h, err := a.routes(cfg, o)
	if err != nil {
		db.Close()
		return nil, err
	}
	a.Handler = h
	return a, nil
}

func (a *App) migrate(ctx context.Context) error {
	if err := tallynock.EnsureSchema(ctx, a.db.Database); err != nil {
		return fmt.Errorf("tally migrations: %w", err)
	}
	fsys, err := fs.Sub(appMigrations, "database/migrations")
	if err != nil {
		return err
	}
	if _, err := migrate.New(a.db.Database, fsys, migrate.WithTable("saas_migrations")).Up(ctx); err != nil {
		return fmt.Errorf("app migrations: %w", err)
	}
	return nil
}

func (a *App) provider(cfg Config) (tally.Provider, error) {
	switch cfg.Provider {
	case "fake":
		a.clock = tallytest.NewClock(time.Now())
		a.fake = tallytest.NewFakeProvider(a.clock)
		return devCheckout{a.fake}, nil
	case "stripe":
		if cfg.StripeKey == "" || cfg.StripeWebhookSecret == "" {
			return nil, errors.New("TALLY_PROVIDER=stripe needs STRIPE_SECRET_KEY and STRIPE_WEBHOOK_SECRET")
		}
		var copts []stripe.Option
		if cfg.StripeAPIBase != "" {
			copts = append(copts, stripe.BaseURL(cfg.StripeAPIBase))
		}
		return stripe.NewProvider(stripe.New(cfg.StripeKey, copts...), cfg.StripeWebhookSecret), nil
	case "paddle":
		if cfg.PaddleKey == "" || cfg.PaddleWebhookSecret == "" {
			return nil, errors.New("TALLY_PROVIDER=paddle needs PADDLE_API_KEY and PADDLE_WEBHOOK_SECRET")
		}
		var copts []paddle.Option
		if cfg.PaddleAPIBase != "" {
			copts = append(copts, paddle.BaseURL(cfg.PaddleAPIBase))
		}
		var popts []paddle.ProviderOption
		if cfg.PaddleCheckoutURL != "" {
			popts = append(popts, paddle.WithCheckoutURL(cfg.PaddleCheckoutURL))
		}
		return paddle.NewProvider(paddle.New(cfg.PaddleKey, copts...), cfg.PaddleWebhookSecret, popts...), nil
	}
	return nil, fmt.Errorf("TALLY_PROVIDER %q is not fake, stripe, or paddle", cfg.Provider)
}

func (a *App) routes(cfg Config, o options) (http.Handler, error) {
	svc := a.Billing
	secure := strings.HasPrefix(cfg.PublicURL, "https://")
	csrf, err := auth.CSRF(cfg.Secret, auth.WithCSRFCookie("saas_csrf"), auth.WithCSRFSecure(secure))
	if err != nil {
		return nil, err
	}
	actor := func(r *http.Request) (portal.Actor, bool) {
		u, ok := currentUser(r.Context())
		if !ok || u.Team == "" {
			return portal.Actor{}, false
		}
		return portal.Actor{ID: u.ID, Name: u.Name, Billables: []tally.BillableRef{tally.Ref("team", u.Team)}}, true
	}
	popts := []portal.Option{
		portal.WithMode(portal.Hybrid), portal.WithBrand(portal.Brand{Name: "Homelytics"}),
		portal.WithActorFunc(actor), portal.WithCSRF(cfg.Secret),
	}
	if cfg.PublicURL != "" {
		popts = append(popts, portal.WithPublicURL(strings.TrimRight(cfg.PublicURL, "/")+"/billing"))
	}
	billing := portal.New(svc, popts...)

	policy, err := rbac.NewPolicy(adminRoles...)
	if err != nil {
		return nil, err
	}
	panel := sight.New("admin",
		sight.WithBrand(sight.Brand{Name: "Homelytics admin"}),
		sight.WithAuth(o.authn), sight.WithSubject(adminSubject), sight.WithPolicy(policy),
		sight.WithLoginURL("/login"), sight.WithCSRFSecret(cfg.Secret), sight.WithAudit(o.audit),
		sight.WithPlugins(tallysight.Plugin(svc, tallysight.WithAuditRecorder(o.audit), tallysight.WithPanelPath("/admin"))),
	)

	h := &handlers{app: a, cfg: cfg, authn: o.authn}
	mux := http.NewServeMux()
	for _, rt := range panel.Routes() {
		mux.Handle(rt.Prefix, rt.Handler)
	}
	mux.Handle("/billing", http.StripPrefix("/billing", billing))
	mux.Handle("/billing/", http.StripPrefix("/billing", billing))
	mux.Handle("POST /webhooks/billing", svc.WebhookHandler())

	gated := func(feature string, next http.HandlerFunc) http.Handler {
		return tally.RequireFeature(svc, teamOf, feature, http.HandlerFunc(h.upgrade))(next)
	}
	mux.Handle("GET /reports/market", gated(featureMarketReports, h.marketReport))
	mux.Handle("GET /api/v1/listings/stats", gated(featureAPI, h.apiStats))

	app := http.NewServeMux()
	app.HandleFunc("GET /{$}", h.home)
	app.HandleFunc("GET /login", h.loginPage)
	app.HandleFunc("POST /login", h.login)
	app.HandleFunc("POST /logout", h.logout)
	app.HandleFunc("GET /credits", h.creditsPage)
	app.HandleFunc("POST /credits/buy", h.buyCredits)
	app.HandleFunc("GET /credits/return", h.creditsReturn)
	if a.fake != nil {
		app.HandleFunc("GET /_fake/checkout/{id}", h.fakeCheckoutPage)
		app.HandleFunc("POST /_fake/checkout/{id}", h.fakeCheckoutPay)
	}
	mux.Handle("/", csrf(app))

	var root http.Handler = withUser(o.authn, mux)
	if a.clock != nil {
		root = tickClock(a.clock, root)
	}
	return root, nil
}

// logEvents is the app's billing listener: mail, analytics, and cache
// invalidation would hang off these.
func logEvents(_ context.Context, _ any, e tally.DomainEvent) error {
	attrs := []any{"event", e.EventName(), "billable", e.BillableRef().String()}
	if low, ok := e.(tally.CreditsLowBalance); ok {
		attrs = append(attrs, "balance", low.Balance, "threshold", low.Threshold)
	}
	slog.Info("billing", attrs...)
	return nil
}

// slogAudit writes Sight and tally audit events to the log. Use
// fletch/audit/postgres in production.
type slogAudit struct{}

func (slogAudit) Record(_ context.Context, e audit.Event) error {
	slog.Info("audit", "actor", e.Actor, "action", e.Action, "resource", e.Resource, "outcome", string(e.Outcome))
	return nil
}

// devCheckout sends fake checkouts to the app's own checkout page, so the
// whole flow runs locally without provider keys.
type devCheckout struct{ *tallytest.FakeProvider }

func (d devCheckout) Checkout(ctx context.Context, req tally.ProviderCheckout) (tally.Redirect, error) {
	red, err := d.FakeProvider.Checkout(ctx, req)
	if err != nil {
		return red, err
	}
	ret := strings.ReplaceAll(req.SuccessURL, "{CHECKOUT_SESSION_ID}", red.ID)
	u, err := url.Parse(ret)
	if err != nil {
		return tally.Redirect{}, err
	}
	page := url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/_fake/checkout/" + red.ID, RawQuery: url.Values{"return": {ret}}.Encode()}
	red.URL = page.String()
	return red, nil
}

// tickClock moves the fake provider's clock to the wall clock before each
// request.
func tickClock(c *tallytest.Clock, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if now := time.Now(); now.After(c.Now()) {
			c.Set(now)
		}
		next.ServeHTTP(w, r)
	})
}
