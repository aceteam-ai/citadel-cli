package cmd

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestWatcherRoots(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "node", "workspace")
	docs := filepath.Join(base, "docs")
	inWS := filepath.Join(ws, "projects")
	node := filepath.Join(base, "node")
	sibling := filepath.Join(base, "node", "workspaceEVIL")

	cases := []struct {
		name       string
		authorized []string
		include    bool
		want       []string
	}{
		{"default node: workspace only", nil, true, []string{ws}},
		{"opted out, no roots: nothing", nil, false, nil},
		{"opted out keeps authorized roots", []string{docs}, false, []string{docs}},
		{"workspace plus a separate root", []string{docs}, true, []string{ws, docs}},
		{"root inside the workspace is dropped", []string{inWS}, true, []string{ws}},
		{"workspace inside a root is dropped", []string{node}, true, []string{node}},
		{"sibling prefix is not nesting", []string{sibling}, true, []string{ws, sibling}},
		{"duplicates and empties dropped", []string{"", ws + "/", docs, docs}, true, []string{ws, docs}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := watcherRoots(ws, tc.authorized, tc.include)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("watcherRoots = %v, want %v", got, tc.want)
			}
		})
	}
}
