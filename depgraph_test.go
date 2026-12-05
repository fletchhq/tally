package tally_test

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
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

// TestStdlibOnly: tally and tally/stripe require no other module and link only
// the standard library and themselves, tests included.
func TestStdlibOnly(t *testing.T) {
	for _, dir := range []string{".", "stripe"} {
		t.Run(dir, func(t *testing.T) {
			self := strings.TrimSpace(goOut(t, dir, "list", "-m"))
			if mods := strings.Fields(goOut(t, dir, "list", "-m", "-f", "{{.Path}}", "all")); !slices.Equal(mods, []string{self}) {
				t.Errorf("%s requires other modules: %v", self, mods)
			}
			out := goOut(t, dir, "list", "-deps", "-test", "-f", "{{.ImportPath}}|{{.Standard}}|{{with .Module}}{{.Path}}{{end}}", "./...")
			for line := range strings.Lines(out) {
				f := strings.Split(strings.TrimSpace(line), "|")
				if len(f) == 3 && f[1] != "true" && f[2] != self {
					t.Errorf("%s depends on %s (module %q)", self, f[0], f[2])
				}
			}
		})
	}
}
