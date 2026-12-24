package cmd

import "testing"

// citadel-cli#1061: on Windows the Docker step must always run (its Start
// waits for the engine) and must never be downgraded to a warning.
func TestDockerStepCheckCmd(t *testing.T) {
	if got := dockerStepCheckCmd("windows"); got != "" {
		t.Fatalf("windows: got %q, want the step never skipped", got)
	}
	for _, goos := range []string{"darwin", "linux"} {
		if got := dockerStepCheckCmd(goos); got != "docker" {
			t.Fatalf("%s: got %q, want docker", goos, got)
		}
	}
}

func TestWindowsStepFailureIsWarning(t *testing.T) {
	cases := []struct {
		goos, step string
		winget     bool
		want       bool
	}{
		{"windows", "Docker", false, false},
		{"windows", "Docker", true, false},
		{"windows", "System User", false, true},
		{"windows", "System User", true, false},
		{"darwin", "Docker", false, false},
	}
	for _, c := range cases {
		if got := windowsStepFailureIsWarning(c.goos, c.step, c.winget); got != c.want {
			t.Errorf("(%s, %s, winget=%v) = %v, want %v", c.goos, c.step, c.winget, got, c.want)
		}
	}
}
