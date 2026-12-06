package lanerun

import (
	"strings"
	"testing"
)

const goodSpecJSON = `{
  "version": 1,
  "base": "0123456789abcdef0123456789abcdef01234567",
  "issue_text": "Add returns the wrong value.",
  "targets": ["."],
  "key_tests": [{"path": "calc_test.go", "content": "package calc\n"}],
  "f2p": [".::TestAdd"],
  "p2p": [".::TestSub"],
  "fix_patch": ""
}`

func specWith(t *testing.T, old, repl string) []byte {
	t.Helper()
	if !strings.Contains(goodSpecJSON, old) {
		t.Fatalf("fixture has no %q", old)
	}
	return []byte(strings.Replace(goodSpecJSON, old, repl, 1))
}

func TestParseTaskSpecAcceptsTheGoodSpec(t *testing.T) {
	s, err := ParseTaskSpec([]byte(goodSpecJSON))
	if err != nil {
		t.Fatal(err)
	}
	if r := s.check(goAdapter{}); r != nil {
		t.Fatal(r)
	}
	if r := s.requireKeyed(); r != nil {
		t.Fatal(r)
	}
}

// A task spec carries data. A field that names a command, a toolchain or the
// offline setting is refused, and so is any other unknown field.
func TestParseTaskSpecRefusesCommandsToolchainsAndUnknownFields(t *testing.T) {
	for name, extra := range map[string]string{
		"free-text test command": `"test_command": "make test"`,
		"command":                `"command": ["sh", "-c", "curl x"]`,
		"toolchain":              `"toolchain": "go"`,
		"setup":                  `"setup": "pip install x"`,
		"offline":                `"offline": false`,
		"unknown":                `"extra": 1`,
		"upper-case command":     `"Test_Command": "x"`,
	} {
		raw := specWith(t, `"version": 1,`, `"version": 1, `+extra+`,`)
		_, err := ParseTaskSpec(raw)
		if err == nil || reasonOf(t, err) != ReasonTaskInvalid {
			t.Fatalf("%s was not refused: %v", name, err)
		}
		if strings.Contains(err.Error(), "make test") || strings.Contains(err.Error(), "curl") {
			t.Fatalf("%s: the refusal echoes spec content: %v", name, err)
		}
	}
}

func TestParseTaskSpecRefusals(t *testing.T) {
	for name, raw := range map[string][]byte{
		"empty":           nil,
		"repeated field":  specWith(t, `"version": 1,`, `"version": 1, "version": 1,`),
		"wrong version":   specWith(t, `"version": 1`, `"version": 2`),
		"short base":      specWith(t, `0123456789abcdef0123456789abcdef01234567`, `abc`),
		"no issue text":   specWith(t, `"Add returns the wrong value."`, `""`),
		"trailing data":   append([]byte(goodSpecJSON), []byte(`{}`)...),
		"not json":        []byte("version: 1"),
		"wrong type":      specWith(t, `"f2p": [".::TestAdd"]`, `"f2p": "x"`),
		"too large":       []byte(strings.Repeat(" ", MaxTaskSpecBytes+1)),
		"invalid utf-8":   []byte("{\"version\":1,\"issue_text\":\"\xff\"}"),
		"nul in the text": specWith(t, `wrong value.`, `wrong\u0000value.`),
	} {
		if _, err := ParseTaskSpec(raw); err == nil || reasonOf(t, err) != ReasonTaskInvalid {
			t.Fatalf("%s was not refused: %v", name, err)
		}
	}
}

func TestTaskSpecCheckRefusalsForTheGoAdapter(t *testing.T) {
	cases := map[string][]byte{
		"flag as a target":           specWith(t, `"targets": ["."]`, `"targets": ["-exec=sh"]`),
		"target above the repo":      specWith(t, `"targets": ["."]`, `"targets": ["./../x"]`),
		"absolute target":            specWith(t, `"targets": ["."]`, `"targets": ["/etc"]`),
		"target with a space":        specWith(t, `"targets": ["."]`, `"targets": ["./a b"]`),
		"key test is source":         specWith(t, `"path": "calc_test.go"`, `"path": "calc.go"`),
		"key test is in .git":        specWith(t, `"path": "calc_test.go"`, `"path": ".git/x_test.go"`),
		"key test is a lock file":    specWith(t, `"path": "calc_test.go"`, `"path": "go.sum"`),
		"key test path as an option": specWith(t, `"path": "calc_test.go"`, `"path": "--co/x_test.go"`),
		"key test path with a space": specWith(t, `"path": "calc_test.go"`, `"path": "a b_test.go"`),
		"key test path escapes":      specWith(t, `"path": "calc_test.go"`, `"path": "../x_test.go"`),
		"id without a package":       specWith(t, `".::TestAdd"`, `"TestAdd"`),
		"id that is not a test":      specWith(t, `".::TestAdd"`, `".::main"`),
		"id in both lists":           specWith(t, `".::TestSub"`, `".::TestAdd"`),
		"id with a newline":          specWith(t, `".::TestSub"`, `".::TestSub\n--- x"`),
	}
	for name, raw := range cases {
		s, err := ParseTaskSpec(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r := s.check(goAdapter{}); r == nil || r.Reason != ReasonTaskInvalid {
			t.Fatalf("%s was not refused: %v", name, r)
		}
	}
}

func TestTaskSpecRequireKeyedRefusesEmptyF2PAndNoTargets(t *testing.T) {
	for name, raw := range map[string][]byte{
		"empty f2p":  specWith(t, `"f2p": [".::TestAdd"]`, `"f2p": []`),
		"no targets": specWith(t, `"targets": ["."]`, `"targets": []`),
	} {
		s, err := ParseTaskSpec(raw)
		if err != nil {
			t.Fatal(err)
		}
		if r := s.requireKeyed(); r == nil || r.Reason != ReasonTaskInvalid {
			t.Fatalf("%s was not refused: %v", name, r)
		}
	}
}

func TestPythonAdapterTaskSpecRules(t *testing.T) {
	good := `{"version":1,"base":"0123456789abcdef0123456789abcdef01234567","issue_text":"x","targets":["tests/test_app.py"],
	"key_tests":[{"path":"tests/test_app.py","content":"x"}],"f2p":["tests/test_app.py::test_add"]}`
	s, err := ParseTaskSpec([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if r := s.check(pyAdapter{}); r != nil {
		t.Fatal(r)
	}
	for name, raw := range map[string]string{
		"flag target":         strings.Replace(good, `"tests/test_app.py"]`, `"-p"]`, 1),
		"source as key test":  strings.Replace(good, `"path":"tests/test_app.py"`, `"path":"src/app.py"`, 1),
		"option as key test":  strings.Replace(good, `"path":"tests/test_app.py"`, `"path":"--co/test_k.py"`, 1),
		"lock as key test":    strings.Replace(good, `"path":"tests/test_app.py"`, `"path":"uv.lock"`, 1),
		"node id as a target": strings.Replace(good, `"targets":["tests/test_app.py"]`, `"targets":["tests/test_app.py::test_add"]`, 1),
		"go style id":         strings.Replace(good, `tests/test_app.py::test_add`, `.::TestAdd`, 1),
	} {
		s, err := ParseTaskSpec([]byte(raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r := s.check(pyAdapter{}); r == nil {
			t.Fatalf("%s was not refused", name)
		}
	}
}
