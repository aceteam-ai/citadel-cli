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

// The document_parse engines are a pinned set: adding one is a deliberate
// change to this test, with its own output format and default model.
func TestDocumentParseEngines(t *testing.T) {
	got := Default().WithRole(RoleDocumentParse)
	var names []string
	for _, e := range got {
		names = append(names, e.Name())
	}
	if want := []string{"granite-docling", "unlimited-ocr"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("document_parse engines = %v, want %v", names, want)
	}
	want := map[string]struct {
		format OutputFormat
		model  string
	}{
		"unlimited-ocr":   {OutputMarkdown, "baidu/Unlimited-OCR"},
		"granite-docling": {OutputDocLang, "ibm-granite/granite-docling-v2-2b"},
	}
	for _, e := range got {
		s := e.Spec()
		w := want[s.Name]
		if s.OutputFormat != w.format {
			t.Errorf("%s OutputFormat = %q, want %q", s.Name, s.OutputFormat, w.format)
		}
		if s.DefaultModel == nil || *s.DefaultModel != w.model {
			t.Errorf("%s default model = %v, want %q", s.Name, s.DefaultModel, w.model)
		}
	}
}

// granite-docling's registry row, field by field: the tables a swap candidate
// reads (citadel-cli#2298).
func TestGraniteDoclingRegistryEntry(t *testing.T) {
	e, ok := Default().Lookup("granite-docling")
	if !ok {
		t.Fatal("granite-docling is not registered")
	}
	s := e.Spec()
	if s.Kind != ComposeService || s.HostPort != services.GraniteDoclingHostPort ||
		s.HostPortEnvVar != services.EnvGraniteDoclingHostPort {
		t.Errorf("kind/port = %v %d %q", s.Kind, s.HostPort, s.HostPortEnvVar)
	}
	if s.CacheFamily != services.CacheFamilyHFHub || s.CacheDir != services.HFHubCacheDirName {
		t.Errorf("cache = %q %v, want the HF hub layout", s.CacheDir, s.CacheFamily)
	}
	if !reflect.DeepEqual(s.ModelEnvVar, []string{"GRANITE_DOCLING_MODEL"}) {
		t.Errorf("ModelEnvVar = %v", s.ModelEnvVar)
	}
	if s.SelfProvisioning {
		t.Error("granite-docling pulls through MODEL_CACHE_PULL; it is not self-provisioning")
	}
	if !s.ManagedProbe || s.ReadyPath != "/v1/models" || s.Dialect != OpenAIChat {
		t.Errorf("probe wiring = managed=%v ready=%q dialect=%q", s.ManagedProbe, s.ReadyPath, s.Dialect)
	}
	if s.VRAMEstimateMB <= 0 {
		t.Error("a swap candidate needs a VRAM estimate")
	}
	if _, ok := services.BindEnvVarName("granite-docling"); !ok {
		t.Error("granite-docling should carry the bind escape hatch")
	}
}

// Both sizes have their own VRAM estimate, the 500M below the 2B, and an
// unknown model falls back to the engine-level figure.
func TestGraniteDoclingModelVRAMEstimates(t *testing.T) {
	big := ModelVRAMEstimateMB("granite-docling", GraniteDoclingModel2B)
	small := ModelVRAMEstimateMB("granite-docling", GraniteDoclingModel500M)
	if big <= 0 || small <= 0 || small >= big {
		t.Errorf("estimates 2b=%d 500m=%d, want 0 < 500m < 2b", big, small)
	}
	if got, want := ModelVRAMEstimateMB("granite-docling", "someone/else"), vramEstimateMBByEngine["granite-docling"]; got != want {
		t.Errorf("unknown model = %d, want engine-level %d", got, want)
	}
	if got, want := vramEstimateMBByEngine["granite-docling"], big; got != want {
		t.Errorf("engine-level estimate %d should equal the default (2B) model's %d", got, want)
	}
	if got := ModelVRAMEstimateMB("nonexistent", "x"); got != 0 {
		t.Errorf("unknown engine = %d, want 0", got)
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

// Only granite-docling is restricted, and exactly to its two sizes.
func TestModelAllowlist(t *testing.T) {
	want := []string{GraniteDoclingModel2B, GraniteDoclingModel500M}
	if got := AllowedModels("granite-docling"); !reflect.DeepEqual(got, want) {
		t.Fatalf("AllowedModels = %v, want %v", got, want)
	}
	AllowedModels("granite-docling")[0] = "mutated"
	if got := AllowedModels("granite-docling"); got[0] != GraniteDoclingModel2B {
		t.Error("AllowedModels returned the internal slice")
	}
	for _, m := range want {
		if !ModelAllowed("granite-docling", m) {
			t.Errorf("%s refused", m)
		}
	}
	for _, m := range []string{"", "someone/else", GraniteDoclingModel2B + "x", "ibm-granite/granite-docling-v2"} {
		if ModelAllowed("granite-docling", m) {
			t.Errorf("%q allowed", m)
		}
	}
	// Other engines are unrestricted here, whatever their model.
	for _, name := range []string{"vllm", "unlimited-ocr", "unknown-engine"} {
		if AllowedModels(name) != nil || !ModelAllowed(name, "any/model") {
			t.Errorf("%s should be unrestricted", name)
		}
	}
	for name := range modelAllowlistByEngine {
		if _, ok := Default().Lookup(name); !ok {
			t.Errorf("allowlist names unregistered engine %q", name)
		}
	}
}
