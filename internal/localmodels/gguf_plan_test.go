package localmodels

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResolveGGUFBaseLinkFindsPinnedConversion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models/example/base/revision/main", "/api/models/example/model-GGUF/revision/main":
			fmt.Fprintf(w, `{"sha":%q}`, testHFCommit)
		case "/api/models/example/base/tree/" + testHFCommit:
			fmt.Fprint(w, `[]`)
		case "/api/models":
			if strings.Join(r.URL.Query()["filter"], ",") != "base_model:quantized:example/base,gguf" {
				t.Errorf("conversion query = %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `[{"id":"example/unrelated","tags":["gguf"]},{"id":"example/model-GGUF","tags":["base_model:quantized:example/base","gguf"]}]`)
		case "/api/models/example/model-GGUF/tree/" + testHFCommit:
			fmt.Fprintf(w, `[{"type":"file","path":"model-Q4_K_M.gguf","size":128,"lfs":{"oid":%q,"size":128}}]`, strings.Repeat("a", 64))
		default:
			t.Errorf("unexpected metadata request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := fakeHFClient(t, server)
	repo, commit, files, err := client.resolveGGUF(t.Context(), HFModelRef{Repo: "example/base", Revision: "main"}, "Q4_K_M")
	if err != nil || repo != "example/model-GGUF" || commit != testHFCommit || len(files) != 1 {
		t.Fatalf("conversion = %q, %q, %+v, %v", repo, commit, files, err)
	}
}
