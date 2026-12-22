// COBROWSE_SESSION action=fill: one job fills a form (platform.Fill,
// platform.BatchFillV1). Parsing is strict and its refusals name the field
// index and a fixed reason, never a value.
package jobs

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// CobrowseFillFieldsKey is the fill payload field: a JSON array of field
// objects, each a "selector" plus exactly one of "value" (text, with optional
// "clear", default true), "option" (select by value), "option_label" (select
// by exact label) or "checked" (checkbox). It is user content: see
// jobprivacy.CobrowseInputField.
const CobrowseFillFieldsKey = "fields"

// maxFillFieldsBytes bounds the encoded fields before decoding: 50 fields of
// the longest value with every character escaped, plus selectors.
const maxFillFieldsBytes = 8 << 20

// fillReportMargin is kept back from the dispatch budget for marshalling the
// result and relaying it, so the worker never abandons a batch whose results
// are ready.
const fillReportMargin = time.Second

var fillKeys = map[string]bool{"selector": true, "value": true, "clear": true, "option": true, "option_label": true, "checked": true}

// parseFillAction validates a fill payload before anything is sent.
func parseFillAction(payload map[string]string) (string, []platform.FillField, platform.FillOptions, error) {
	var opts platform.FillOptions
	bad := func(i int, reason string) error { return &platform.FillFieldError{Index: i, Reason: reason} }
	id := payload["session_id"]
	if id == "" {
		return "", nil, opts, bad(-1, "session_id is required")
	}
	switch payload["stop_on_error"] {
	case "", "true":
		opts.StopOnError = true
	case "false":
	default:
		return "", nil, opts, bad(-1, "stop_on_error must be true or false")
	}
	opts.Frame = payload["frame"]
	raw := payload[CobrowseFillFieldsKey]
	if len(raw) > maxFillFieldsBytes {
		return "", nil, opts, bad(-1, "fields is too large")
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return "", nil, opts, bad(-1, "fields must be a JSON array of field objects")
	}
	if len(items) == 0 || len(items) > platform.MaxCobrowseFillFields {
		return "", nil, opts, bad(-1, "a batch needs 1 to 50 fields")
	}
	fields := make([]platform.FillField, len(items))
	for i, item := range items {
		if item == nil {
			return "", nil, opts, bad(i, "a field must be an object")
		}
		for k := range item {
			// Exact keys only: Go's struct decoding would accept "Value".
			if !fillKeys[k] {
				return "", nil, opts, bad(i, "unknown key")
			}
		}
		str := func(k string) (string, bool, error) {
			v, ok := item[k]
			if !ok {
				return "", false, nil
			}
			var s string
			if json.Unmarshal(v, &s) != nil || string(v) == "null" {
				return "", true, bad(i, k+" must be a string")
			}
			return s, true, nil
		}
		boolean := func(k string) (bool, bool, error) {
			v, ok := item[k]
			if !ok {
				return false, false, nil
			}
			var b bool
			if json.Unmarshal(v, &b) != nil || string(v) == "null" {
				return false, true, bad(i, k+" must be true or false")
			}
			return b, true, nil
		}
		f := &fields[i]
		var err error
		if f.Selector, _, err = str("selector"); err != nil {
			return "", nil, opts, err
		}
		value, hasValue, err := str("value")
		if err != nil {
			return "", nil, opts, err
		}
		option, hasOption, err := str("option")
		if err != nil {
			return "", nil, opts, err
		}
		label, hasLabel, err := str("option_label")
		if err != nil {
			return "", nil, opts, err
		}
		checked, hasChecked, err := boolean("checked")
		if err != nil {
			return "", nil, opts, err
		}
		clear, hasClear, err := boolean("clear")
		if err != nil {
			return "", nil, opts, err
		}
		n := 0
		for _, has := range []bool{hasValue, hasOption, hasLabel, hasChecked} {
			if has {
				n++
			}
		}
		if n != 1 {
			return "", nil, opts, bad(i, "exactly one of value, option, option_label or checked is required")
		}
		if hasClear && !hasValue {
			return "", nil, opts, bad(i, "clear is only for value")
		}
		switch {
		case hasValue:
			f.Kind, f.Value, f.Clear = platform.FillText, value, true
			if hasClear {
				f.Clear = clear
			}
		case hasOption:
			f.Kind, f.Value = platform.FillSelect, option
		case hasLabel:
			f.Kind, f.Value, f.ByLabel = platform.FillSelect, label, true
		default:
			f.Kind, f.Checked = platform.FillCheckbox, checked
		}
	}
	if err := platform.ValidateFillFields(fields); err != nil {
		return "", nil, opts, err
	}
	return id, fields, opts, nil
}

// fillBudget is the batch's time from the dispatch's timeout_ms, bounded by
// the job's own deadline and less fillReportMargin. Without timeout_ms it is
// zero, which keeps the single-action budget a caller without one expects.
func fillBudget(ctx JobContext, payload map[string]string) time.Duration {
	// A JSON number reaches a legacy handler through fmt.Sprint, so a large
	// value can arrive as "1e+06"; the worker's own watchdog reads it as a number.
	ms, err := strconv.ParseFloat(strings.TrimSpace(payload["timeout_ms"]), 64)
	if err != nil || !(ms >= 1) || math.IsInf(ms, 0) {
		return 0
	}
	if limit := float64(platform.MaxCobrowseFillBudget / time.Millisecond); ms > limit {
		ms = limit
	}
	d := time.Duration(ms) * time.Millisecond
	if deadline, ok := ctx.Context().Deadline(); ok {
		if left := time.Until(deadline); left < d {
			d = left
		}
	}
	d -= fillReportMargin
	if d <= 0 {
		return time.Millisecond
	}
	return d
}

// fillResult is the session status plus the batch outcome and the per-field
// results, which carry no value.
func fillResult(res platform.FillResult) ([]byte, error) {
	out, err := sessionStatusResult(res.Status)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		return nil, err
	}
	m["outcome"] = res.Outcome
	m["filled_count"] = res.FilledCount
	m["total_count"] = res.TotalCount
	m["results"] = res.Results
	m["timed_out"] = res.TimedOut
	if res.StoppedReason != "" {
		m["stopped_reason"] = res.StoppedReason
	}
	return json.Marshal(m)
}
