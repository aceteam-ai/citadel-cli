package redisapi

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestControllerReleaseReasonsAcceptedByBroker(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "../cirunner/controller.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	reasons := make(map[string]struct{})
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name == "retireOne" {
			// retireOne only forwards the reason supplied by its callers.
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "releaseRunners" && sel.Sel.Name != "retireOne") {
				return true
			}
			if len(call.Args) != 3 {
				t.Errorf("unexpected %s call: want a release reason", sel.Sel.Name)
				return true
			}
			literal, ok := call.Args[2].(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				t.Errorf("%s must use a literal release reason so this contract covers it", sel.Sel.Name)
				return true
			}
			reason, err := strconv.Unquote(literal.Value)
			if err != nil {
				t.Errorf("invalid release reason: %v", err)
				return true
			}
			reasons[reason] = struct{}{}
			return true
		})
	}
	if len(reasons) == 0 {
		t.Fatal("no controller release reasons found")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	client := NewClient(ClientConfig{BaseURL: srv.URL, Token: "device-token"})
	for reason := range reasons {
		t.Run(reason, func(t *testing.T) {
			if err := client.ReleaseCIRunner(context.Background(), CIRunnerReleaseRequest{RunnerID: 1, Reason: reason}); err != nil {
				t.Fatalf("controller release reason rejected: %v", err)
			}
		})
	}
}
