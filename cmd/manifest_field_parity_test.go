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
	var out []string
	src, dst = derefStruct(src), derefStruct(dst)
	if src == nil || dst == nil {
		return nil // opaque on one side (for example a yaml.Node): preserved verbatim
	}
	dstFields := map[string]reflect.Type{}
	for i := 0; i < dst.NumField(); i++ {
		if key := yamlKey(dst.Field(i)); key != "" {
			dstFields[key] = dst.Field(i).Type
		}
	}
	for i := 0; i < src.NumField(); i++ {
		f := src.Field(i)
		key := yamlKey(f)
		if key == "" {
			continue
		}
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

// derefStruct unwraps pointers and slices to a struct type, or returns nil.
// yaml.Node is treated as opaque.
func derefStruct(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t == reflect.TypeOf(yaml.Node{}) {
		return nil
	}
	return t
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
