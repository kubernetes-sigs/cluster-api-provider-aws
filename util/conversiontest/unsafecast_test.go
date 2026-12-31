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
	"go/parser"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/cluster-api-provider-aws/v2/util/conversiontest/testdata"
)

const testDataPkg = "sigs.k8s.io/cluster-api-provider-aws/v2/util/conversiontest/testdata"

// testSpy records Errorf and Fatalf calls for verification.
type testSpy struct {
	testing.TB
	errors []string
}

func (s *testSpy) Errorf(format string, args ...any) {
	s.errors = append(s.errors, fmt.Sprintf(format, args...))
}

// Fatalf ends the calling goroutine, as testing.T does, so it must run under checkErrors.
func (s *testSpy) Fatalf(format string, args ...any) {
	s.Errorf(format, args...)
	goruntime.Goexit()
}

func (s *testSpy) Helper() {}

// checkErrors returns the errors reported by CheckUnsafeStructCasts for in.
func checkErrors(t *testing.T, in UnsafeCastInput) []string {
	t.Helper()
	spy := &testSpy{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		CheckUnsafeStructCasts(spy, in)
	}()
	<-done
	return spy.errors
}

func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// generatedCast returns a generated file with one whole-struct cast function with the given parameters.
func generatedCast(params string) string {
	return "package testdata\n\nfunc autoConvert_Spoke_To_Hub(" + params + ") error {\n" +
		"\t*out = *(*Hub)(unsafe.Pointer(in))\n\treturn nil\n}\n"
}

func expectError(t *testing.T, errs []string, want string) {
	t.Helper()
	for _, e := range errs {
		if strings.Contains(e, want) {
			return
		}
	}
	t.Errorf("expected an error containing %q, got %v", want, errs)
}

func TestCheckUnsafeStructCasts(t *testing.T) {
	scheme := runtime.NewScheme()

	// Get absolute path to testdata
	root, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("failed to get absolute path: %v", err)
	}
	testDataDir := filepath.Join(root, "testdata")
	generatedIdenticalFile := filepath.Join(testDataDir, "fake_generated_identical.go")
	generatedDifferentFile := filepath.Join(testDataDir, "fake_generated_different.go")
	generatedBypassFile := filepath.Join(testDataDir, "fake_generated_bypass.go")

	t.Run("layout identical types pass", func(t *testing.T) {
		t.Run("identical layout — no errors", func(t *testing.T) {
			// This test verifies that types with identical layout pass the check
			input := UnsafeCastInput{
				Scheme:        scheme,
				PackagePath:   "sigs.k8s.io/cluster-api-provider-aws/v2/util/conversiontest/testdata",
				GeneratedFile: generatedIdenticalFile,
				ExtraTypes: []any{
					testdata.LayoutIdentical{},
					testdata.Hub{},
				},
			}
			spy := &testSpy{TB: t}
			CheckUnsafeStructCasts(spy, input)
			if len(spy.errors) != 0 {
				t.Errorf("expected no errors for identical layout types, got %d errors: %v", len(spy.errors), spy.errors)
			}
		})

		t.Run("different layout — errors reported", func(t *testing.T) {
			// This test verifies that types with different layout are detected
			input := UnsafeCastInput{
				Scheme:        scheme,
				PackagePath:   "sigs.k8s.io/cluster-api-provider-aws/v2/util/conversiontest/testdata",
				GeneratedFile: generatedDifferentFile,
				ExtraTypes: []any{
					testdata.LayoutDifferent{},
					testdata.Hub{},
				},
			}
			spy := &testSpy{TB: t}
			CheckUnsafeStructCasts(spy, input)
			if len(spy.errors) == 0 {
				t.Error("expected error for layout-different type")
			}
		})
	})

	t.Run("bypass detection", func(t *testing.T) {
		// This test verifies that unsafe casts that bypass hand-written field converters
		// are detected. The testdata has hand-written Convert_InnerType_To_HubInner,
		// and autoConvert_SpokeWithBypass_To_HubWithBypass does an unsafe cast that
		// would skip this conversion.
		spy := &testSpy{TB: t}
		input := UnsafeCastInput{
			Scheme:        scheme,
			PackagePath:   "sigs.k8s.io/cluster-api-provider-aws/v2/util/conversiontest/testdata",
			GeneratedFile: generatedBypassFile,
			ManualConversionDirs: []string{
				testDataDir,
			},
			ExtraTypes: []any{
				testdata.SpokeWithBypass{},
				testdata.HubWithBypass{},
				testdata.InnerType{},
				testdata.HubInner{},
			},
		}
		// Should error because unsafe cast bypasses the manual Convert_InnerType_To_HubInner
		CheckUnsafeStructCasts(spy, input)
		if len(spy.errors) == 0 {
			t.Error("expected error for unsafe cast that bypasses manual conversion, got none")
		}
	})
}

func TestWalkTypes(t *testing.T) {
	scheme := runtime.NewScheme()
	reg := buildTypeRegistry(scheme, []any{
		testdata.LayoutIdentical{},
		testdata.Hub{},
	})

	// Verify that types are registered
	if reg["sigs.k8s.io/cluster-api-provider-aws/v2/util/conversiontest/testdata.LayoutIdentical"] == nil {
		t.Error("expected LayoutIdentical to be registered")
	}
	if reg["sigs.k8s.io/cluster-api-provider-aws/v2/util/conversiontest/testdata.Hub"] == nil {
		t.Error("expected Hub to be registered")
	}
}

func TestSameLayout(t *testing.T) {
	type A struct {
		Field int
	}
	type B struct {
		Field int
	}

	aType := reflect.TypeOf(A{})
	bType := reflect.TypeOf(B{})

	if !sameLayout(aType, bType, make(map[typePair]bool)) {
		t.Error("expected same layout for identical struct types")
	}
}

func TestSameLayoutDifferent(t *testing.T) {
	type A struct {
		Field int
	}
	type B struct {
		Field int
		Extra string
	}

	aType := reflect.TypeOf(A{})
	bType := reflect.TypeOf(B{})

	if sameLayout(aType, bType, make(map[typePair]bool)) {
		t.Error("expected different layout for structs with different fields")
	}
}

func TestCheckUnsafeStructCastsUnreadableInput(t *testing.T) {
	testDataDir, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	extra := []any{
		testdata.LayoutDifferent{}, testdata.Hub{},
		testdata.SpokeWithBypass{}, testdata.HubWithBypass{},
	}
	const innerCast = "in *SpokeWithBypass, out *HubWithBypass, s conversion.Scope"

	tests := []struct {
		name      string
		generated string
		manual    string // content of a hand-written file; none if empty
		dirs      []string
		want      string
	}{
		{
			name:      "unnamed params are still checked",
			generated: generatedCast("*LayoutDifferent, *Hub, conversion.Scope"),
			want:      "layout-different types",
		},
		{
			name:      "unresolvable cast type",
			generated: generatedCast("in *[]LayoutDifferent, out *Hub, s conversion.Scope"),
			want:      "cannot determine the in and out types",
		},
		{
			name:      "generated file without autoConvert functions",
			generated: "package testdata\n",
			want:      "no autoConvert_* functions",
		},
		{
			name:      "generated file with a syntax error",
			generated: "package testdata\n\nfunc {\n",
			want:      "failed to parse",
		},
		{
			name:      "missing manual conversion directory",
			generated: generatedCast(innerCast),
			dirs:      []string{filepath.Join(testDataDir, "does-not-exist")},
			want:      "failed to collect hand-written conversions",
		},
		{
			name:      "manual conversion file with a syntax error",
			generated: generatedCast(innerCast),
			manual:    "package testdata\n\nfunc {\n",
			want:      "failed to collect hand-written conversions",
		},
		{
			name:      "manual conversion with unnamed params",
			generated: generatedCast(innerCast),
			manual:    "package testdata\n\nimport \"k8s.io/apimachinery/pkg/conversion\"\n\nfunc Convert_InnerType_To_HubInner(*InnerType, *HubInner, conversion.Scope) error { return nil }\n",
			want:      "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:      "manual conversion with an unresolvable import",
			generated: generatedCast(innerCast),
			manual:    "package testdata\n\nimport \"k8s.io/apimachinery/pkg/conversion\"\n\nfunc Convert_InnerType_To_HubInner(in *InnerType, out *hub.HubInner, s conversion.Scope) error { return nil }\n",
			want:      "cannot determine the in and out types",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			dirs := tt.dirs
			if tt.manual != "" {
				writeFile(t, filepath.Join(dir, "conversion.go"), tt.manual)
				dirs = append(dirs, dir)
			}
			expectError(t, checkErrors(t, UnsafeCastInput{
				Scheme:               runtime.NewScheme(),
				PackagePath:          testDataPkg,
				GeneratedFile:        writeFile(t, filepath.Join(dir, "zz_generated.conversion.go"), tt.generated),
				ManualConversionDirs: dirs,
				ExtraTypes:           extra,
			}), tt.want)
		})
	}
}

func TestCheckUnsafeStructCastsIgnoresPlainAssignment(t *testing.T) {
	generated := "package testdata\n\nfunc autoConvert_Spoke_To_Hub(in *LayoutDifferent, out *Hub, s conversion.Scope) error {\n" +
		"\t*out = Hub{Field: in.Field}\n\treturn nil\n}\n"
	if errs := checkErrors(t, UnsafeCastInput{
		Scheme:        runtime.NewScheme(),
		PackagePath:   testDataPkg,
		GeneratedFile: writeFile(t, filepath.Join(t.TempDir(), "zz_generated.conversion.go"), generated),
		ExtraTypes:    []any{testdata.LayoutDifferent{}, testdata.Hub{}},
	}); len(errs) != 0 {
		t.Errorf("expected no errors for an assignment without unsafe.Pointer, got %v", errs)
	}
}

func TestCheckUnsafeStructCastsIndirectBypass(t *testing.T) {
	const want = "bypasses hand-written Convert_InnerType_To_HubInner"
	tests := []struct {
		spoke, hub any
		want       string // no errors expected if empty
	}{
		{testdata.SpokeWithBypass{}, testdata.HubWithBypass{}, want},
		{testdata.SpokePointer{}, testdata.HubPointer{}, want},
		{testdata.SpokeSlice{}, testdata.HubSlice{}, want},
		{testdata.SpokeArray{}, testdata.HubArray{}, want},
		{testdata.SpokeMap{}, testdata.HubMap{}, want},
		{testdata.SpokeMapKey{}, testdata.HubMapKey{}, want},
		{testdata.SpokeNested{}, testdata.HubNested{}, want},
		{testdata.SpokeCyclic{}, testdata.HubCyclic{}, want},
		{testdata.SpokeCopyOnly{}, testdata.HubWithCopyOnly{}, ""},
		// Only the InnerType to HubInner direction is hand-written.
		{testdata.HubPointer{}, testdata.SpokePointer{}, ""},
	}
	const manual = `package testdata

import "k8s.io/apimachinery/pkg/conversion"

func Convert_InnerType_To_HubInner(in *InnerType, out *HubInner, s conversion.Scope) error { return nil }

// +k8s:conversion-fn=copy-only
func Convert_CopyOnlyType_To_HubCopyOnly(in *CopyOnlyType, out *HubCopyOnly, s conversion.Scope) error { return nil }
`
	for _, tt := range tests {
		in, out := reflect.TypeOf(tt.spoke).Name(), reflect.TypeOf(tt.hub).Name()
		t.Run(in+" to "+out, func(t *testing.T) {
			// The generated file is in another package than the hand-written converters, as for
			// exp/api/v1beta1 and api/v1beta1.
			tmp := t.TempDir()
			writeFile(t, filepath.Join(tmp, "testdata", "conversion.go"), manual)
			generated := "package other\n\nimport \"" + testDataPkg + "\"\n\n" +
				"func autoConvert_" + in + "_To_" + out + "(in *testdata." + in + ", out *testdata." + out + ", s conversion.Scope) error {\n" +
				"\t*out = *(*testdata." + out + ")(unsafe.Pointer(in))\n\treturn nil\n}\n"

			errs := checkErrors(t, UnsafeCastInput{
				Scheme:               runtime.NewScheme(),
				PackagePath:          testDataPkg[:strings.LastIndex(testDataPkg, "/")] + "/other",
				GeneratedFile:        writeFile(t, filepath.Join(tmp, "other", "zz_generated.conversion.go"), generated),
				ManualConversionDirs: []string{filepath.Join(tmp, "testdata")},
				ExtraTypes:           []any{tt.spoke, tt.hub},
			})
			if tt.want != "" {
				expectError(t, errs, tt.want)
			} else if len(errs) != 0 {
				t.Errorf("expected no errors, got %v", errs)
			}
		})
	}
}

// checkManual runs CheckUnsafeStructCasts on generated, with manual as the only hand-written file,
// and returns the errors reported.
func checkManual(t *testing.T, generated, manual string, extra []any) []string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "conversion.go"), manual)
	return checkErrors(t, UnsafeCastInput{
		Scheme:               runtime.NewScheme(),
		PackagePath:          testDataPkg,
		GeneratedFile:        writeFile(t, filepath.Join(dir, "zz_generated.conversion.go"), generated),
		ManualConversionDirs: []string{dir},
		ExtraTypes:           extra,
	})
}

// TestBuildTypeRegistrySelfReferencing fails by timeout, rather than hanging, if walkTypes does not
// terminate on a type that refers to itself through an unnamed composite type.
func TestBuildTypeRegistrySelfReferencing(t *testing.T) {
	done := make(chan map[string]reflect.Type, 1)
	go func() {
		done <- buildTypeRegistry(runtime.NewScheme(), []any{
			testdata.Chain{}, testdata.ChainMap{}, testdata.ChainPtr(nil),
			testdata.SpokeCyclic{},
		})
	}()
	select {
	case reg := <-done:
		// Ordinary recursive structs are still registered and their field types resolved.
		for _, name := range []string{"Chain", "ChainMap", "ChainPtr", "SpokeCyclic", "InnerType"} {
			if reg[testDataPkg+"."+name] == nil {
				t.Errorf("expected %s to be registered", name)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("buildTypeRegistry did not return for self-referencing types")
	}
}

// TestBuildTypeRegistryNamedCollection checks that a named collection is registered on its first
// encounter, not only when it is met a second time.
func TestBuildTypeRegistryNamedCollection(t *testing.T) {
	reg := buildTypeRegistry(runtime.NewScheme(), []any{testdata.Names{}})
	if reg[testDataPkg+".Names"] == nil {
		t.Error("expected Names to be registered on its first encounter")
	}
}

func TestTypeKey(t *testing.T) {
	tests := []struct {
		expr string
		typ  reflect.Type // the type expr names if predeclared; typeKey must agree with reflectKey on it
		want string       // "" if unresolvable
	}{
		{expr: "string", typ: reflect.TypeOf(""), want: ".string"},
		{expr: "*string", typ: reflect.TypeOf(""), want: ".string"},
		{expr: "byte", typ: reflect.TypeOf(byte(0)), want: ".uint8"},
		{expr: "rune", typ: reflect.TypeOf(rune(0)), want: ".int32"},
		{expr: "error", typ: reflect.TypeOf((*error)(nil)).Elem(), want: ".error"},
		{expr: "HubName", want: testDataPkg + ".HubName"},
		{expr: "[]int", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			e, err := parser.ParseExpr(tt.expr)
			if err != nil {
				t.Fatal(err)
			}
			got := typeKey(e, testDataPkg, map[string]string{})
			if got != tt.want {
				t.Errorf("typeKey(%s) = %q, want %q", tt.expr, got, tt.want)
			}
			if tt.typ != nil {
				if rk := reflectKey(tt.typ); got != rk {
					t.Errorf("typeKey(%s) = %q, but reflectKey of the type is %q", tt.expr, got, rk)
				}
			}
		})
	}
}

func TestCheckUnsafeStructCastsPredeclaredBypass(t *testing.T) {
	// A hand-written converter from a predeclared type to a package type must match the field
	// conversion the unsafe cast skips.
	manual := "package testdata\n\nimport \"k8s.io/apimachinery/pkg/conversion\"\n\n" +
		"func Convert_string_To_HubName(in *string, out *HubName, s conversion.Scope) error { return nil }\n"
	errs := checkManual(t, generatedCast("in *SpokeNamed, out *HubNamed, s conversion.Scope"), manual,
		[]any{testdata.SpokeNamed{}, testdata.HubNamed{}})
	expectError(t, errs, "bypasses hand-written Convert_string_To_HubName")
}

// TestCheckUnsafeStructCastsManualSignatures checks which hand-written functions are indexed.
// Only functions with conversion-gen's signature are, and their names are not checked.
func TestCheckUnsafeStructCastsManualSignatures(t *testing.T) {
	const imp = "import (\n\tconv \"k8s.io/apimachinery/pkg/conversion\"\n\t\"example.com/other\"\n)\n\n"
	const plain = "import \"k8s.io/apimachinery/pkg/conversion\"\n\n"
	tests := []struct {
		name   string
		manual string
		want   string // expected error substring; no errors if empty
	}{
		{
			name:   "conversion.Scope under an import alias is indexed",
			manual: "package testdata\n\n" + imp + "func Convert_InnerType_To_HubInner(in *InnerType, out *HubInner, s conv.Scope) error { return nil }\n",
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:   "misspelled name is indexed",
			manual: "package testdata\n\n" + plain + "func Convert_InnerTyp_To_HubInner(in *InnerType, out *HubInner, s conversion.Scope) error { return nil }\n",
			want:   "bypasses hand-written Convert_InnerTyp_To_HubInner",
		},
		{
			name:   "third parameter not conversion.Scope is skipped",
			manual: "package testdata\n\nfunc Convert_InnerType_To_HubInner(in *InnerType, out *HubInner, s interface{}) error { return nil }\n",
		},
		{
			name:   "third parameter from another package is skipped",
			manual: "package testdata\n\n" + imp + "func Convert_InnerType_To_HubInner(in *InnerType, out *HubInner, s other.Scope) error { return nil }\n",
		},
		{
			name:   "non-pointer input is skipped",
			manual: "package testdata\n\n" + plain + "func Convert_InnerType_To_HubInner(in InnerType, out *HubInner, s conversion.Scope) error { return nil }\n",
		},
		{
			name:   "result other than error is skipped",
			manual: "package testdata\n\n" + plain + "func Convert_InnerType_To_HubInner(in *InnerType, out *HubInner, s conversion.Scope) bool { return false }\n",
		},
		{
			name:   "bare Scope under a dot import is indexed",
			manual: "package testdata\n\nimport . \"k8s.io/apimachinery/pkg/conversion\"\n\nfunc Convert_InnerType_To_HubInner(in *InnerType, out *HubInner, s Scope) error { return nil }\n",
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:   "package-local Scope without the dot import is skipped",
			manual: "package testdata\n\n" + plain + "type Scope interface{}\n\nfunc Convert_InnerType_To_HubInner(in *InnerType, out *HubInner, s Scope) error { return nil }\n",
		},
		{
			name:   "conversion type other than Scope is skipped",
			manual: "package testdata\n\n" + plain + "func Convert_InnerType_To_HubInner(in *InnerType, out *HubInner, s conversion.Object) error { return nil }\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := checkManual(t, generatedCast("in *SpokeWithBypass, out *HubWithBypass, s conversion.Scope"), tt.manual,
				[]any{testdata.SpokeWithBypass{}, testdata.HubWithBypass{}})
			if tt.want != "" {
				expectError(t, errs, tt.want)
			} else if len(errs) != 0 {
				t.Errorf("expected no errors, got %v", errs)
			}
		})
	}
}

// TestCheckUnsafeStructCastsCopyOnlyDirective checks that only a standalone, sole
// +k8s:conversion-fn=copy-only directive exempts a converter, as in conversion-gen.
func TestCheckUnsafeStructCastsCopyOnlyDirective(t *testing.T) {
	const decl = "func Convert_InnerType_To_HubInner(in *InnerType, out *HubInner, s conversion.Scope) error { return nil }\n"
	const header = "package testdata\n\nimport \"k8s.io/apimachinery/pkg/conversion\"\n\n"
	tests := []struct {
		name   string
		manual string
		want   string // expected error substring; no errors if empty
	}{
		{
			name:   "standalone directive exempts",
			manual: header + "// +k8s:conversion-fn=copy-only\n" + decl,
		},
		{
			name:   "prose mentioning the directive does not exempt",
			manual: header + "// Not +k8s:conversion-fn=copy-only, so the bypass is still checked.\n" + decl,
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:   "other value does not exempt",
			manual: header + "// +k8s:conversion-fn=drop\n" + decl,
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:   "value with trailing text does not exempt",
			manual: header + "// +k8s:conversion-fn=copy-only and more\n" + decl,
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:   "several directives do not exempt",
			manual: header + "// +k8s:conversion-fn=copy-only\n// +k8s:conversion-fn=copy-only\n" + decl,
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:   "block comment directive exempts",
			manual: header + "/* +k8s:conversion-fn=copy-only */\n" + decl,
		},
		{
			name:   "directive without a value counts as a value",
			manual: header + "// +k8s:conversion-fn\n// +k8s:conversion-fn=copy-only\n" + decl,
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:   "directive with arguments exempts as in gengo",
			manual: header + "// +k8s:conversion-fn(x)=copy-only\n" + decl,
		},
		{
			name:   "directive with arguments counts as a value",
			manual: header + "// +k8s:conversion-fn(x)=copy-only\n// +k8s:conversion-fn=copy-only\n" + decl,
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:   "longer tag name alone does not exempt",
			manual: header + "// +k8s:conversion-fn.x=copy-only\n" + decl,
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:   "longer tag name is not counted as a value",
			manual: header + "// +k8s:conversion-fn-x=copy-only\n// +k8s:conversion-fn=copy-only\n" + decl,
		},
		{
			name:   "leading space after = does not exempt",
			manual: header + "// +k8s:conversion-fn= copy-only\n" + decl,
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
		{
			name:   "bare directive alone does not exempt",
			manual: header + "// +k8s:conversion-fn\n" + decl,
			want:   "bypasses hand-written Convert_InnerType_To_HubInner",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := checkManual(t, generatedCast("in *SpokeWithBypass, out *HubWithBypass, s conversion.Scope"), tt.manual,
				[]any{testdata.SpokeWithBypass{}, testdata.HubWithBypass{}})
			if tt.want != "" {
				expectError(t, errs, tt.want)
			} else if len(errs) != 0 {
				t.Errorf("expected no errors, got %v", errs)
			}
		})
	}
}
