package nock_test

import (
	"bytes"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	nockdb "github.com/fletchhq/fletch/nock"
	tallynock "github.com/fletchhq/tally/nock"
)

var update = flag.Bool("update", false, "rewrite the embedded migrations from Tables")

// TestMigrationsMatchTables keeps each embedded migration equal to what the
// Nock differ generates for the tables its step adds. Run with -update
// after adding a step; never change the tables of a shipped step.
func TestMigrationsMatchTables(t *testing.T) {
	for _, d := range []nockdb.Dialect{nockdb.SQLite, nockdb.Postgres} {
		steps, err := tallynock.GenerateSteps(d)
		if err != nil {
			t.Fatal(err)
		}
		embedded, err := tallynock.Migrations(d)
		if err != nil {
			t.Fatal(err)
		}
		files, err := fs.Glob(embedded, "*.sql")
		if err != nil || len(files) != len(steps) {
			t.Fatalf("%s: %d embedded migrations %v, %d steps: %v", d, len(files), files, len(steps), err)
		}
		for file, want := range steps {
			path := filepath.Join("migrations", string(d), file)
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
}
