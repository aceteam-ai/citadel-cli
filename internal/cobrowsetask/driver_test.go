package cobrowsetask

import (
	"context"
	"testing"
)

type taskBrowser struct {
	url       string
	starts    int
	navigates int
	extracts  int
	scrolls   []float64
	scrollErr error
	snapErr   error
}

func (b *taskBrowser) Scroll(_ context.Context, _ string, dy float64) error {
	b.scrolls = append(b.scrolls, dy)
	if b.scrollErr == nil {
		b.url += "#scrolled"
	}
	return b.scrollErr
}

func (b *taskBrowser) Start(_ context.Context, url string) (string, error) {
	b.starts++
	b.url = url
	return "session", nil
}
func (b *taskBrowser) Snapshot(context.Context, string) (Snapshot, error) {
	return Snapshot{URL: b.url, Title: "People", Text: "Ada is an engineer"}, b.snapErr
}
func (b *taskBrowser) Navigate(_ context.Context, _, url string) error {
	b.navigates++
	b.url = url
	return nil
}
func (b *taskBrowser) Extract(context.Context, string, string) (string, error) {
	b.extracts++
	return "Ada", nil
}

type taskModel struct {
	answers []string
	calls   int
}

func (m *taskModel) Next(_ context.Context, _ StepRequest) ([]byte, int, error) {
	answer := m.answers[m.calls]
	m.calls++
	return []byte(answer), 2, nil
}

func taskInput() Input {
	return Input{Goal: "find a name", StartURL: "https://example.test/", Model: "local",
		OutputSchema: []byte(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`)}
}

func TestReadOnlyTaskRunsBrowserAndValidatesResult(t *testing.T) {
	browser := &taskBrowser{}
	model := &taskModel{answers: []string{
		`{"action":"navigate","url":"https://example.test/ada"}`,
		`{"action":"extract","selector":"h1"}`,
		`{"action":"done","result":{"name":"Ada"}}`,
	}}
	result, err := Run(context.Background(), taskInput(), browser, model)
	if err != nil || result.Status != "done" || string(result.Result) != `{"name":"Ada"}` ||
		result.SessionID != "session" || result.Tokens != 6 || len(result.Steps) != 2 ||
		result.Steps[1].Observation != "Ada" || browser.starts != 1 || browser.navigates != 1 || browser.extracts != 1 {
		t.Fatalf("task result = %+v, error = %v, browser = %+v", result, err, browser)
	}
}

func TestReadOnlyTaskScrollsThroughBrowser(t *testing.T) {
	browser := &taskBrowser{}
	model := &taskModel{answers: []string{
		`{"action":"scroll","dy":600}`,
		`{"action":"done","result":{"name":"Ada"}}`,
	}}
	result, err := Run(context.Background(), taskInput(), browser, model)
	if err != nil || result.Status != "done" || len(result.Steps) != 1 || result.Steps[0].Action != "scroll" ||
		len(browser.scrolls) != 1 || browser.scrolls[0] != 600 {
		t.Fatalf("scroll result = %+v, error = %v, browser = %+v", result, err, browser)
	}

	handedOff := &taskBrowser{scrollErr: ErrNeedsHuman}
	result, err = Run(context.Background(), taskInput(), handedOff, &taskModel{answers: []string{`{"action":"scroll","dy":-200}`}})
	if err != nil || result.Status != "needs_human" {
		t.Fatalf("handed-off scroll result = %+v, error = %v", result, err)
	}
}

func TestReadOnlyTaskNeverDispatchesModelWrites(t *testing.T) {
	for _, raw := range []string{`{"action":"click","selector":"button"}`, `{"action":"type","selector":"input","text":"x"}`} {
		browser := &taskBrowser{}
		model := &taskModel{answers: []string{raw, raw}}
		result, err := Run(context.Background(), taskInput(), browser, model)
		if err != nil || result.Status != "needs_guidance" || model.calls != 2 || browser.navigates != 0 || browser.extracts != 0 {
			t.Fatalf("write action reached browser: result = %+v, error = %v", result, err)
		}
	}
}

func TestReadOnlyTaskStopsOnRepeatSchemaAndHumanHandoff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers []string
		want    string
	}{
		{"repeat", []string{`{"action":"read"}`, `{"action":"read"}`}, "needs_guidance"},
		{"schema", []string{`{"action":"done","result":{"name":3}}`}, "needs_guidance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := Run(context.Background(), taskInput(), &taskBrowser{}, &taskModel{answers: tc.answers})
			if err != nil || result.Status != tc.want || result.LastSnapshot == nil {
				t.Fatalf("task result = %+v, error = %v", result, err)
			}
		})
	}
	browser := &taskBrowser{snapErr: ErrNeedsHuman}
	result, err := Run(context.Background(), taskInput(), browser, &taskModel{})
	if err != nil || result.Status != "needs_human" {
		t.Fatalf("handoff result = %+v, error = %v", result, err)
	}
}

func TestReadOnlyTaskStopsWhenPageNeverChanges(t *testing.T) {
	model := &taskModel{answers: []string{
		`{"action":"read"}`,
		`{"action":"extract","selector":"h1"}`,
		`{"action":"read"}`,
	}}
	result, err := Run(context.Background(), taskInput(), &taskBrowser{}, model)
	if err != nil || result.Status != "needs_guidance" || result.Reason != "page did not change after three steps" || model.calls != 3 {
		t.Fatalf("unchanged page result = %+v, error = %v", result, err)
	}
}

func TestReadOnlyTaskRefusesInvalidInputBeforeBrowserStart(t *testing.T) {
	input := taskInput()
	input.SessionID = "other-session"
	browser := &taskBrowser{}
	if _, err := Run(context.Background(), input, browser, &taskModel{}); err == nil || browser.starts != 0 {
		t.Fatal("invalid input started a browser")
	}
}
