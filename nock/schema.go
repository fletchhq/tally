// Package nock persists tally's billing mirror with Fletch's Nock database
// toolkit, on SQLite and Postgres. Tables declares the billing_* tables for
// an app's own schema; EnsureSchema applies them to a database with tally's
// own migration table; NewStore implements tally.Store.
package nock

import (
	"embed"
	"fmt"
	"io/fs"
	"slices"

	nockdb "github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/schema"
)

// Tables returns the billing tables, in foreign key order.
func Tables() []*schema.TableDef { return append(billingTables(), creditTables()...) }

// migrationSteps are the embedded migrations, oldest first, with the tables
// each one adds.
var migrationSteps = []struct {
	file   string
	tables func() []*schema.TableDef
}{
	{"20261205000000_tally_billing.sql", billingTables},
	{"20261205000001_tally_credits.sql", creditTables},
}

func creditTables() []*schema.TableDef {
	return []*schema.TableDef{
		schema.Table("billing_credit_ledger",
			schema.Col("id").UUID().PrimaryKey(),
			schema.Col("billable_type").Text().NotNull(),
			schema.Col("billable_id").Text().NotNull(),
			schema.Col("seq").BigInt().NotNull(),
			schema.Col("delta").BigInt().NotNull(),
			schema.Col("balance_after").BigInt().NotNull(),
			schema.Col("reason").Text().NotNull(),
			schema.Col("ref").Text().NotNull(),
			schema.Col("idempotency_key").Text().Unique(),
			schema.Col("expires_at").Timestamptz(),
			schema.Col("created_at").Timestamptz().NotNull(),
		).Unique("billable_type", "billable_id", "seq"),
	}
}

func billingTables() []*schema.TableDef {
	return []*schema.TableDef{
		schema.Table("billing_customers",
			schema.Col("id").UUID().PrimaryKey(),
			schema.Col("billable_type").Text().NotNull(),
			schema.Col("billable_id").Text().NotNull(),
			schema.Col("provider").Text().NotNull(),
			schema.Col("provider_customer_id").Text().NotNull(),
			schema.Col("email").Text().NotNull(),
			schema.Col("name").Text().NotNull(),
			schema.Col("tax_exempt").Bool().NotNull(),
			schema.Col("metadata").JSONB(),
			schema.Col("created_at").Timestamptz().NotNull(),
			schema.Col("updated_at").Timestamptz().NotNull(),
		).Unique("billable_type", "billable_id", "provider").Unique("provider", "provider_customer_id"),

		schema.Table("billing_subscriptions",
			schema.Col("id").UUID().PrimaryKey(),
			schema.Col("customer_id").UUID().References("billing_customers.id").OnDelete(schema.SetNull),
			schema.Col("billable_type").Text().NotNull(),
			schema.Col("billable_id").Text().NotNull(),
			schema.Col("name").Text().NotNull(),
			schema.Col("plan").Text().NotNull(),
			schema.Col("provider").Text().NotNull(),
			schema.Col("provider_subscription_id").Text(),
			schema.Col("provider_customer_id").Text(),
			schema.Col("status").Text().NotNull(),
			schema.Col("quantity").BigInt().NotNull(),
			schema.Col("trial_ends_at").Timestamptz(),
			schema.Col("ends_at").Timestamptz(),
			schema.Col("current_period_start").Timestamptz(),
			schema.Col("current_period_end").Timestamptz(),
			schema.Col("cancel_at_period_end").Bool().NotNull(),
			schema.Col("canceled_at").Timestamptz(),
			schema.Col("past_due_since").Timestamptz(),
			schema.Col("comped_until").Timestamptz(),
			schema.Col("billing_mode").Text(),
			schema.Col("metadata").JSONB(),
			schema.Col("created_at").Timestamptz().NotNull(),
			schema.Col("updated_at").Timestamptz().NotNull(),
		).Unique("provider", "provider_subscription_id").Index("billable_type", "billable_id").Index("status"),

		schema.Table("billing_subscription_items",
			schema.Col("id").UUID().PrimaryKey(),
			schema.Col("subscription_id").UUID().NotNull().References("billing_subscriptions.id").OnDelete(schema.Cascade),
			schema.Col("position").Int().NotNull(),
			schema.Col("provider_item_id").Text(),
			schema.Col("price_lookup_key").Text().NotNull(),
			schema.Col("provider_price_id").Text().NotNull(),
			schema.Col("quantity").BigInt().NotNull(),
			schema.Col("metered").Bool().NotNull(),
			schema.Col("unit_amount").BigInt().NotNull(),
			schema.Col("currency").Text().NotNull(),
			schema.Col("interval").Text().NotNull(),
		).Index("subscription_id"),

		schema.Table("billing_invoices",
			schema.Col("id").UUID().PrimaryKey(),
			schema.Col("customer_id").UUID().References("billing_customers.id").OnDelete(schema.SetNull),
			schema.Col("billable_type").Text().NotNull(),
			schema.Col("billable_id").Text().NotNull(),
			schema.Col("subscription_id").UUID().References("billing_subscriptions.id").OnDelete(schema.SetNull),
			schema.Col("provider").Text().NotNull(),
			schema.Col("provider_invoice_id").Text().NotNull(),
			schema.Col("provider_customer_id").Text(),
			schema.Col("provider_subscription_id").Text(),
			schema.Col("number").Text(),
			schema.Col("status").Text().NotNull(),
			schema.Col("currency").Text().NotNull(),
			schema.Col("total").BigInt().NotNull(),
			schema.Col("amount_paid").BigInt().NotNull(),
			schema.Col("amount_due").BigInt().NotNull(),
			schema.Col("amount_refunded").BigInt().NotNull(),
			schema.Col("hosted_url").Text(),
			schema.Col("pdf_url").Text(),
			schema.Col("period_start").Timestamptz(),
			schema.Col("period_end").Timestamptz(),
			schema.Col("paid_at").Timestamptz(),
			schema.Col("action_required").Bool().NotNull(),
			schema.Col("created_at").Timestamptz().NotNull(),
		).Unique("provider", "provider_invoice_id").Index("billable_type", "billable_id").Index("subscription_id"),

		schema.Table("billing_prices",
			schema.Col("lookup_key").Text().NotNull(),
			schema.Col("provider").Text().NotNull(),
			schema.Col("provider_price_id").Text().NotNull(),
			schema.Col("provider_product_id").Text().NotNull(),
			schema.Col("active").Bool().NotNull(),
		).Unique("lookup_key", "provider"),

		schema.Table("billing_webhook_events",
			schema.Col("id").UUID().PrimaryKey(),
			schema.Col("provider").Text().NotNull(),
			schema.Col("event_id").Text().NotNull(),
			schema.Col("type").Text().NotNull(),
			schema.Col("object_type").Text().NotNull(),
			schema.Col("object_id").Text().NotNull(),
			schema.Col("payload").Bytes().NotNull(),
			schema.Col("received_at").Timestamptz().NotNull(),
			schema.Col("processed_at").Timestamptz(),
			schema.Col("attempts").Int().NotNull(),
			schema.Col("last_error").Text().NotNull(),
			schema.Col("replayed_by").Text().NotNull(),
		).Unique("provider", "event_id").
			PartialIndex("billing_webhook_events_unprocessed_idx", "processed_at IS NULL", "received_at"),

		schema.Table("billing_usage",
			schema.Col("id").UUID().PrimaryKey(),
			schema.Col("customer_id").UUID().NotNull().References("billing_customers.id").OnDelete(schema.Cascade),
			schema.Col("billable_type").Text().NotNull(),
			schema.Col("billable_id").Text().NotNull(),
			schema.Col("meter").Text().NotNull(),
			schema.Col("quantity").BigInt().NotNull(),
			schema.Col("idempotency_key").Text().NotNull().Unique(),
			schema.Col("occurred_at").Timestamptz().NotNull(),
			schema.Col("reported_at").Timestamptz(),
			schema.Col("attempts").Int().NotNull(),
			schema.Col("last_error").Text().NotNull(),
		).PartialIndex("billing_usage_pending_idx", "reported_at IS NULL", "occurred_at"),

		schema.Table("billing_generic_trials",
			schema.Col("billable_type").Text().NotNull(),
			schema.Col("billable_id").Text().NotNull(),
			schema.Col("plan").Text().NotNull(),
			schema.Col("trial_ends_at").Timestamptz().NotNull(),
			schema.Col("created_at").Timestamptz().NotNull(),
		).Unique("billable_type", "billable_id"),
	}
}

// MigrationTable is where EnsureSchema records tally's migrations, apart
// from the app's own.
const MigrationTable = "tally_migrations"

//go:embed migrations
var migrationFiles embed.FS

// Migrations returns the billing migrations for a dialect, as files an app
// can copy into its own migrations directory instead of calling
// EnsureSchema.
func Migrations(d nockdb.Dialect) (fs.FS, error) {
	switch d {
	case nockdb.SQLite, nockdb.Postgres:
		return fs.Sub(migrationFiles, "migrations/"+string(d))
	}
	return nil, fmt.Errorf("tally/nock: unsupported dialect %q", d)
}

// GenerateMigration renders all the billing tables as one migration for a
// dialect, with the Nock differ: what the embedded migrations add up to.
func GenerateMigration(d nockdb.Dialect) ([]byte, error) {
	return generate(d, nil, Tables())
}

func generate(d nockdb.Dialect, prev, next []*schema.TableDef) ([]byte, error) {
	spec := func(tables []*schema.TableDef) *diff.Schema {
		if tables == nil {
			return nil
		}
		s := &diff.Schema{}
		for _, t := range tables {
			s.Tables = append(s.Tables, t.Spec())
		}
		return s
	}
	res, err := diff.Generate(spec(prev), spec(next), diff.Options{Dialect: diff.Dialect(d)})
	if err != nil {
		return nil, err
	}
	return res.File(), nil
}

// generateSteps renders each embedded migration from the tables of its
// step, keyed by file name; a test keeps the files in step.
func generateSteps(d nockdb.Dialect) (map[string][]byte, error) {
	out := map[string][]byte{}
	var prev []*schema.TableDef
	for _, st := range migrationSteps {
		next := append(slices.Clone(prev), st.tables()...)
		b, err := generate(d, prev, next)
		if err != nil {
			return nil, err
		}
		out[st.file], prev = b, next
	}
	return out, nil
}
