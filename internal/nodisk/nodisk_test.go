package nodisk

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// forbidden lists, per imported package, the functions that create or write
// files or directories. Reading (os.Open, os.ReadFile, os.Stat, ...) is fine:
// application source, static assets, TLS files and configuration live on disk.
var forbidden = map[string]map[string]bool{
	"os": set("Create", "CreateTemp", "MkdirTemp", "Mkdir", "MkdirAll", "WriteFile",
		"OpenFile", "Rename", "Truncate", "Symlink", "Link"),
	"io/ioutil":             set("WriteFile", "TempFile", "TempDir"),
	"syscall":               set("Open", "Creat", "Mkdir", "Rename", "Link", "Symlink", "Truncate"),
	"golang.org/x/sys/unix": set("Open", "Openat", "Creat", "Mkdir", "Mkdirat", "Rename", "Renameat", "Link", "Symlink", "Truncate"),
}

// anyReceiver lists method names that are forbidden whatever they are called
// on: net/http and mime/multipart parse forms into temporary files.
var anyReceiver = set("ParseMultipartForm", "ReadForm", "FormFile")

// allowed is the allowlist: "relative/path.go: pkg.Name" -> the reason. It is
// empty on purpose. Adding an entry means deciding that something may write to
// local disk, which the storage design rules out; do it only with a written
// reason, in the same change that updates docs/STORAGE_DESIGN.md.
var allowed = map[string]string{}

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

type finding struct {
	pos  token.Position
	what string // "os.Create", "ParseMultipartForm", ...
}

// scanSource parses one Go source file and returns every use of a forbidden
// function. It works on the syntax tree, so a renamed import (o "os"), a function
// value (g := os.Rename) and a call spread over several lines are all found, and
// a mention inside a comment or a string is not.
func scanSource(filename string, src any) ([]finding, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	local := map[string]string{} // name used in this file -> import path
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := path.Base(p)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		local[name] = p
	}

	var out []finding
	exempt := map[*ast.SelectorExpr]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			// os.OpenFile(name, os.O_RDONLY, ...) only reads. Parents are visited
			// before children, so this is known when the selector is reached.
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && isPkgSel(sel, local, "os", "OpenFile") &&
				len(n.Args) >= 2 && isPkgSel(n.Args[1], local, "os", "O_RDONLY") {
				exempt[sel] = true
			}
		case *ast.SelectorExpr:
			if exempt[n] {
				return true
			}
			if x, ok := n.X.(*ast.Ident); ok {
				if names := forbidden[local[x.Name]]; names[n.Sel.Name] {
					out = append(out, finding{fset.Position(n.Pos()), x.Name + "." + n.Sel.Name + " (" + local[x.Name] + ")"})
					return true
				}
			}
			if anyReceiver[n.Sel.Name] {
				out = append(out, finding{fset.Position(n.Pos()), n.Sel.Name})
			}
		}
		return true
	})
	return out, nil
}

// isPkgSel reports whether e is pkg.name, where pkg is a local name for the
// import path pkgPath.
func isPkgSel(e ast.Expr, local map[string]string, pkgPath, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && local[x.Name] == pkgPath
}

// TestRuntimeNeverWritesToDisk scans the non-test sources of the server.
func TestRuntimeNeverWritesToDisk(t *testing.T) {
	root := filepath.Join("..", "..")
	var violations []string
	scanned := 0
	used := map[string]bool{}

	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			scanned++
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			found, err := scanSource(p, nil)
			if err != nil {
				return fmt.Errorf("%s: %w", rel, err)
			}
			for _, f := range found {
				key := rel + ": " + f.what
				if _, ok := allowed[key]; ok {
					used[key] = true
					continue
				}
				violations = append(violations, fmt.Sprintf("%s:%d: %s", rel, f.pos.Line, f.what))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	// A test that scans nothing proves nothing.
	if scanned < 20 {
		t.Fatalf("scanned only %d source files; is the test running from internal/nodisk?", scanned)
	}
	for key, why := range allowed {
		if why == "" {
			t.Errorf("allowlist entry %q has no reason", key)
		}
		if !used[key] {
			t.Errorf("allowlist entry %q matches nothing; remove it", key)
		}
	}
	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("the runtime must not write to local disk (docs/STORAGE_DESIGN.md); found:\n  %s",
			strings.Join(violations, "\n  "))
	}
}

// TestScannerFindsWhatItShould keeps the scan honest: it must flag every way of
// writing a file or spilling a form to disk, and nothing that only reads.
func TestScannerFindsWhatItShould(t *testing.T) {
	const bad = `package x

import (
	"io/ioutil"
	"mime/multipart"
	"net/http"
	o "os"
	"syscall"
	"golang.org/x/sys/unix"
)

func f(r *http.Request, mr *multipart.Reader) {
	o.Create("a")
	o.WriteFile("a", nil, 0600)
	o.CreateTemp("", "x")
	o.MkdirTemp("", "x")
	o.MkdirAll("d", 0700)
	o.OpenFile("a", o.O_WRONLY, 0)
	o.OpenFile("a", o.O_RDWR|o.O_CREATE, 0600)
	ioutil.TempFile("", "x")
	ioutil.WriteFile("a", nil, 0600)
	syscall.Creat("a", 0600)
	unix.Openat(0, "a", 0, 0)
	r.ParseMultipartForm(1)
	mr.ReadForm(1)
	r.FormFile("f")
	g := o.Rename
	_ = g
}
`
	found, err := scanSource("bad.go", bad)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 15 {
		var lines []string
		for _, f := range found {
			lines = append(lines, fmt.Sprintf("line %d: %s", f.pos.Line, f.what))
		}
		t.Fatalf("found %d, want 15:\n  %s", len(found), strings.Join(lines, "\n  "))
	}

	const clean = `package x

import (
	"os"
	"io/ioutil"
)

// os.Create is only mentioned in this comment, and "os.WriteFile" in a string.
func f() {
	_, _ = os.Open("a")
	_, _ = os.ReadFile("a")
	_, _ = os.Stat("a")
	_, _ = os.OpenFile("a", os.O_RDONLY, 0)
	_, _ = ioutil.ReadFile("a")
	_ = os.Getenv("HOME")
	s := "os.WriteFile"
	_ = s
	os := struct{ Create func() }{}
	_ = os
}
`
	if found, err := scanSource("clean.go", clean); err != nil || len(found) != 0 {
		t.Fatalf("clean source flagged: %v %v", found, err)
	}
}
