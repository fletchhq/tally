// Command saas is a runnable Homelytics-shaped SaaS on tally: a code-first
// catalog (Starter, Pro, per-seat Team, metered API) with prepaid API
// credit packs, tally/nock on SQLite, the self-serve portal at /billing,
// the Sight admin at /admin, the provider webhook at /webhooks/billing, and
// plan-gated routes.
//
// TALLY_PROVIDER picks fake (the default; no keys, with a local checkout
// page), stripe, or paddle. Nothing else changes between them.
//
//	go run .                                   # http://127.0.0.1:8080
//	TALLY_PROVIDER=stripe APP_SECRET=... STRIPE_SECRET_KEY=sk_test_... STRIPE_WEBHOOK_SECRET=whsec_... go run .
//	TALLY_PROVIDER=paddle APP_SECRET=... PADDLE_API_KEY=... PADDLE_WEBHOOK_SECRET=... \
//		PADDLE_API_BASE=https://sandbox-api.paddle.com PADDLE_CHECKOUT_URL=https://... go run .
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		slog.Error("saas", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	app, err := Build(ctx, cfg)
	if err != nil {
		return err
	}
	defer app.Close()

	srv := &http.Server{Addr: cfg.Addr, Handler: app.Handler, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("saas listening", "url", "http://"+cfg.Addr, "provider", app.Billing.Provider().Name())
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shut); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
