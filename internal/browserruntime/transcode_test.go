package browserruntime

import (
	"strings"
	"testing"
)

func transcodeSpec() TranscodeSpec {
	return TranscodeSpec{
		Image: Image + ":abc@sha256:" + strings.Repeat("0", 64), UID: 1000, GID: 1000,
		MeetingsDir: "/srv/ws/meetings", In: "m-1.wav", Out: "m-1.opus", BitrateKbps: 24,
	}
}

func TestTranscodeArgsContract(t *testing.T) {
	s := transcodeSpec()
	a, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	j := " " + strings.Join(a, " ") + " "
	for _, want := range []string{
		" run --rm ", " --user 1000:1000 ", " --network none ", " --cap-drop ALL ", " no-new-privileges ",
		" --read-only ", " --pull=never ", " --mount type=bind,src=/srv/ws/meetings,dst=/workspace/meetings ",
		" --entrypoint ffmpeg ", " -i /workspace/meetings/m-1.wav ", " -b:a 24k ", " /workspace/meetings/m-1.opus ",
	} {
		if !strings.Contains(j, want) {
			t.Errorf("missing %q in %s", want, j)
		}
	}
	// The image comes right after the options and before ffmpeg's own args.
	img := -1
	for i, v := range a {
		if v == s.Image {
			img = i
		}
	}
	if img < 1 || a[img-1] != "ffmpeg" || a[img+1] != "-nostdin" {
		t.Fatalf("image position wrong: %v", a)
	}
	for _, bad := range []string{"-p", "--privileged", "--network host"} {
		if strings.Contains(j, " "+bad+" ") {
			t.Errorf("unexpected %q", bad)
		}
	}
	if strings.Contains(j, "userns") {
		t.Error("keep-id only for podman")
	}
	s.UserNSKeepID = true
	a, _ = s.Args()
	if !strings.Contains(strings.Join(a, " "), "--userns=keep-id") {
		t.Error("podman keep-id missing")
	}
}

func TestTranscodeArgsRefusals(t *testing.T) {
	for name, mut := range map[string]func(*TranscodeSpec){
		"unpinned image":  func(s *TranscodeSpec) { s.Image = Image + ":latest" },
		"root":            func(s *TranscodeSpec) { s.UID = 0 },
		"relative dir":    func(s *TranscodeSpec) { s.MeetingsDir = "ws/meetings" },
		"root dir":        func(s *TranscodeSpec) { s.MeetingsDir = "/" },
		"comma dir":       func(s *TranscodeSpec) { s.MeetingsDir = "/a,dst=/x" },
		"traversal in":    func(s *TranscodeSpec) { s.In = "../x.wav" },
		"wrong extension": func(s *TranscodeSpec) { s.Out = "m.wav" },
		"bitrate":         func(s *TranscodeSpec) { s.BitrateKbps = 0 },
	} {
		s := transcodeSpec()
		mut(&s)
		if _, err := s.Args(); err == nil {
			t.Errorf("%s: want refusal", name)
		}
	}
}
