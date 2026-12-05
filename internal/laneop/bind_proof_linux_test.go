//go:build linux

package laneop

import "testing"

func TestLaneLabelFromPaneRootEnvironment(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want string
		ok   bool
	}{
		{"valid", "HOME=/tmp\x00ACETEAM_SESSION_NAME=lane-a\x00", "lane-a", true},
		{"missing", "HOME=/tmp\x00", "", false},
		{"duplicate", "ACETEAM_SESSION_NAME=lane-a\x00ACETEAM_SESSION_NAME=lane-b\x00", "", false},
		{"bad label", "ACETEAM_SESSION_NAME=Lane A\x00", "Lane A", false},
		{"unterminated", "ACETEAM_SESSION_NAME=lane-a", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := laneLabelFromEnviron([]byte(tc.env))
			if got != tc.want || ok != tc.ok {
				t.Fatalf("label=%q ok=%v, want %q %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}
