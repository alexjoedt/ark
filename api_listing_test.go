package ark_test

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const apiListingDir = "testdata/api"

// apiSkipDirs are not part of the library: docs/versioning.md lists what the
// API promise covers.
var apiSkipDirs = []string{
	"internal", "cmd", "examples", "scripts", "testdata", "docs", "bin", "assets", "node_modules",
}

// TestAPIListing pins the exported API of every importable package, arkdocker
// included, against testdata/api. The listing is built for linux/amd64 on
// every host, so per-OS files never make it differ.
func TestAPIListing(t *testing.T) {
	got, err := apiListings(".")
	if err != nil {
		t.Fatal(err)
	}
	const regen = "ARK_UPDATE_GOLDEN=1 go test -run TestAPIListing ."
	if os.Getenv("ARK_UPDATE_GOLDEN") != "" {
		if err := os.RemoveAll(apiListingDir); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(apiListingDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, listing := range got {
			if err := os.WriteFile(filepath.Join(apiListingDir, name), []byte(listing), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	entries, err := os.ReadDir(apiListingDir)
	if err != nil {
		t.Fatalf("%v; regenerate with: %s", err, regen)
	}
	want := map[string]string{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(apiListingDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		want[e.Name()] = string(b)
	}
	for name := range mergeKeys(got, want) {
		g, w := strings.Split(got[name], "\n"), strings.Split(want[name], "\n")
		var diff []string
		for _, l := range w {
			if l != "" && !slices.Contains(g, l) {
				diff = append(diff, "- "+l)
			}
		}
		for _, l := range g {
			if l != "" && !slices.Contains(w, l) {
				diff = append(diff, "+ "+l)
			}
		}
		if len(diff) > 0 {
			t.Errorf("exported API of %s differs from %s:\n%s\nIf the change is meant, regenerate with: %s",
				name, apiListingDir, strings.Join(diff, "\n"), regen)
		}
	}
}

func mergeKeys(a, b map[string]string) map[string]struct{} {
	keys := map[string]struct{}{}
	for k := range a {
		keys[k] = struct{}{}
	}
	for k := range b {
		keys[k] = struct{}{}
	}
	return keys
}

// apiListings returns one listing per importable package under root, keyed
// by file name: ark.txt for the root package, the directory path with "-"
// for "/" otherwise.
func apiListings(root string) (map[string]string, error) {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = "linux", "amd64", false
	out := map[string]string{}
	err := filepath.WalkDir(root, func(dir string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		if dir != root && (strings.HasPrefix(d.Name(), ".") || slices.Contains(apiSkipDirs, d.Name())) {
			return filepath.SkipDir
		}
		pkg, err := ctx.ImportDir(dir, 0)
		if _, ok := errors.AsType[*build.NoGoError](err); ok {
			return nil
		}
		if err != nil {
			return fmt.Errorf("api listing: %s: %w", dir, err)
		}
		if pkg.Name == "main" {
			return nil
		}
		lines, err := apiLines(dir, pkg.GoFiles)
		if err != nil {
			return err
		}
		name := "ark"
		if dir != root {
			name = strings.ReplaceAll(filepath.ToSlash(dir), "/", "-")
		}
		out[name+".txt"] = strings.Join(lines, "\n") + "\n"
		return nil
	})
	return out, err
}

func apiLines(dir string, files []string) ([]string, error) {
	fset := token.NewFileSet()
	var lines []string
	add := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	str := func(n ast.Node) string {
		var b bytes.Buffer
		_ = printer.Fprint(&b, fset, n)
		return strings.Join(strings.Fields(b.String()), " ")
	}
	for _, name := range files {
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("api listing: %w", err)
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				recv := ""
				if d.Recv != nil {
					base := d.Recv.List[0].Type
					if s, ok := base.(*ast.StarExpr); ok {
						base = s.X
					}
					switch b := base.(type) {
					case *ast.IndexExpr:
						base = b.X
					case *ast.IndexListExpr:
						base = b.X
					}
					if id, ok := base.(*ast.Ident); !ok || !id.IsExported() {
						continue
					}
					recv = "(" + str(d.Recv.List[0].Type) + ") "
				}
				add("func %s%s%s", recv, d.Name.Name, strings.TrimPrefix(str(unnamed(d.Type)), "func"))
			case *ast.GenDecl:
				var typ, val ast.Expr
				for i, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							typeLines(add, str, s)
						}
					case *ast.ValueSpec:
						if d.Tok == token.CONST && (s.Type != nil || s.Values != nil) {
							typ, val = s.Type, nil
						}
						if d.Tok == token.VAR {
							typ, val = s.Type, nil
						}
						for j, id := range s.Names {
							if j < len(s.Values) {
								val = s.Values[j]
							}
							if !id.IsExported() {
								continue
							}
							l := d.Tok.String() + " " + id.Name
							if typ != nil {
								l += " " + str(typ)
							}
							if val != nil && (d.Tok == token.CONST || typ == nil) {
								l += " = " + str(val)
								if d.Tok == token.CONST && strings.Contains(str(val), "iota") {
									l += fmt.Sprintf(" (iota %d)", i)
								}
							}
							add("%s", l)
						}
					}
				}
			}
		}
	}
	slices.Sort(lines)
	return slices.Compact(lines), nil
}

func typeLines(add func(string, ...any), str func(ast.Node) string, s *ast.TypeSpec) {
	head := "type " + s.Name.Name
	if s.TypeParams != nil {
		params := str(&ast.FuncType{Params: s.TypeParams})
		head += "[" + strings.TrimSuffix(strings.TrimPrefix(params, "func("), ")") + "]"
	}
	if s.Assign.IsValid() {
		add("%s = %s", head, str(s.Type))
		return
	}
	switch t := s.Type.(type) {
	case *ast.StructType:
		add("%s struct", head)
		for _, f := range t.Fields.List {
			tag := ""
			if f.Tag != nil {
				tag = " " + f.Tag.Value
			}
			if len(f.Names) == 0 {
				add("%s struct, embedded %s%s", head, str(f.Type), tag)
			}
			for _, n := range f.Names {
				if n.IsExported() {
					add("%s struct, %s %s%s", head, n.Name, str(f.Type), tag)
				}
			}
		}
	case *ast.InterfaceType:
		add("%s interface", head)
		for _, m := range t.Methods.List {
			if len(m.Names) == 0 {
				add("%s interface, embedded %s", head, str(m.Type))
				continue
			}
			for _, n := range m.Names {
				if !n.IsExported() {
					add("%s interface, unexported methods", head)
					continue
				}
				ft, _ := m.Type.(*ast.FuncType)
				add("%s interface, %s%s", head, n.Name, strings.TrimPrefix(str(unnamed(ft)), "func"))
			}
		}
	case *ast.FuncType:
		add("%s %s", head, str(unnamed(t)))
	default:
		add("%s %s", head, str(s.Type))
	}
}

// unnamed returns ft with the parameter and result names dropped, since they
// are not part of the API.
func unnamed(ft *ast.FuncType) *ast.FuncType {
	strip := func(fl *ast.FieldList) *ast.FieldList {
		if fl == nil {
			return nil
		}
		out := &ast.FieldList{}
		for _, f := range fl.List {
			typ := f.Type
			if ft, ok := typ.(*ast.FuncType); ok {
				typ = unnamed(ft)
			}
			for range max(len(f.Names), 1) {
				out.List = append(out.List, &ast.Field{Type: typ})
			}
		}
		return out
	}
	return &ast.FuncType{TypeParams: ft.TypeParams, Params: strip(ft.Params), Results: strip(ft.Results)}
}
