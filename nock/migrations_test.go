package nock_test

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"

	nockdb "github.com/fletchhq/fletch/nock"
	tallynock "github.com/fletchhq/tally/nock"
)

var update = flag.Bool("update", false, "rewrite the embedded migrations from Tables")

const migrationFile = "20261205000000_tally_billing.sql"

// TestMigrationsMatchTables keeps the embedded migrations equal to what the
// Nock differ generates from Tables. Run with -update after changing Tables
// (and add a new migration instead once the first one has shipped).
func TestMigrationsMatchTables(t *testing.T) {
	for _, d := range []nockdb.Dialect{nockdb.SQLite, nockdb.Postgres} {
		want, err := tallynock.GenerateMigration(d)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join("migrations", string(d), migrationFile)
		if *update {
			if err := os.WriteFile(path, want, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s is stale (run go test -run TestMigrationsMatchTables -update): %v", path, err)
		}
	}
}
