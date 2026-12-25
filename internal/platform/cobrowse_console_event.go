package platform

import (
	"encoding/json"
	"strings"
)

type consoleEvent struct {
	ConsoleEntry
	fromLog bool
	// parts are the texts Text joins. bare maps the index of an object that came
	// without a preview to its object id: the browser leaves previews out when it
	// replays events from before the connection.
	parts []string
	bare  map[int]string
}

// maxConsolePreviews bounds the previews asked for per entry.
const maxConsolePreviews = 10

// setArgs renders args after prefix. It keeps no more than an entry can hold.
func (e *consoleEvent) setArgs(prefix string, args ...remoteObject) {
	size := 0
	if prefix != "" {
		e.parts, size = append(e.parts, clipUTF8(prefix, MaxConsoleTextBytes)), len(prefix)
	}
	for _, a := range args {
		if size > MaxConsoleTextBytes {
			break
		}
		if a.previewable() && a.Preview == nil && a.ObjectID != "" && len(e.bare) < maxConsolePreviews {
			if e.bare == nil {
				e.bare = map[int]string{}
			}
			e.bare[len(e.parts)] = a.ObjectID
		}
		text := clipUTF8(a.text(), MaxConsoleTextBytes)
		e.parts = append(e.parts, text)
		size += len(text) + 1
	}
	e.Text = strings.Join(e.parts, " ")
}

type remoteObject struct {
	Type                string          `json:"type"`
	Subtype             string          `json:"subtype"`
	Value               json.RawMessage `json:"value"`
	UnserializableValue string          `json:"unserializableValue"`
	Description         string          `json:"description"`
	ObjectID            string          `json:"objectId"`
	Preview             *struct {
		Subtype    string `json:"subtype"`
		Overflow   bool   `json:"overflow"`
		Properties []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"properties"`
	} `json:"preview"`
}

// previewable reports whether text shows the object's preview.
func (o remoteObject) previewable() bool {
	return o.Type == "object" && (o.Subtype == "" || o.Subtype == "array")
}

// text renders the value the way the console shows it.
func (o remoteObject) text() string {
	if o.Type == "string" {
		var s string
		_ = json.Unmarshal(o.Value, &s)
		return s
	}
	if p := o.Preview; p != nil && o.previewable() {
		parts := make([]string, 0, len(p.Properties)+1)
		for _, f := range p.Properties {
			if o.Subtype == "array" {
				parts = append(parts, f.Value)
			} else {
				parts = append(parts, f.Name+": "+f.Value)
			}
		}
		if p.Overflow {
			parts = append(parts, "…")
		}
		if o.Subtype == "array" {
			return "[" + strings.Join(parts, ", ") + "]"
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	switch {
	case o.UnserializableValue != "":
		return o.UnserializableValue
	case o.Description != "":
		return o.Description
	case len(o.Value) > 0:
		return string(o.Value)
	}
	return o.Type
}

type consoleStack struct {
	CallFrames []struct {
		URL        string `json:"url"`
		LineNumber int    `json:"lineNumber"`
	} `json:"callFrames"`
}

// mainDocument returns the address of the page's main document from the answer
// to the setup's Page.getFrameTree or from a main-frame navigation. A failed
// load counts as the address that failed, as in the browser's page list.
func mainDocument(raw []byte) (address string, ok bool) {
	type frame struct {
		ID             string `json:"id"`
		ParentID       string `json:"parentId"`
		URL            string `json:"url"`
		UnreachableURL string `json:"unreachableUrl"`
	}
	var msg struct {
		ID     int    `json:"id"`
		Method string `json:"method"`
		Params struct {
			Frame frame `json:"frame"`
		} `json:"params"`
		Result struct {
			FrameTree struct {
				Frame frame `json:"frame"`
			} `json:"frameTree"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return "", false
	}
	var f frame
	switch {
	case msg.Method == "Page.frameNavigated":
		f = msg.Params.Frame
	case msg.Method == "" && msg.ID == consoleFrameTree:
		f = msg.Result.FrameTree.Frame
	}
	if f.ID == "" || f.ParentID != "" {
		return "", false
	}
	if f.UnreachableURL != "" {
		return f.UnreachableURL, true
	}
	return f.URL, true
}

// parseConsoleEvent turns one CDP event into an entry and its browser time in
// milliseconds. ok is false for a message that is not a console line.
func parseConsoleEvent(raw []byte) (e consoleEvent, at float64, ok bool) {
	var msg struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return e, 0, false
	}
	// The protocol's line numbers are 0-based; entries are 1-based.
	locate := func(stack *consoleStack) {
		if stack != nil && len(stack.CallFrames) > 0 {
			e.URL, e.Line = stack.CallFrames[0].URL, stack.CallFrames[0].LineNumber+1
		}
	}
	switch msg.Method {
	case "Runtime.consoleAPICalled":
		var p struct {
			Type       string         `json:"type"`
			Args       []remoteObject `json:"args"`
			Timestamp  float64        `json:"timestamp"`
			StackTrace *consoleStack  `json:"stackTrace"`
		}
		if json.Unmarshal(msg.Params, &p) != nil {
			return e, 0, false
		}
		switch p.Type {
		case "clear", "endGroup", "profile", "profileEnd":
			return e, 0, false
		case "debug", "info", "warning", "error":
			e.Level = p.Type
		case "assert":
			e.Level = "error"
		default:
			e.Level = "log"
		}
		e.setArgs("", p.Args...)
		at = p.Timestamp
		locate(p.StackTrace)
	case "Runtime.exceptionThrown":
		var p struct {
			Timestamp        float64 `json:"timestamp"`
			ExceptionDetails struct {
				Text       string        `json:"text"`
				URL        string        `json:"url"`
				LineNumber int           `json:"lineNumber"`
				Exception  *remoteObject `json:"exception"`
				StackTrace *consoleStack `json:"stackTrace"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(msg.Params, &p) != nil {
			return e, 0, false
		}
		d := p.ExceptionDetails
		e.Level, e.Text, at = "error", d.Text, p.Timestamp
		if d.Exception != nil {
			e.setArgs(d.Text, *d.Exception)
		}
		if e.URL, e.Line = d.URL, d.LineNumber+1; d.URL == "" {
			e.Line = 0
			locate(d.StackTrace)
		}
	case "Log.entryAdded":
		var p struct {
			Entry struct {
				Level      string        `json:"level"`
				Text       string        `json:"text"`
				Timestamp  float64       `json:"timestamp"`
				URL        string        `json:"url"`
				LineNumber *int          `json:"lineNumber"`
				StackTrace *consoleStack `json:"stackTrace"`
			} `json:"entry"`
		}
		if json.Unmarshal(msg.Params, &p) != nil {
			return e, 0, false
		}
		e.fromLog = true
		switch e.Level = p.Entry.Level; e.Level {
		case "info", "warning", "error":
		case "verbose":
			e.Level = "debug"
		default:
			e.Level = "log"
		}
		locate(p.Entry.StackTrace)
		e.Text, at = p.Entry.Text, p.Entry.Timestamp
		if p.Entry.URL != "" {
			e.URL, e.Line = p.Entry.URL, 0
			if p.Entry.LineNumber != nil {
				e.Line = *p.Entry.LineNumber + 1
			}
		}
	default:
		return e, 0, false
	}
	e.Time = consoleTime(at)
	return e, at, true
}
