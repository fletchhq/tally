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
	tallyMod = "fletch.page/tally"
	// tallyPin is the released tally version every sub-module builds against.
	tallyPin = "v0.2.0"
	// fletchPin is the one Fletch version every tally sub-module builds against.
	fletchPin = "v0.5.0"
	sightMod  = "fletch.page/sight"
	// sightPin is the Sight version tally/sight builds against.
	sightPin = "v0.4.0"
)

// fletchLeaf reports whether path is a Fletch framework module, as opposed to
// a sibling module such as Sight or tally that shares the fletch.page domain.
func fletchLeaf(path string) bool {
	if path == sightMod || path == tallyMod || strings.HasPrefix(path, sightMod+"/") || strings.HasPrefix(path, tallyMod+"/") {
		return false
	}
	return path == "fletch.page" || strings.HasPrefix(path, "fletch.page/")
}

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
// adapter links only tally plus its one Fletch leaf, tally and Fletch are
// pinned to released versions, and no published module has a replace.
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
		{dir: "paddle", build: []string{tallyMod}},
		{dir: "nock", build: []string{tallyMod, "fletch.page/nock"},
			test: []string{"fletch.page/nock/sqlite", "fletch.page/nock/postgres"}},
		{dir: "quiver", build: []string{tallyMod, "fletch.page/quiver"}},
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
				if fletchLeaf(r.Path) && r.Version != fletchPin {
					t.Errorf("%s requires %s@%s, want %s", self, r.Path, r.Version, fletchPin)
				}
				if r.Path == tallyMod && r.Version != tallyPin {
					t.Errorf("%s requires %s@%s, want %s", self, r.Path, r.Version, tallyPin)
				}
			}
			for _, r := range mod.Replace {
				t.Errorf("%s has replace %s => %s %s; published modules allow none", self, r.Old.Path, r.New.Path, r.New.Version)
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

// TestBillingUIDependsOnlyOnLeaves enforces the billing UI rules: portal and
// sight never link each other, a provider adapter, or the root Fletch
// meta-module; they build against pinned tally, Fletch leaves, and Sight,
// and replace nothing.
func TestBillingUIDependsOnlyOnLeaves(t *testing.T) {
	providers := []string{tallyMod + "/stripe", tallyMod + "/paddle", "github.com/stripe/", "github.com/paddle", "github.com/PaddleHQ/"}
	for _, m := range []struct{ dir, other string }{
		{"portal", tallyMod + "/sight"},
		{"sight", tallyMod + "/portal"},
	} {
		t.Run(m.dir, func(t *testing.T) {
			var mod goMod
			if err := json.Unmarshal([]byte(goOut(t, m.dir, "mod", "edit", "-json")), &mod); err != nil {
				t.Fatal(err)
			}
			self := mod.Module.Path
			for _, r := range mod.Require {
				switch {
				case fletchLeaf(r.Path) && r.Version != fletchPin:
					t.Errorf("%s requires %s@%s, want %s", self, r.Path, r.Version, fletchPin)
				case r.Path == sightMod && r.Version != sightPin:
					t.Errorf("%s requires %s@%s, want %s", self, r.Path, r.Version, sightPin)
				case r.Path == tallyMod && r.Version != tallyPin:
					t.Errorf("%s requires %s@%s, want %s", self, r.Path, r.Version, tallyPin)
				}
			}
			for _, r := range mod.Replace {
				t.Errorf("%s has replace %s => %s %s; published modules allow none", self, r.Old.Path, r.New.Path, r.New.Version)
			}
			for _, dep := range depModules(t, m.dir, true) {
				switch {
				case dep == m.other:
					t.Errorf("%s links %s", self, dep)
				case dep == "fletch.page":
					t.Errorf("%s links the root Fletch meta-module", self)
				case slices.ContainsFunc(providers, func(p string) bool { return strings.HasPrefix(dep, p) }):
					t.Errorf("%s links provider module %s", self, dep)
				}
			}
		})
	}
}

// TestExampleUsesPublishedFletch keeps examples/saas buildable from a clean
// checkout: it replaces only tally's own modules, with paths inside the
// repository, and pins Fletch and Sight like the adapters.
func TestExampleUsesPublishedFletch(t *testing.T) {
	const dir = "examples/saas"
	var mod goMod
	if err := json.Unmarshal([]byte(goOut(t, dir, "mod", "edit", "-json")), &mod); err != nil {
		t.Fatal(err)
	}
	for _, r := range mod.Replace {
		if (r.Old.Path != tallyMod && !strings.HasPrefix(r.Old.Path, tallyMod+"/")) || !strings.HasPrefix(r.New.Path, "../") || r.New.Version != "" {
			t.Errorf("%s has replace %s => %s %s; only tally modules => ../.. paths are allowed", dir, r.Old.Path, r.New.Path, r.New.Version)
		}
	}
	for _, r := range mod.Require {
		switch {
		case fletchLeaf(r.Path) && r.Version != fletchPin:
			t.Errorf("%s requires %s@%s, want %s", dir, r.Path, r.Version, fletchPin)
		case r.Path == sightMod && r.Version != sightPin:
			t.Errorf("%s requires %s@%s, want %s", dir, r.Path, r.Version, sightPin)
		}
	}
}
