-- +fletch up
CREATE TABLE saas_credit_topups (
  checkout_id TEXT PRIMARY KEY,
  team_id TEXT NOT NULL,
  credits INTEGER NOT NULL,
  created_at TIMESTAMP NOT NULL
);

-- +fletch down
DROP TABLE saas_credit_topups;
