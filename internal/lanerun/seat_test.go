package lanerun

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

func seatEntry(t *testing.T) *harnessregistry.Entry {
	t.Helper()
	e, ok := shippedRegistry(t).Lookup("agy")
	if !ok || e.AuthMode() != harnessregistry.AuthSeat {
		t.Fatalf("no seat entry: %v %v", e, ok)
	}
	return e
}

// A seat-authenticated entry renders nothing: no credential, no stand-in key, no
// argv. The refusal is the seat reason specifically; without the seat check the
// same entry would be refused only as a gateway-unsupported harness.
func TestLaneSeatEntryRendersNoCredential(t *testing.T) {
	withApprovalRow(t, "antigravity", "--synthetic-approval") // never the reason it is refused
	in := testInput(t)
	in.Entry = seatEntry(t)
	out, r := Render(in)
	if out != nil {
		t.Fatalf("a seat entry rendered a child: %+v", out)
	}
	if r == nil || r.Reason != ReasonSeatAuthUnsupported {
		t.Fatalf("refusal = %v, want %s", r, ReasonSeatAuthUnsupported)
	}
	if strings.Contains(r.Error(), in.HarnessKey) {
		t.Fatal("the refusal carries the stand-in key")
	}
	if got := CheckRenderable(seatEntry(t)); got == nil || got.Reason != ReasonSeatAuthUnsupported {
		t.Fatalf("CheckRenderable = %v", got)
	}
}

// A profile naming a seat harness (by id or alias) is refused with the seat
// reason, not as an unverified gateway.
func TestLaneSeatProfileRefused(t *testing.T) {
	for _, name := range []string{"antigravity", "agy"} {
		_, err := ParseProfiles(yamlWith(t, "harness: claude", "harness: "+name), shippedRegistry(t))
		if err == nil || reasonOf(t, err) != ReasonSeatAuthUnsupported {
			t.Errorf("%s: err = %v, want %s", name, err, ReasonSeatAuthUnsupported)
		}
	}
	// The same profile on a supported gateway entry is unchanged.
	if _, err := ParseProfiles([]byte(goodProfileYAML), supportedRegistry(t)); err != nil {
		t.Fatalf("control: %v", err)
	}
}

// Nothing an entry declares about ACP reaches a headless gateway run: the
// rendered argv and environment of a supported entry are identical with and
// without an ACP declaration, and no launch word is in them.
func TestLaneACPDeclarationNeverReachesARenderedRun(t *testing.T) {
	withApprovalRow(t, "claude", "--synthetic-approval", "mode")
	base := testInput(t)
	want, r := Render(base)
	if r != nil {
		t.Fatal(r)
	}
	withACP := *base.Entry
	withACP.SessionTransport = "acp"
	withACP.ACP = &harnessregistry.ACP{Support: "yes", Launch: "antigravity_acp"}
	if err := withACP.Validate(); err != nil {
		t.Fatalf("control entry: %v", err)
	}
	in := base
	in.Entry = &withACP
	got, r := Render(in)
	if r != nil {
		t.Fatal(r)
	}
	if !reflect.DeepEqual(got.Args, want.Args) || !reflect.DeepEqual(got.Env, want.Env) {
		t.Fatalf("an ACP declaration changed the run:\nargs %v vs %v\nenv %v vs %v", got.Args, want.Args, got.Env, want.Env)
	}
	launch, _ := withACP.ACPLaunchArgs()
	for _, a := range got.Args {
		for _, l := range launch {
			if a == l {
				t.Fatalf("ACP launch word %q is in the rendered argv %v", l, got.Args)
			}
		}
	}
}
