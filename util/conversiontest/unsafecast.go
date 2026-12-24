/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package conversiontest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"k8s.io/apimachinery/pkg/runtime"
)

// conversionPkg is the import path of the package defining conversion.Scope.
const conversionPkg = "k8s.io/apimachinery/pkg/conversion"

// UnsafeCastInput contains configuration for CheckUnsafeStructCasts.
type UnsafeCastInput struct {
	// Scheme is the runtime scheme containing registered types.
	Scheme *runtime.Scheme
	// PackagePath is the full package import path (e.g., "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta1").
	PackagePath string
	// GeneratedFile is the absolute path to zz_generated.conversion.go.
	GeneratedFile string
	// ManualConversionDirs contains absolute paths to directories with hand-written Convert_* functions.
	ManualConversionDirs []string
	// ExtraTypes is a slice of zero values of types not reachable from Scheme kinds.
	ExtraTypes []any
}

// CheckUnsafeStructCasts verifies that unsafe whole-struct casts in generated conversions
// are layout-safe and don't bypass hand-written field converters.
func CheckUnsafeStructCasts(tb testing.TB, in UnsafeCastInput) {
	tb.Helper()
	// Build type registry from scheme
	reg := buildTypeRegistry(in.Scheme, in.ExtraTypes)

	// Parse generated file and extract imports
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, in.GeneratedFile, nil, 0)
	if err != nil {
		tb.Fatalf("failed to parse %s: %v", in.GeneratedFile, err)
	}

	imports := extractImports(f)
	local := in.PackagePath

	// Collect manual conversions from hand-written files
	manual, err := collectManualConversions(in.ManualConversionDirs, filepath.Dir(in.GeneratedFile), local)
	if err != nil {
		tb.Fatalf("failed to collect hand-written conversions: %v", err)
	}

	// Check each autoConvert_* function
	funcs, casts, unresolved := 0, 0, 0
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || !strings.HasPrefix(fd.Name.Name, "autoConvert_") {
			continue
		}
		funcs++

		// Field-by-field conversions are out of scope; only whole-struct casts are checked.
		if !hasWholeStructCast(fd) {
			continue
		}
		casts++

		// Extract in and out type keys
		inK, outK, ok := conversionTypeKeys(fd, local, imports)
		if !ok {
			unresolved++
			tb.Errorf("%s: cannot determine the in and out types of an unsafe whole-struct cast", fd.Name.Name)
			continue
		}

		in, ok1 := reg[inK]
		out, ok2 := reg[outK]
		if !ok1 || !ok2 {
			unresolved++
			tb.Logf("unresolved %s (%s -> %s)", fd.Name.Name, inK, outK)
			if !ok1 {
				tb.Errorf("type %s not in scheme or ExtraTypes; add a zero value to ExtraTypes", inK)
			}
			if !ok2 {
				tb.Errorf("type %s not in scheme or ExtraTypes; add a zero value to ExtraTypes", outK)
			}
			continue
		}

		// Check layout safety
		if !sameLayout(in, out, map[typePair]bool{}) {
			tb.Errorf("%s: unsafe whole-struct cast between layout-different types %s and %s; run make generate", fd.Name.Name, inK, outK)
		}

		// Check for bypassed manual conversions. The root pair is not looked up: a hand-written
		// converter for it is the caller of this autoConvert_* function, so it is not bypassed.
		if in.Kind() == reflect.Struct && out.Kind() == reflect.Struct && in.NumField() == out.NumField() {
			seen := map[typePair]bool{}
			for i := range in.NumField() {
				fi, fo := in.Field(i), out.Field(i)
				for _, m := range bypassedConversions(fi.Type, fo.Type, manual, seen) {
					tb.Errorf("%s: unsafe cast bypasses hand-written %s for field %s; run make generate", fd.Name.Name, m, fi.Name)
				}
			}
		}
	}

	if funcs == 0 {
		tb.Errorf("no autoConvert_* functions in %s; GeneratedFile must be conversion-gen output", in.GeneratedFile)
	}
	tb.Logf("whole-struct casts: %d, unresolved: %d", casts, unresolved)
}

// hasWholeStructCast reports whether fd contains unsafe.Pointer(in), which conversion-gen emits
// only for whole-struct casts. Field-level casts use in.Field or &in.Field.
func hasWholeStructCast(fd *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fd, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		fun, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || fun.Sel.Name != "Pointer" {
			return true
		}
		pkg, okPkg := fun.X.(*ast.Ident)
		arg, okArg := call.Args[0].(*ast.Ident)
		if okPkg && okArg && pkg.Name == "unsafe" && arg.Name == "in" {
			found = true
		}
		return !found
	})
	return found
}

// conversionTypeKeys returns the type keys of the first two parameters of a conversion function,
// whether or not the parameters are named. ok is false if either type cannot be resolved.
func conversionTypeKeys(fd *ast.FuncDecl, local string, imports map[string]string) (inK, outK string, ok bool) {
	params := paramExprs(fd)
	if len(params) < 2 {
		return "", "", false
	}
	inK, outK = typeKey(params[0], local, imports), typeKey(params[1], local, imports)
	return inK, outK, inK != "" && outK != ""
}

// paramExprs returns the type expression of each parameter of fd, with one entry per name, so that
// unnamed parameters are counted too.
func paramExprs(fd *ast.FuncDecl) []ast.Expr {
	var params []ast.Expr
	for _, p := range fd.Type.Params.List {
		for range max(1, len(p.Names)) {
			params = append(params, p.Type)
		}
	}
	return params
}

// isConversionFunc reports whether fd has the shape conversion-gen indexes: two pointer parameters,
// a conversion.Scope third parameter, and a single error result. The function name is not checked.
// conversion-gen ignores a converter with a misspelled name, but flagging it is useful, so it is kept.
func isConversionFunc(fd *ast.FuncDecl, imports map[string]string) bool {
	params := paramExprs(fd)
	if len(params) != 3 || !isPointer(params[0]) || !isPointer(params[1]) || !isScope(params[2], imports) {
		return false
	}
	results := fd.Type.Results
	if results == nil || results.NumFields() != 1 {
		return false
	}
	id, ok := results.List[0].Type.(*ast.Ident)
	return ok && id.Name == "error"
}

func isPointer(e ast.Expr) bool {
	_, ok := e.(*ast.StarExpr)
	return ok
}

// isScope reports whether e is conversion.Scope from k8s.io/apimachinery/pkg/conversion, under any
// import alias, or a bare Scope when the file dot-imports that package. A Scope declared in the
// package itself is not the conversion one.
func isScope(e ast.Expr, imports map[string]string) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "Scope" && imports["."] == conversionPkg
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		return ok && x.Sel.Name == "Scope" && imports[id.Name] == conversionPkg
	}
	return false
}

// bypassedConversions returns the hand-written conversions skipped when a value of type a is
// reinterpreted as type b. Like conversion-gen, it looks through pointers, slices, arrays, maps
// and nested structs. seen stops recursive types from looping.
func bypassedConversions(a, b reflect.Type, manual map[[2]string]string, seen map[typePair]bool) []string {
	p := typePair{a, b}
	if seen[p] {
		return nil
	}
	seen[p] = true
	if m, ok := manual[[2]string{reflectKey(a), reflectKey(b)}]; ok {
		return []string{m}
	}
	if a == b || a.Kind() != b.Kind() {
		return nil
	}
	var found []string
	switch a.Kind() {
	case reflect.Struct:
		for i := range min(a.NumField(), b.NumField()) {
			found = append(found, bypassedConversions(a.Field(i).Type, b.Field(i).Type, manual, seen)...)
		}
	case reflect.Map:
		found = append(found, bypassedConversions(a.Key(), b.Key(), manual, seen)...)
		found = append(found, bypassedConversions(a.Elem(), b.Elem(), manual, seen)...)
	case reflect.Pointer, reflect.Slice, reflect.Array:
		found = bypassedConversions(a.Elem(), b.Elem(), manual, seen)
	}
	return found
}

func reflectKey(t reflect.Type) string {
	return t.PkgPath() + "." + t.Name()
}

type typePair struct{ a, b reflect.Type }

func buildTypeRegistry(scheme *runtime.Scheme, extra []any) map[string]reflect.Type {
	reg := make(map[string]reflect.Type)
	seen := make(map[reflect.Type]bool)
	for _, typ := range scheme.AllKnownTypes() {
		walkTypes(typ, reg, seen)
	}
	for _, e := range extra {
		walkTypes(reflect.TypeOf(e), reg, seen)
	}
	return reg
}

// walkTypes registers t and the named types it refers to. seen holds the composite types already
// unwrapped, so that self-referencing types such as `type Chain []Chain` terminate. Each named type
// is registered when it is unwrapped, so registration does not depend on the order types are seen.
func walkTypes(t reflect.Type, reg map[string]reflect.Type, seen map[reflect.Type]bool) {
	//nolint:govet // False positive on reflect constants
	for (t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map) && !seen[t] {
		seen[t] = true
		register(t, reg)
		if t.Kind() == reflect.Map {
			walkTypes(t.Key(), reg, seen)
		}
		t = t.Elem()
	}
	// A named type that is already registered is not walked again, which also stops recursion
	// through struct fields.
	if !register(t, reg) || t.Kind() != reflect.Struct {
		return
	}
	for i := range t.NumField() {
		walkTypes(t.Field(i).Type, reg, seen)
	}
}

// register adds t to reg if t is named and not already there. It reports whether t is unnamed or
// was just added, that is, whether its contents still need walking.
func register(t reflect.Type, reg map[string]reflect.Type) bool {
	if t.Name() == "" || t.PkgPath() == "" {
		return true
	}
	k := t.PkgPath() + "." + t.Name()
	if _, ok := reg[k]; ok {
		return false
	}
	reg[k] = t
	return true
}

func extractImports(f *ast.File) map[string]string {
	imports := make(map[string]string)
	for _, im := range f.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		n := filepath.Base(p)
		if im.Name != nil {
			n = im.Name.Name
		}
		imports[n] = p
	}
	return imports
}

// typeKey returns the key reflectKey gives the type e, or "" if e cannot be resolved.
func typeKey(e ast.Expr, local string, imports map[string]string) string {
	if s, ok := e.(*ast.StarExpr); ok {
		e = s.X
	}
	switch x := e.(type) {
	case *ast.Ident:
		// Predeclared types have no package path. reflect names byte and rune as uint8 and int32.
		if obj, ok := types.Universe.Lookup(x.Name).(*types.TypeName); ok {
			name := obj.Name()
			switch name {
			case "byte":
				name = "uint8"
			case "rune":
				name = "int32"
			}
			return "." + name
		}
		return local + "." + x.Name
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok && imports[id.Name] != "" {
			return imports[id.Name] + "." + x.Sel.Name
		}
	}
	return ""
}

func sameLayout(a, b reflect.Type, seen map[typePair]bool) bool {
	if a == b {
		return true
	}
	p := typePair{a, b}
	if seen[p] {
		return true
	}
	seen[p] = true
	if a.Kind() != b.Kind() || a.Size() != b.Size() {
		return false
	}
	switch a.Kind() {
	case reflect.Struct:
		if a.NumField() != b.NumField() {
			return false
		}
		for i := range a.NumField() {
			fa, fb := a.Field(i), b.Field(i)
			if fa.Name != fb.Name || fa.Offset != fb.Offset || !sameLayout(fa.Type, fb.Type, seen) {
				return false
			}
		}
	case reflect.Ptr, reflect.Slice: //nolint:govet // False positive on reflect constants
		return sameLayout(a.Elem(), b.Elem(), seen)
	case reflect.Array:
		return a.Len() == b.Len() && sameLayout(a.Elem(), b.Elem(), seen)
	case reflect.Map:
		return sameLayout(a.Key(), b.Key(), seen) && sameLayout(a.Elem(), b.Elem(), seen)
	case reflect.Interface, reflect.Func, reflect.Chan:
		return false
	}
	return true
}

// collectManualConversions maps {in, out} type keys to the hand-written Convert_* function for that
// pair. localDir is the directory of package localPath; the import path of each entry in dirs is
// derived from its position relative to localDir.
func collectManualConversions(dirs []string, localDir, localPath string) (map[[2]string]string, error) {
	manual := make(map[[2]string]string)
	fset := token.NewFileSet()

	for _, dir := range dirs {
		rel, err := filepath.Rel(localDir, dir)
		if err != nil {
			return nil, err
		}
		pkgPath := path.Join(localPath, filepath.ToSlash(rel))

		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			fn := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(fn, ".go") ||
				strings.HasPrefix(fn, "zz_generated") || strings.HasSuffix(fn, "_test.go") {
				continue
			}

			mf, err := parser.ParseFile(fset, filepath.Join(dir, fn), nil, parser.ParseComments)
			if err != nil {
				return nil, err
			}
			mi := extractImports(mf)

			for _, d := range mf.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Recv != nil || !strings.HasPrefix(fd.Name.Name, "Convert_") {
					continue
				}
				// Only functions conversion-gen would honour are indexed, and copy-only ones are
				// allowed to be bypassed by a memory copy.
				if !isConversionFunc(fd, mi) || isCopyOnly(fd) {
					continue
				}

				inK, outK, ok := conversionTypeKeys(fd, pkgPath, mi)
				if !ok {
					return nil, fmt.Errorf("%s: cannot determine the in and out types of %s", fset.Position(fd.Pos()), fd.Name.Name)
				}
				manual[[2]string{inK, outK}] = fd.Name.Name
			}
		}
	}

	return manual, nil
}

// isCopyOnly reports whether conversion-gen treats fd as copy-only: its doc comment must have
// exactly one +k8s:conversion-fn tag, and that tag's value must be copy-only.
func isCopyOnly(fd *ast.FuncDecl) bool {
	if fd.Doc == nil {
		return false
	}
	var values []string
	for _, line := range strings.Split(fd.Doc.Text(), "\n") {
		if value, ok := conversionFnValue(line); ok {
			values = append(values, value)
		}
	}
	return len(values) == 1 && values[0] == "copy-only"
}

// conversionFnValue reports whether line is a +k8s:conversion-fn tag and returns its value, read as
// gengo reads tags. The tag name ends at the first character that cannot be in a name, so
// +k8s:conversion-fn-x is a different tag. Arguments in parentheses are skipped, and the value is
// the text after '=', or "" if there is no '='. Text after the value is kept, as in gengo.
func conversionFnValue(line string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), "+")
	if !ok {
		return "", false
	}
	end := strings.IndexFunc(rest, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '.' && r != '-' && r != ':'
	})
	if end == -1 {
		end = len(rest)
	}
	if rest[:end] != "k8s:conversion-fn" {
		return "", false
	}
	rest = rest[end:]
	if strings.HasPrefix(rest, "(") {
		_, rest, _ = strings.Cut(rest, ")")
	}
	value, ok := strings.CutPrefix(rest, "=")
	if !ok {
		return "", true
	}
	// Only trailing space is trimmed: gengo keeps leading space, so "= copy-only" is not copy-only.
	return strings.TrimRightFunc(value, unicode.IsSpace), true
}
