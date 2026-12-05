package tally_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const (
	tallyMod = "github.com/fletchhq/tally"
	// fletchPin is the one Fletch version every tally sub-module builds against.
	fletchPin = "v0.2.1-0.20261205130124-ef193bd5a716"
)

func goOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("go %s in %s: %v\n%s", strings.Join(args, " "), dir, err, stderr)
	}
	return string(out)
}

type goMod struct {
	Module  struct{ Path string }
	Require []struct {
		Path     string
		Version  string
		Indirect bool
	}
	Replace []struct {
		Old struct{ Path string }
		New struct{ Path, Version string }
	}
}

// depModules lists the non-standard modules linked by the packages of dir,
// with or without their tests.
func depModules(t *testing.T, dir string, tests bool) []string {
	t.Helper()
	args := []string{"list", "-deps", "-f", "{{if not .Standard}}{{with .Module}}{{.Path}}{{end}}{{end}}"}
	if tests {
		args = append(args, "-test")
	}
	var mods []string
	for line := range strings.Lines(goOut(t, dir, append(args, "./...")...)) {
		if m := strings.TrimSpace(line); m != "" && !slices.Contains(mods, m) {
			mods = append(mods, m)
		}
	}
	return mods
}

// TestModuleGraph enforces D8: tally (with tallytest) is stdlib-only, each
// adapter links only tally plus its one Fletch leaf, Fletch is pinned, and the
// only replace is the intra-repo tally => .. used before tagging.
func TestModuleGraph(t *testing.T) {
	for _, m := range []struct {
		dir string
		// build: modules non-test code may link besides itself.
		build []string
		// test: extra modules tests may link (drivers, harnesses).
		test []string
	}{
		{dir: "."},
		{dir: "stripe", build: []string{tallyMod}},
		{dir: "nock", build: []string{tallyMod, "github.com/fletchhq/fletch/nock"},
			test: []string{"github.com/fletchhq/fletch/nock/sqlite", "github.com/fletchhq/fletch/nock/postgres"}},
		{dir: "quiver", build: []string{tallyMod, "github.com/fletchhq/fletch/quiver"}},
	} {
		t.Run(m.dir, func(t *testing.T) {
			var mod goMod
			if err := json.Unmarshal([]byte(goOut(t, m.dir, "mod", "edit", "-json")), &mod); err != nil {
				t.Fatal(err)
			}
			self := mod.Module.Path
			direct := append(slices.Clone(m.build), m.test...)
			for _, r := range mod.Require {
				if !r.Indirect && !slices.Contains(direct, r.Path) {
					t.Errorf("%s directly requires %s", self, r.Path)
				}
				if strings.HasPrefix(r.Path, "github.com/fletchhq/fletch") && r.Version != fletchPin {
					t.Errorf("%s requires %s@%s, want %s", self, r.Path, r.Version, fletchPin)
				}
			}
			for _, r := range mod.Replace {
				if r.Old.Path != tallyMod || r.New.Path != ".." || r.New.Version != "" {
					t.Errorf("%s has replace %s => %s %s; only %s => .. is allowed", self, r.Old.Path, r.New.Path, r.New.Version, tallyMod)
				}
			}
			allowed := append([]string{self}, m.build...)
			for _, dep := range depModules(t, m.dir, false) {
				if !slices.Contains(allowed, dep) {
					t.Errorf("%s links module %s", self, dep)
				}
			}
			if m.test == nil {
				for _, dep := range depModules(t, m.dir, true) {
					if !slices.Contains(allowed, dep) {
						t.Errorf("%s tests link module %s", self, dep)
					}
				}
			}
			if m.dir == "." {
				if mods := strings.Fields(goOut(t, m.dir, "list", "-m", "-f", "{{.Path}}", "all")); !slices.Equal(mods, []string{self}) {
					t.Errorf("%s requires other modules: %v", self, mods)
				}
			}
		})
	}
}
