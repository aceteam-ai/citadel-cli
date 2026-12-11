package localcobrowse

import (
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func TestGuardedTopLevelGET(t *testing.T) {
	base := platform.TargetInfo{
		Resolved: true, Tag: "a", Name: "Read more", Actionable: true, PlainLink: true, GuardPoint: true,
		PageURL: "https://alice.github.io/start", Href: "https://alice.github.io/next",
	}
	tests := []struct {
		name   string
		change func(*platform.TargetInfo)
		want   bool
	}{
		{"plain same site", nil, true},
		{"different private suffix tenant", func(v *platform.TargetInfo) { v.Href = "https://bob.github.io/next" }, false},
		{"fragment only", func(v *platform.TargetInfo) { v.Href = "https://alice.github.io/start#next" }, false},
		{"download", func(v *platform.TargetInfo) { v.LinkDownload = true }, false},
		{"ping request", func(v *platform.TargetInfo) { v.LinkPing = true }, false},
		{"outer action", func(v *platform.TargetInfo) { v.OuterAction = true }, false},
		{"shadow path", func(v *platform.TargetInfo) { v.ShadowUnsafe = true }, false},
		{"nested link", func(v *platform.TargetInfo) { v.PlainLink = false }, false},
		{"missing click point", func(v *platform.TargetInfo) { v.GuardPoint = false }, false},
		{"new tab target", func(v *platform.TargetInfo) { v.LinkTarget = "_blank" }, false},
		{"named target", func(v *platform.TargetInfo) { v.LinkTarget = "popup" }, false},
		{"new tab rel", func(v *platform.TargetInfo) { v.LinkRel = "noopener" }, false},
		{"script handler", func(v *platform.TargetInfo) { v.LinkScript = true }, false},
		{"form", func(v *platform.TargetInfo) { v.InForm = true }, false},
		{"commit label", func(v *platform.TargetInfo) { v.Name = "Delete" }, false},
		{"scheme downgrade", func(v *platform.TargetInfo) { v.Href = "http://alice.github.io/next" }, false},
		{"javascript URL", func(v *platform.TargetInfo) { v.Href = "javascript:void(0)" }, false},
		{"data URL", func(v *platform.TargetInfo) { v.Href = "data:text/html,unsafe" }, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := base
			if tc.change != nil {
				tc.change(&v)
			}
			if got := GuardedTopLevelGET(v); got != tc.want {
				t.Fatalf("GuardedTopLevelGET() = %v, want %v", got, tc.want)
			}
		})
	}
}
