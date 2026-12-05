-- +fletch up
CREATE TABLE "billing_credit_ledger" (
  "id" UUID PRIMARY KEY,
  "billable_type" TEXT NOT NULL,
  "billable_id" TEXT NOT NULL,
  "seq" BIGINT NOT NULL,
  "delta" BIGINT NOT NULL,
  "balance_after" BIGINT NOT NULL,
  "reason" TEXT NOT NULL,
  "ref" TEXT NOT NULL,
  "idempotency_key" TEXT,
  "expires_at" TIMESTAMPTZ,
  "created_at" TIMESTAMPTZ NOT NULL
);
CREATE UNIQUE INDEX "billing_credit_ledger_idempotency_key_key" ON "billing_credit_ledger" ("idempotency_key");
CREATE UNIQUE INDEX "billing_credit_ledger_billable_type_billable_id_seq_key" ON "billing_credit_ledger" ("billable_type", "billable_id", "seq");

-- +fletch down
DROP TABLE "billing_credit_ledger";
