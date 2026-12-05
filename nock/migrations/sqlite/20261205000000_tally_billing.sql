-- +fletch up
CREATE TABLE "billing_customers" (
  "id" TEXT PRIMARY KEY,
  "billable_type" TEXT NOT NULL,
  "billable_id" TEXT NOT NULL,
  "provider" TEXT NOT NULL,
  "provider_customer_id" TEXT NOT NULL,
  "email" TEXT NOT NULL,
  "name" TEXT NOT NULL,
  "tax_exempt" BOOLEAN NOT NULL,
  "metadata" TEXT,
  "created_at" TIMESTAMP NOT NULL,
  "updated_at" TIMESTAMP NOT NULL
);
CREATE UNIQUE INDEX "billing_customers_billable_type_billable_id_provider_key" ON "billing_customers" ("billable_type", "billable_id", "provider");
CREATE UNIQUE INDEX "billing_customers_provider_provider_customer_id_key" ON "billing_customers" ("provider", "provider_customer_id");
CREATE TABLE "billing_generic_trials" (
  "billable_type" TEXT NOT NULL,
  "billable_id" TEXT NOT NULL,
  "plan" TEXT NOT NULL,
  "trial_ends_at" TIMESTAMP NOT NULL,
  "created_at" TIMESTAMP NOT NULL
);
CREATE UNIQUE INDEX "billing_generic_trials_billable_type_billable_id_key" ON "billing_generic_trials" ("billable_type", "billable_id");
CREATE TABLE "billing_prices" (
  "lookup_key" TEXT NOT NULL,
  "provider" TEXT NOT NULL,
  "provider_price_id" TEXT NOT NULL,
  "provider_product_id" TEXT NOT NULL,
  "active" BOOLEAN NOT NULL
);
CREATE UNIQUE INDEX "billing_prices_lookup_key_provider_key" ON "billing_prices" ("lookup_key", "provider");
CREATE TABLE "billing_webhook_events" (
  "id" TEXT PRIMARY KEY,
  "provider" TEXT NOT NULL,
  "event_id" TEXT NOT NULL,
  "type" TEXT NOT NULL,
  "object_type" TEXT NOT NULL,
  "object_id" TEXT NOT NULL,
  "payload" BLOB NOT NULL,
  "received_at" TIMESTAMP NOT NULL,
  "processed_at" TIMESTAMP,
  "attempts" INTEGER NOT NULL,
  "last_error" TEXT NOT NULL,
  "replayed_by" TEXT NOT NULL
);
CREATE UNIQUE INDEX "billing_webhook_events_provider_event_id_key" ON "billing_webhook_events" ("provider", "event_id");
CREATE INDEX "billing_webhook_events_unprocessed_idx" ON "billing_webhook_events" ("received_at") WHERE processed_at IS NULL;
CREATE TABLE "billing_subscriptions" (
  "id" TEXT PRIMARY KEY,
  "customer_id" TEXT CONSTRAINT "billing_subscriptions_customer_id_fkey" REFERENCES "billing_customers" ("id") ON DELETE SET NULL,
  "billable_type" TEXT NOT NULL,
  "billable_id" TEXT NOT NULL,
  "name" TEXT NOT NULL,
  "plan" TEXT NOT NULL,
  "provider" TEXT NOT NULL,
  "provider_subscription_id" TEXT,
  "provider_customer_id" TEXT,
  "status" TEXT NOT NULL,
  "quantity" INTEGER NOT NULL,
  "trial_ends_at" TIMESTAMP,
  "ends_at" TIMESTAMP,
  "current_period_start" TIMESTAMP,
  "current_period_end" TIMESTAMP,
  "cancel_at_period_end" BOOLEAN NOT NULL,
  "canceled_at" TIMESTAMP,
  "past_due_since" TIMESTAMP,
  "comped_until" TIMESTAMP,
  "billing_mode" TEXT,
  "metadata" TEXT,
  "created_at" TIMESTAMP NOT NULL,
  "updated_at" TIMESTAMP NOT NULL
);
CREATE UNIQUE INDEX "billing_subscriptions_provider_provider_subscription_id_key" ON "billing_subscriptions" ("provider", "provider_subscription_id");
CREATE INDEX "billing_subscriptions_billable_type_billable_id_idx" ON "billing_subscriptions" ("billable_type", "billable_id");
CREATE INDEX "billing_subscriptions_status_idx" ON "billing_subscriptions" ("status");
CREATE TABLE "billing_usage" (
  "id" TEXT PRIMARY KEY,
  "customer_id" TEXT NOT NULL CONSTRAINT "billing_usage_customer_id_fkey" REFERENCES "billing_customers" ("id") ON DELETE CASCADE,
  "billable_type" TEXT NOT NULL,
  "billable_id" TEXT NOT NULL,
  "meter" TEXT NOT NULL,
  "quantity" INTEGER NOT NULL,
  "idempotency_key" TEXT NOT NULL,
  "occurred_at" TIMESTAMP NOT NULL,
  "reported_at" TIMESTAMP,
  "attempts" INTEGER NOT NULL,
  "last_error" TEXT NOT NULL
);
CREATE UNIQUE INDEX "billing_usage_idempotency_key_key" ON "billing_usage" ("idempotency_key");
CREATE INDEX "billing_usage_pending_idx" ON "billing_usage" ("occurred_at") WHERE reported_at IS NULL;
CREATE TABLE "billing_invoices" (
  "id" TEXT PRIMARY KEY,
  "customer_id" TEXT CONSTRAINT "billing_invoices_customer_id_fkey" REFERENCES "billing_customers" ("id") ON DELETE SET NULL,
  "billable_type" TEXT NOT NULL,
  "billable_id" TEXT NOT NULL,
  "subscription_id" TEXT CONSTRAINT "billing_invoices_subscription_id_fkey" REFERENCES "billing_subscriptions" ("id") ON DELETE SET NULL,
  "provider" TEXT NOT NULL,
  "provider_invoice_id" TEXT NOT NULL,
  "provider_customer_id" TEXT,
  "provider_subscription_id" TEXT,
  "number" TEXT,
  "status" TEXT NOT NULL,
  "currency" TEXT NOT NULL,
  "total" INTEGER NOT NULL,
  "amount_paid" INTEGER NOT NULL,
  "amount_due" INTEGER NOT NULL,
  "amount_refunded" INTEGER NOT NULL,
  "hosted_url" TEXT,
  "pdf_url" TEXT,
  "period_start" TIMESTAMP,
  "period_end" TIMESTAMP,
  "paid_at" TIMESTAMP,
  "action_required" BOOLEAN NOT NULL,
  "created_at" TIMESTAMP NOT NULL
);
CREATE UNIQUE INDEX "billing_invoices_provider_provider_invoice_id_key" ON "billing_invoices" ("provider", "provider_invoice_id");
CREATE INDEX "billing_invoices_billable_type_billable_id_idx" ON "billing_invoices" ("billable_type", "billable_id");
CREATE INDEX "billing_invoices_subscription_id_idx" ON "billing_invoices" ("subscription_id");
CREATE TABLE "billing_subscription_items" (
  "id" TEXT PRIMARY KEY,
  "subscription_id" TEXT NOT NULL CONSTRAINT "billing_subscription_items_subscription_id_fkey" REFERENCES "billing_subscriptions" ("id") ON DELETE CASCADE,
  "position" INTEGER NOT NULL,
  "provider_item_id" TEXT,
  "price_lookup_key" TEXT NOT NULL,
  "provider_price_id" TEXT NOT NULL,
  "quantity" INTEGER NOT NULL,
  "metered" BOOLEAN NOT NULL,
  "unit_amount" INTEGER NOT NULL,
  "currency" TEXT NOT NULL,
  "interval" TEXT NOT NULL
);
CREATE INDEX "billing_subscription_items_subscription_id_idx" ON "billing_subscription_items" ("subscription_id");

-- +fletch down
DROP TABLE "billing_subscription_items";
DROP TABLE "billing_invoices";
DROP TABLE "billing_usage";
DROP TABLE "billing_subscriptions";
DROP TABLE "billing_webhook_events";
DROP TABLE "billing_prices";
DROP TABLE "billing_generic_trials";
DROP TABLE "billing_customers";
