package tally_test

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const apiFreezeFile = "testdata/api_freeze.txt"

var updateAPI = flag.Bool("update", false, "rewrite "+apiFreezeFile+" from the current source")

// TestAPIFreeze compares the exported API of package tally with the
// committed snapshot. Removing or changing anything, or adding a method to
// an existing interface, breaks every app and driver built on it; additions
// are recorded with -update.
func TestAPIFreeze(t *testing.T) {
	got := packageAPI(t, apiSource{dir: "."})
	if *updateAPI {
		if err := os.WriteFile(apiFreezeFile, []byte(strings.Join(got, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(apiFreezeFile)
	if err != nil {
		t.Fatalf("%v (run go test -run TestAPIFreeze . -update to create it)", err)
	}
	want := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	breaking, added := diffAPI(want, got)
	for _, l := range breaking {
		t.Errorf("breaking: %s", l)
	}
	if len(breaking) > 0 {
		t.Errorf("the frozen tally API changed incompatibly")
	}
	for _, l := range added {
		t.Errorf("not in %s: %s", apiFreezeFile, l)
	}
	if len(added) > 0 {
		t.Errorf("additive API changes: record them with go test -run TestAPIFreeze . -update")
	}
}

// TestAPIFreezeDetectsChanges proves the snapshot catches changed, removed,
// and added interface methods, a changed struct field, a var whose inferred
// type changes, and a const whose value changes, and treats a new function
// as additive.
func TestAPIFreezeDetectsChanges(t *testing.T) {
	const file = "store.go"
	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	const save = "SaveCustomer(ctx context.Context, c *Customer) error"
	const field = "\tSearch   string\n\tProvider ProviderName\n"
	for _, s := range []string{save, field} {
		if !bytes.Contains(src, []byte(s)) {
			t.Fatalf("%s no longer declares %q", file, s)
		}
	}
	cases := []struct {
		name         string
		base         func(string) string
		edit         func(string) string
		wantBreaking string
		wantAdditive string
	}{
		{
			name: "changed method",
			edit: func(s string) string {
				return strings.Replace(s, save, "SaveCustomer(ctx context.Context, c Customer) error", 1)
			},
			wantBreaking: "removed or changed: tally: imethod Store.SaveCustomer(context.Context, *Customer) error",
		},
		{
			name:         "removed method",
			edit:         func(s string) string { return strings.Replace(s, save, "", 1) },
			wantBreaking: "removed or changed: tally: imethod Store.SaveCustomer(context.Context, *Customer) error",
		},
		{
			name: "method added to a frozen interface",
			edit: func(s string) string {
				return strings.Replace(s, save, save+"\n\tDeleteCustomer(ctx context.Context, id string) error", 1)
			},
			wantBreaking: "tally: imethod Store.DeleteCustomer(context.Context, string) error",
		},
		{
			name: "changed field",
			edit: func(s string) string {
				return strings.Replace(s, field, "\tSearch   []string\n\tProvider ProviderName\n", 1)
			},
			wantBreaking: "removed or changed: tally: field CustomerQuery.Search string",
		},
		{
			name:         "inferred var type",
			base:         func(s string) string { return s + "\nvar Probe = 1\n" },
			edit:         func(s string) string { return s + "\nvar Probe = \"a\"\n" },
			wantBreaking: "removed or changed: tally: var Probe int",
		},
		{
			name:         "const value through an unexported const",
			base:         func(s string) string { return s + "\nconst probe = 1\n\nconst Probe = probe\n" },
			edit:         func(s string) string { return s + "\nconst probe = 2\n\nconst Probe = probe\n" },
			wantBreaking: "removed or changed: tally: const Probe untyped int = 1",
		},
		{
			name:         "new function",
			edit:         func(s string) string { return s + "\nfunc NewThing() int { return 0 }\n" },
			wantAdditive: "tally: func NewThing() int",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := packageAPI(t, apiSource{dir: "."})
			if c.base != nil {
				base = packageAPI(t, editedCopy(t, file, c.base))
			}
			got := packageAPI(t, editedCopy(t, file, c.edit))
			breaking, added := diffAPI(base, got)
			if c.wantBreaking != "" && !slices.Contains(breaking, c.wantBreaking) {
				t.Errorf("breaking = %q, want it to contain %q", breaking, c.wantBreaking)
			}
			if c.wantBreaking == "" && len(breaking) > 0 {
				t.Errorf("breaking = %q, want none", breaking)
			}
			if c.wantAdditive != "" && !slices.Equal(added, []string{c.wantAdditive}) {
				t.Errorf("added = %q, want [%q]", added, c.wantAdditive)
			}
		})
	}
}

// editedCopy copies the package's Go files into a temp directory, with edit
// applied to file.
func editedCopy(t *testing.T, file string, edit func(string) string) apiSource {
	t.Helper()
	tmp := t.TempDir()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		b, err := os.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if e.Name() == file {
			b = []byte(edit(string(b)))
		}
		if err := os.WriteFile(filepath.Join(tmp, e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return apiSource{dir: tmp, edited: true}
}

// diffAPI splits the difference between two snapshots into breaking lines
// (gone from want, or a new method on an interface want already has) and
// additive lines.
func diffAPI(want, got []string) (breaking, added []string) {
	have := map[string]bool{}
	for _, l := range got {
		have[l] = true
	}
	had := map[string]bool{}
	ifaces := map[string]bool{}
	for _, l := range want {
		had[l] = true
		if name, ok := ifaceDecl(l); ok {
			ifaces[name] = true
		}
	}
	for _, l := range want {
		if !have[l] {
			breaking = append(breaking, "removed or changed: "+l)
		}
	}
	for _, l := range got {
		if had[l] {
			continue
		}
		if _, rest, ok := strings.Cut(l, ": imethod "); ok && ifaces[rest[:strings.IndexAny(rest, ". ")]] {
			breaking = append(breaking, l)
			continue
		}
		added = append(added, l)
	}
	return breaking, added
}

func ifaceDecl(l string) (name string, ok bool) {
	_, rest, ok := strings.Cut(l, ": type ")
	if !ok || !strings.HasSuffix(rest, " interface") {
		return "", false
	}
	return rest[:strings.IndexAny(rest, "[ ")], true
}

// apiSource is where the package's files are read from; edited copies may
// not compile, so their type errors are ignored.
type apiSource struct {
	dir    string
	edited bool
}

var apiEnv = []string{"GOWORK=off", "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64"}

// exportData maps every package tally imports to its compiled export data,
// so type-checking resolves inferred var types, constant values, and
// embedded interfaces the way the compiler does.
var exportData = sync.OnceValues(func() (map[string]string, error) {
	cmd := exec.Command("go", "list", "-export", "-deps", "-f", "{{.ImportPath}}\t{{.Export}}", ".")
	cmd.Env = append(os.Environ(), apiEnv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -export: %v\n%s", err, stderr.String())
	}
	m := map[string]string{}
	for l := range strings.Lines(string(out)) {
		path, file, _ := strings.Cut(strings.TrimSpace(l), "\t")
		m[path] = file
	}
	return m, nil
})

// packageAPI type-checks the package and lists its exported API, one sorted
// line per declaration, field, and method. Files are selected as a
// CGO_ENABLED=0 linux/amd64 build would select them.
func packageAPI(t *testing.T, s apiSource) []string {
	t.Helper()
	exports, err := exportData()
	if err != nil {
		t.Fatal(err)
	}
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = "linux", "amd64", false
	ctx.BuildTags = nil
	bp, err := ctx.ImportDir(s.dir, 0)
	if err != nil {
		t.Fatalf("%s: %v", s.dir, err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range bp.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Join(s.dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	conf := types.Config{
		Importer: importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
			file, ok := exports[path]
			if !ok || file == "" {
				return nil, fmt.Errorf("no export data for %s", path)
			}
			return os.Open(file)
		}),
		Sizes: types.SizesFor("gc", "amd64"),
		Error: func(err error) {
			if !s.edited {
				t.Errorf("%s: %v", s.dir, err)
			}
		},
	}
	pkg, _ := conf.Check(tallyMod, fset, files, nil)
	if t.Failed() {
		t.FailNow()
	}
	w := apiWriter{pkg: pkg}
	var lines []string
	add := func(format string, args ...any) { lines = append(lines, "tally: "+fmt.Sprintf(format, args...)) }
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		switch o := scope.Lookup(name).(type) {
		case *types.Const:
			if o.Exported() {
				add("const %s %s = %s", name, w.typ(o.Type()), o.Val().ExactString())
			}
		case *types.Var:
			if o.Exported() {
				add("var %s %s", name, w.typ(o.Type()))
			}
		case *types.Func:
			if o.Exported() {
				sig := o.Type().(*types.Signature)
				add("func %s%s%s", name, w.typeParams(sig.TypeParams()), w.signature(sig))
			}
		case *types.TypeName:
			if !o.Exported() {
				continue
			}
			if a, ok := o.Type().(*types.Alias); ok {
				add("type %s%s = %s", name, w.typeParams(a.TypeParams()), w.typ(a.Rhs()))
				continue
			}
			named := o.Type().(*types.Named)
			tp := w.typeParams(named.TypeParams())
			switch u := named.Underlying().(type) {
			case *types.Interface:
				add("type %s%s interface", name, tp)
				for i := range u.NumEmbeddeds() {
					add("imethod %s embeds %s", name, w.typ(u.EmbeddedType(i)))
				}
				for m := range u.Methods() {
					add("imethod %s.%s%s", name, m.Name(), w.signature(m.Signature()))
				}
			case *types.Struct:
				add("type %s%s struct", name, tp)
				for i := range u.NumFields() {
					f := u.Field(i)
					switch {
					case f.Embedded():
						add("field %s embeds %s%s", name, w.typ(f.Type()), tag(u.Tag(i)))
					case f.Exported():
						add("field %s.%s %s%s", name, f.Name(), w.typ(f.Type()), tag(u.Tag(i)))
					}
				}
			default:
				add("type %s%s %s", name, tp, w.typ(u))
			}
			for m := range named.Methods() {
				if !m.Exported() {
					continue
				}
				sig := m.Signature()
				ptr := ""
				if _, ok := sig.Recv().Type().(*types.Pointer); ok {
					ptr = "*"
				}
				add("method (%s%s) %s%s", ptr, name, m.Name(), w.signature(sig))
			}
		}
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}

func tag(s string) string {
	if s == "" {
		return ""
	}
	return " `" + s + "`"
}

// apiWriter prints types relative to pkg, with parameter names dropped,
// since callers cannot depend on them.
type apiWriter struct{ pkg *types.Package }

func (w apiWriter) typ(t types.Type) string {
	switch t := t.(type) {
	case *types.Basic:
		return t.Name()
	case *types.Named:
		return w.object(t.Obj(), t.TypeArgs())
	case *types.Alias:
		return w.object(t.Obj(), t.TypeArgs())
	case *types.TypeParam:
		return t.Obj().Name()
	case *types.Pointer:
		return "*" + w.typ(t.Elem())
	case *types.Slice:
		return "[]" + w.typ(t.Elem())
	case *types.Array:
		return fmt.Sprintf("[%d]%s", t.Len(), w.typ(t.Elem()))
	case *types.Map:
		return "map[" + w.typ(t.Key()) + "]" + w.typ(t.Elem())
	case *types.Chan:
		switch t.Dir() {
		case types.SendOnly:
			return "chan<- " + w.typ(t.Elem())
		case types.RecvOnly:
			return "<-chan " + w.typ(t.Elem())
		}
		if c, ok := t.Elem().(*types.Chan); ok && c.Dir() == types.RecvOnly {
			return "chan (" + w.typ(c) + ")"
		}
		return "chan " + w.typ(t.Elem())
	case *types.Signature:
		return "func" + w.signature(t)
	case *types.Struct:
		var fs []string
		for i := range t.NumFields() {
			f := t.Field(i)
			s := w.typ(f.Type())
			if !f.Embedded() {
				s = f.Name() + " " + s
			}
			fs = append(fs, s+tag(t.Tag(i)))
		}
		return "struct{ " + strings.Join(fs, "; ") + " }"
	case *types.Interface:
		if t.IsImplicit() && t.NumEmbeddeds() == 1 {
			return w.typ(t.EmbeddedType(0))
		}
		var ms []string
		for i := range t.NumEmbeddeds() {
			if _, ok := t.EmbeddedType(i).Underlying().(*types.Interface); !ok {
				ms = append(ms, w.typ(t.EmbeddedType(i)))
			}
		}
		for m := range t.Methods() {
			ms = append(ms, m.Name()+w.signature(m.Signature()))
		}
		if len(ms) == 0 {
			return "interface{}"
		}
		return "interface{ " + strings.Join(ms, "; ") + " }"
	case *types.Union:
		var terms []string
		for i := range t.Len() {
			term := t.Term(i)
			s := w.typ(term.Type())
			if term.Tilde() {
				s = "~" + s
			}
			terms = append(terms, s)
		}
		return strings.Join(terms, " | ")
	}
	return types.TypeString(t, nil)
}

func (w apiWriter) object(obj *types.TypeName, args *types.TypeList) string {
	name := obj.Name()
	if p := obj.Pkg(); p != nil && p.Path() != w.pkg.Path() {
		name = p.Path() + "." + name
	}
	if args.Len() == 0 {
		return name
	}
	var as []string
	for a := range args.Types() {
		as = append(as, w.typ(a))
	}
	return name + "[" + strings.Join(as, ", ") + "]"
}

func (w apiWriter) signature(sig *types.Signature) string {
	var ps []string
	for i, p := range slices.Collect(sig.Params().Variables()) {
		if sig.Variadic() && i == sig.Params().Len()-1 {
			ps = append(ps, "..."+w.typ(p.Type().(*types.Slice).Elem()))
			continue
		}
		ps = append(ps, w.typ(p.Type()))
	}
	s := "(" + strings.Join(ps, ", ") + ")"
	var rs []string
	for r := range sig.Results().Variables() {
		rs = append(rs, w.typ(r.Type()))
	}
	switch len(rs) {
	case 0:
		return s
	case 1:
		return s + " " + rs[0]
	}
	return s + " (" + strings.Join(rs, ", ") + ")"
}

func (w apiWriter) typeParams(tps *types.TypeParamList) string {
	if tps.Len() == 0 {
		return ""
	}
	var ps []string
	for tp := range tps.TypeParams() {
		ps = append(ps, tp.Obj().Name()+" "+w.typ(tp.Constraint()))
	}
	return "[" + strings.Join(ps, ", ") + "]"
}
