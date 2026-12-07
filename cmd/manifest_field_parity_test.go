package cmd

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"gopkg.in/yaml.v3"
)

// TestManifestFieldParity_ApplyDeviceConfigModelsEveryKey guards the
// #528/#850/#2232 field-drop failure mode: APPLY_DEVICE_CONFIG rewrites
// citadel.yaml through jobs.CitadelManifest, so a yaml key that cmd's
// CitadelManifest (or its nested structs) models but the jobs struct does not
// is silently deleted on every device-config save. Add the missing field to
// internal/jobs/config_handler.go rather than allowing it here.
func TestManifestFieldParity_ApplyDeviceConfigModelsEveryKey(t *testing.T) {
	for _, p := range missingYAMLKeys("CitadelManifest",
		reflect.TypeOf(CitadelManifest{}), reflect.TypeOf(jobs.CitadelManifest{})) {
		t.Error(p)
	}
}

// missingYAMLKeys lists every yaml key present in src (recursively) that dst
// does not model.
func missingYAMLKeys(path string, src, dst reflect.Type) []string {
	src, dst = derefType(src), derefType(dst)
	if src == yamlNodeType || dst == yamlNodeType {
		return nil // yaml.Node (either side): preserved verbatim
	}
	srcStruct, dstStruct := src.Kind() == reflect.Struct, dst.Kind() == reflect.Struct
	if srcStruct != dstStruct {
		// A struct on one side and a scalar on the other used to be treated as
		// opaque and pass; it actually means one side silently drops data (#2239).
		return []string{fmt.Sprintf("%s: yaml kind mismatch: cmd models %s but the APPLY_DEVICE_CONFIG struct models %s; align the field types (#2239)",
			path, src, dst)}
	}
	if !srcStruct {
		return nil
	}
	dstFields := map[string]reflect.Type{}
	for _, f := range yamlFields(dst) {
		dstFields[yamlKey(f)] = f.Type
	}
	var out []string
	for _, f := range yamlFields(src) {
		key := yamlKey(f)
		dt, ok := dstFields[key]
		if !ok {
			out = append(out, fmt.Sprintf("%s.%s: yaml key %q is modeled in cmd but missing from the APPLY_DEVICE_CONFIG struct %s; it would be dropped on every device-config apply (#2232)",
				path, f.Name, key, dst))
			continue
		}
		out = append(out, missingYAMLKeys(path+"."+key, f.Type, dt)...)
	}
	return out
}

var yamlNodeType = reflect.TypeOf(yaml.Node{})

// derefType unwraps pointers, slices, arrays and map values, all of which carry
// a manifest value that yaml decodes field-by-field.
func derefType(t reflect.Type) reflect.Type {
	for {
		switch t.Kind() {
		case reflect.Ptr, reflect.Slice, reflect.Array, reflect.Map:
			t = t.Elem()
		default:
			return t
		}
	}
}

// yamlFields returns the yaml-visible fields of a struct: unexported (yaml-
// ignored) fields are dropped and `,inline` structs are flattened into the
// parent, since that is where yaml actually places their keys.
func yamlFields(t reflect.Type) []reflect.StructField {
	if t.Kind() != reflect.Struct || t == yamlNodeType {
		return nil
	}
	var out []reflect.StructField
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" {
			continue // unexported: yaml never reads or writes it
		}
		if isInline(f) {
			out = append(out, yamlFields(derefType(f.Type))...)
			continue
		}
		if yamlKey(f) == "" {
			continue
		}
		out = append(out, f)
	}
	return out
}

func isInline(f reflect.StructField) bool {
	opts := strings.Split(f.Tag.Get("yaml"), ",")
	for _, opt := range opts[1:] {
		if opt == "inline" {
			return true
		}
	}
	return false
}

func yamlKey(f reflect.StructField) string {
	tag := f.Tag.Get("yaml")
	if tag == "-" {
		return ""
	}
	name := strings.Split(tag, ",")[0]
	if name == "" {
		return strings.ToLower(f.Name)
	}
	return name
}

// TestManifestFieldParity_GuardDetectsMissingKey proves the guard itself fails
// when the destination lacks a key, so it cannot rot into a no-op.
func TestManifestFieldParity_GuardDetectsMissingKey(t *testing.T) {
	type src struct {
		A string `yaml:"a"`
		B string `yaml:"b,omitempty"`
	}
	type dst struct {
		A string `yaml:"a"`
	}
	got := missingYAMLKeys("x", reflect.TypeOf(src{}), reflect.TypeOf(dst{}))
	if len(got) != 1 || !strings.Contains(got[0], `"b"`) {
		t.Fatalf("parity check did not flag exactly the missing key b: %v", got)
	}
}

// TestManifestFieldParity_GuardDescendsIntoMapValues proves the guard recurses
// through a map value type, so a key missing from a struct stored as a map
// value cannot slip through (#2239).
func TestManifestFieldParity_GuardDescendsIntoMapValues(t *testing.T) {
	type srcChild struct {
		A string `yaml:"a"`
		B string `yaml:"b"`
	}
	type dstChild struct {
		A string `yaml:"a"`
	}
	type src struct {
		M map[string]srcChild `yaml:"m"`
	}
	type dst struct {
		M map[string]dstChild `yaml:"m"`
	}
	got := missingYAMLKeys("x", reflect.TypeOf(src{}), reflect.TypeOf(dst{}))
	if len(got) != 1 || !strings.Contains(got[0], `"b"`) {
		t.Fatalf("parity check did not descend into map values to flag key b: %v", got)
	}
}

// TestManifestFieldParity_GuardDescendsIntoArrayValues proves the guard recurses
// through an array value type (not just slices), same failure mode as the map
// case above (#2239).
func TestManifestFieldParity_GuardDescendsIntoArrayValues(t *testing.T) {
	type srcChild struct {
		A string `yaml:"a"`
		B string `yaml:"b"`
	}
	type dstChild struct {
		A string `yaml:"a"`
	}
	type src struct {
		F [2]srcChild `yaml:"f"`
	}
	type dst struct {
		F [2]dstChild `yaml:"f"`
	}
	got := missingYAMLKeys("x", reflect.TypeOf(src{}), reflect.TypeOf(dst{}))
	if len(got) != 1 || !strings.Contains(got[0], `"b"`) {
		t.Fatalf("parity check did not descend into array values to flag key b: %v", got)
	}
}

// TestManifestFieldParity_GuardFlagsKindMismatch proves a field that is a
// struct on one side and a scalar on the other is reported rather than being
// treated as opaque and silently passing (#2239).
func TestManifestFieldParity_GuardFlagsKindMismatch(t *testing.T) {
	type child struct {
		A string `yaml:"a"`
	}
	type structSide struct {
		F child `yaml:"f"`
	}
	type scalarSide struct {
		F string `yaml:"f"`
	}
	for _, tc := range []struct {
		name     string
		src, dst reflect.Type
	}{
		{"cmd struct, jobs scalar", reflect.TypeOf(structSide{}), reflect.TypeOf(scalarSide{})},
		{"cmd scalar, jobs struct", reflect.TypeOf(scalarSide{}), reflect.TypeOf(structSide{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := missingYAMLKeys("x", tc.src, tc.dst)
			if len(got) != 1 || !strings.Contains(got[0], "kind") {
				t.Fatalf("parity check did not flag the struct/scalar kind mismatch: %v", got)
			}
		})
	}
}

// TestManifestFieldParity_GuardExpandsInlineFields proves `,inline` fields are
// expanded to their child keys instead of being treated as one literal key
// (#2239), and that a missing child key inside an inline struct is still
// flagged.
func TestManifestFieldParity_GuardExpandsInlineFields(t *testing.T) {
	type inlineFields struct {
		A string `yaml:"a"`
		B string `yaml:"b"`
	}
	type flatFields struct {
		A string `yaml:"a"`
		B string `yaml:"b"`
	}
	type withInline struct {
		X inlineFields `yaml:",inline"`
	}

	t.Run("inline on one side flattens on the other", func(t *testing.T) {
		got := missingYAMLKeys("x", reflect.TypeOf(withInline{}), reflect.TypeOf(flatFields{}))
		if len(got) != 0 {
			t.Fatalf("inline fields were not expanded, producing false alarms: %v", got)
		}
	})

	t.Run("missing inline child is flagged", func(t *testing.T) {
		type fewerInline struct {
			A string `yaml:"a"`
		}
		type withFewerInline struct {
			X fewerInline `yaml:",inline"`
		}
		got := missingYAMLKeys("x", reflect.TypeOf(withInline{}), reflect.TypeOf(withFewerInline{}))
		if len(got) != 1 || !strings.Contains(got[0], `"b"`) {
			t.Fatalf("parity check did not flag the missing inline child key b: %v", got)
		}
	})
}

// TestManifestFieldParity_GuardSkipsUnexportedFields proves yaml-ignored
// unexported fields neither raise false alarms as a source key nor count as a
// modeled destination key (#2239).
func TestManifestFieldParity_GuardSkipsUnexportedFields(t *testing.T) {
	t.Run("unexported source field does not alarm", func(t *testing.T) {
		type src struct {
			A      string `yaml:"a"`
			hidden string
		}
		type dst struct {
			A string `yaml:"a"`
		}
		got := missingYAMLKeys("x", reflect.TypeOf(src{}), reflect.TypeOf(dst{}))
		if len(got) != 0 {
			t.Fatalf("unexported source field produced a false alarm: %v", got)
		}
	})

	t.Run("unexported destination field does not model a key", func(t *testing.T) {
		type src struct {
			A string `yaml:"a"`
		}
		type dst struct {
			a string `yaml:"a"`
		}
		got := missingYAMLKeys("x", reflect.TypeOf(src{}), reflect.TypeOf(dst{}))
		if len(got) != 1 || !strings.Contains(got[0], `"a"`) {
			t.Fatalf("unexported destination field wrongly counted as modeled: %v", got)
		}
	})
}
