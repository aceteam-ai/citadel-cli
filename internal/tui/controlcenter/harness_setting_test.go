package controlcenter

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

func TestHarnessSettingDisplayIsReadOnlyAndReloads(t *testing.T) {
	cc, store := newTestControlCenterWithPermissions()
	cc.app = tview.NewApplication()
	cc.actionsView = tview.NewTable()
	screen := tcell.NewSimulationScreen("UTF-8")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()
	cc.app.SetScreen(screen)
	screen.SetSize(240, 60)
	wholeSaves, toggleSaves := 0, 0
	cc.permissions.Save = func(*config.Permissions) error { wholeSaves++; return nil }
	cc.permissions.SaveToggle = func(string, bool) error { toggleSaves++; return nil }

	for _, enabled := range []bool{false, true, false} {
		store.Harness = enabled
		before := *store
		cc.showBuiltinServicesModal()
		table, ok := cc.app.GetFocus().(*tview.Table)
		if !ok {
			t.Fatal("service table is not focused")
		}
		row := -1
		for i := 0; i < table.GetRowCount(); i++ {
			if strings.Contains(table.GetCell(i, 1).Text, "Harness") {
				row = i
			}
		}
		if row < 0 {
			t.Fatal("saved harness setting missing from Control Center")
		}
		table.Select(row, 0)
		state := "saved disabled"
		if enabled {
			state = "saved enabled"
		}
		if got := table.GetCell(row, 2).Text; !strings.Contains(got, state) || strings.Contains(got, "[green]") {
			t.Fatalf("saved setting presented as a running service: %q", got)
		}
		cc.app.ForceDraw()
		var rendered strings.Builder
		w, h := screen.Size()
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				r, _, _, _ := screen.GetContent(x, y)
				rendered.WriteRune(r)
			}
			rendered.WriteByte('\n')
		}
		for _, want := range []string{"execution not wired", "citadel permission harness", "Read-only"} {
			if !strings.Contains(rendered.String(), want) {
				t.Fatalf("missing %q in displayed harness guidance", want)
			}
		}
		if strings.Contains(rendered.String(), "Space/Enter toggle") {
			t.Fatal("read-only detail advertises a toggle")
		}
		for _, key := range []*tcell.EventKey{
			tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone),
			tcell.NewEventKey(tcell.KeyRune, ' ', tcell.ModNone),
		} {
			if table.GetInputCapture()(key) != nil {
				t.Fatal("read-only selection did not consume toggle input")
			}
			if !reflect.DeepEqual(*store, before) || wholeSaves != 0 || toggleSaves != 0 {
				t.Fatal("read-only selection wrote the permission policy")
			}
			if !strings.Contains(table.GetCell(row, 2).Text, state) {
				t.Fatal("read-only selection changed the displayed setting")
			}
		}
	}
	// The appended saved-only row must not disable existing service controls.
	table := cc.app.GetFocus().(*tview.Table)
	if !strings.Contains(table.GetCell(0, 1).Text, "Console") {
		t.Fatal("existing service order changed")
	}
	table.Select(0, 0)
	table.GetInputCapture()(tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone))
	if toggleSaves != 1 || wholeSaves != 0 || !strings.Contains(table.GetCell(0, 2).Text, "enabled") {
		t.Fatal("existing Console toggle no longer writes through its original callback")
	}
}

func TestHarnessSavedSettingDoesNotChangeEnabledServicesSummary(t *testing.T) {
	p := config.DefaultPermissions()
	before := builtinServicesActionDesc(p)
	p.Harness = true
	if got := builtinServicesActionDesc(p); got != before {
		t.Fatal("saved harness setting changed the enabled-services summary")
	}
}
