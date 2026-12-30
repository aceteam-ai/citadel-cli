//go:build !windows

package serve

import (
	"testing"
	"time"
)

func TestResolveWaitForCeilingScale(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want time.Duration
	}{
		{"local keeps tight ceilings", nil, localWaitForCeilingScale},
		{"ci stretches", map[string]string{"CI": "true"}, ciWaitForCeilingScale},
		{"override wins locally", map[string]string{waitForCeilingScaleEnv: "3"}, 3},
		{"override wins in ci", map[string]string{"CI": "true", waitForCeilingScaleEnv: "1"}, 1},
		{"override trims spaces", map[string]string{waitForCeilingScaleEnv: " 2 "}, 2},
		{"zero ignored", map[string]string{"CI": "1", waitForCeilingScaleEnv: "0"}, ciWaitForCeilingScale},
		{"negative ignored", map[string]string{waitForCeilingScaleEnv: "-2"}, localWaitForCeilingScale},
		{"too large ignored", map[string]string{waitForCeilingScaleEnv: "21"}, localWaitForCeilingScale},
		{"maximum accepted", map[string]string{waitForCeilingScaleEnv: "20"}, maxWaitForCeilingScale},
		{"malformed ignored", map[string]string{waitForCeilingScaleEnv: "4x"}, localWaitForCeilingScale},
		{"fraction ignored", map[string]string{"CI": "1", waitForCeilingScaleEnv: "1.5"}, ciWaitForCeilingScale},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveWaitForCeilingScale(func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Fatalf("scale = %d, want %d", got, tc.want)
			}
		})
	}
}
