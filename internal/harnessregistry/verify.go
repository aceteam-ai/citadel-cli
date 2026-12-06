package harnessregistry

import (
	"reflect"
	"strings"
)

// VerifyPaths returns the JSON paths of every field in the entry that is still
// the literal VERIFY, in document order. An entry with none is fully verified.
func (e *Entry) VerifyPaths() []string {
	var out []string
	walkVerify(reflect.ValueOf(*e), "", &out)
	return out
}

// VerifyStatus is "verified" when no field is VERIFY, else "verify".
func (e *Entry) VerifyStatus() string {
	if len(e.VerifyPaths()) == 0 {
		return VerifyStatusVerified
	}
	return VerifyStatusNeedVerify
}

func walkVerify(v reflect.Value, path string, out *[]string) {
	switch v.Kind() {
	case reflect.String:
		if v.String() == Verify {
			*out = append(*out, path)
		}
	case reflect.Ptr:
		if !v.IsNil() {
			walkVerify(v.Elem(), path, out)
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
			if name == "" {
				continue
			}
			walkVerify(v.Field(i), join(path, name), out)
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			walkVerify(v.Index(i), path+"[]", out)
		}
	}
}

func join(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}
