package engine

import (
	"reflect"
	"testing"

	"github.com/aceteam-ai/citadel-cli/services"
)

func TestRoleSetIsClosed(t *testing.T) {
	want := []Role{"chat", "document_parse"}
	if got := Roles(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Roles() = %v, want %v; adding a role is a deliberate change to this test", got, want)
	}
	valid := map[Role]bool{}
	for _, r := range Roles() {
		valid[r] = true
	}
	for name, r := range roleByEngine {
		if !valid[r] {
			t.Errorf("roleByEngine[%q] = %q, not in Roles()", name, r)
		}
		if _, ok := services.ServiceMap[name]; !ok {
			t.Errorf("roleByEngine names %q, which is not a services.ServiceMap engine", name)
		}
	}
}

func TestOutputFormatSetIsClosed(t *testing.T) {
	want := []OutputFormat{"markdown", "doclang", "text"}
	if got := OutputFormats(); !reflect.DeepEqual(got, want) {
		t.Fatalf("OutputFormats() = %v, want %v", got, want)
	}
	valid := map[OutputFormat]bool{}
	for _, f := range OutputFormats() {
		valid[f] = true
	}
	for name, f := range outputFormatByEngine {
		if !valid[f] {
			t.Errorf("outputFormatByEngine[%q] = %q, not in OutputFormats()", name, f)
		}
	}
}

// A document-parse engine must declare an output format, and no other engine
// may carry one, so a format can never be read off an engine that is not a
// document parser.
func TestOutputFormatIffDocumentParse(t *testing.T) {
	for _, e := range Default().All() {
		s := e.Spec()
		isParse := s.Role == RoleDocumentParse
		if isParse && s.OutputFormat == "" {
			t.Errorf("%s: document_parse engine has no OutputFormat", s.Name)
		}
		if !isParse && s.OutputFormat != "" {
			t.Errorf("%s: OutputFormat %q set on a non-document_parse engine", s.Name, s.OutputFormat)
		}
	}
}

// Every chat backend (an engine with a request dialect) keeps a role, unless
// it is a document parser, which is served through the same OpenAI surface.
func TestChatBackendsKeepARole(t *testing.T) {
	for _, e := range Default().All() {
		s := e.Spec()
		if s.Dialect != "" && s.Role == "" {
			t.Errorf("%s: has dialect %q but no role", s.Name, s.Dialect)
		}
		if s.Role == RoleChat && s.Dialect == "" {
			t.Errorf("%s: chat role without a request dialect", s.Name)
		}
	}
}

func TestUnlimitedOCRIsTheOnlyDocumentParseEngine(t *testing.T) {
	got := Default().WithRole(RoleDocumentParse)
	if len(got) != 1 || got[0].Name() != "unlimited-ocr" {
		names := []string{}
		for _, e := range got {
			names = append(names, e.Name())
		}
		t.Fatalf("document_parse engines = %v, want [unlimited-ocr]", names)
	}
	s := got[0].Spec()
	if s.OutputFormat != OutputMarkdown {
		t.Errorf("unlimited-ocr OutputFormat = %q, want markdown", s.OutputFormat)
	}
	if s.DefaultModel == nil || *s.DefaultModel == "" {
		t.Errorf("unlimited-ocr must have a default model")
	}
}

func TestWithRoleIsSortedAndFiltered(t *testing.T) {
	chat := Default().WithRole(RoleChat)
	for i, e := range chat {
		if e.Spec().Role != RoleChat {
			t.Errorf("%s in WithRole(chat) has role %q", e.Name(), e.Spec().Role)
		}
		if i > 0 && chat[i-1].Name() >= e.Name() {
			t.Errorf("WithRole not sorted: %s before %s", chat[i-1].Name(), e.Name())
		}
	}
	if len(Default().WithRole("nonexistent")) != 0 {
		t.Errorf("unknown role should match nothing")
	}
}
