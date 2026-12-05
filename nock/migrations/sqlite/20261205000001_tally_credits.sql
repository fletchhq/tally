-- +fletch up
CREATE TABLE "billing_credit_ledger" (
  "id" TEXT PRIMARY KEY,
  "billable_type" TEXT NOT NULL,
  "billable_id" TEXT NOT NULL,
  "seq" INTEGER NOT NULL,
  "delta" INTEGER NOT NULL,
  "balance_after" INTEGER NOT NULL,
  "reason" TEXT NOT NULL,
  "ref" TEXT NOT NULL,
  "idempotency_key" TEXT,
  "expires_at" TIMESTAMP,
  "created_at" TIMESTAMP NOT NULL
);
CREATE UNIQUE INDEX "billing_credit_ledger_idempotency_key_key" ON "billing_credit_ledger" ("idempotency_key");
CREATE UNIQUE INDEX "billing_credit_ledger_billable_type_billable_id_seq_key" ON "billing_credit_ledger" ("billable_type", "billable_id", "seq");

-- +fletch down
DROP TABLE "billing_credit_ledger";
