//go:build unix

package acpsession

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// The fake ACP server is this test binary re-executed with argv "acp". It reads
// a scenario from $HOME/scenario.json (the only input that reaches the child:
// argv and the environment are the supervisor's own) and appends everything it
// sees to $HOME/log.jsonl, so a test can assert exactly what the child was
// started with and which calls it received.

type step struct {
	Op         string          `json:"op"`
	Kind       string          `json:"kind,omitempty"`
	Text       string          `json:"text,omitempty"`
	Line       string          `json:"line,omitempty"`
	Pad        int             `json:"pad,omitempty"` // for raw: append Pad bytes of filler to Line
	ToolKind   string          `json:"toolKind,omitempty"`
	NoReject   bool            `json:"noReject,omitempty"`
	Code       int             `json:"code,omitempty"`
	Message    string          `json:"message,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
	StopReason string          `json:"stopReason,omitempty"`
	Session    string          `json:"session,omitempty"`
	// WaitReplies (flood): do not go on until the client has answered every
	// request of the flood, so none is still being handled when the turn ends.
	WaitReplies bool `json:"waitReplies,omitempty"`
}

type incarnation struct {
	ExitBeforeInit  bool `json:"exitBeforeInit,omitempty"`
	ProtocolVersion int  `json:"protocolVersion,omitempty"`
	SessionNewError int  `json:"sessionNewError,omitempty"`
	IgnoreTerm      bool `json:"ignoreTerm,omitempty"`
	// DeafAfterSession: answer initialize and session/new, then never read stdin again.
	DeafAfterSession bool `json:"deafAfterSession,omitempty"`
	// StartupFlood ("big_id" or "small") makes the server flood the client with
	// requests the moment it starts and then never read stdin.
	StartupFlood string `json:"startupFlood,omitempty"`
	// IdleFlood: after answering the first prompt, send this many of each kind
	// of unsolicited message.
	IdleFlood int `json:"idleFlood,omitempty"`
	// IdleFloodGate holds the idle flood back until $HOME/idle-go exists, so a
	// test decides when the supervisor is idle instead of racing the reply.
	// The server keeps reading (and logging) what the client sends meanwhile.
	IdleFloodGate bool `json:"idleFloodGate,omitempty"`
	// FloodAfterInit: answer initialize, then flood requests and stop reading
	// (so the flood arrives after initialize was written, while session/new is
	// still to be sent).
	FloodAfterInit bool `json:"floodAfterInit,omitempty"`
	// IdleDeafFlood: after answering the first prompt, flood requests and stop
	// reading stdin, without exiting and without noticing EOF.
	IdleDeafFlood bool `json:"idleDeafFlood,omitempty"`
	// LongSession makes session/new answer with a sessionId of this many bytes.
	LongSession int      `json:"longSession,omitempty"`
	Turns       [][]step `json:"turns,omitempty"`
}

// deaf stops the stdin reader after the line it is on: what the supervisor
// writes next stays in the pipe.
var deaf atomic.Bool

type scenario struct {
	// Incarnations[i] scripts the i+1th start of the server; the last one repeats.
	Incarnations []incarnation `json:"incarnations"`
}

type logLine struct {
	Inc     int      `json:"inc"`
	Pid     int      `json:"pid,omitempty"`
	Argv    []string `json:"argv,omitempty"`
	Env     []string `json:"env,omitempty"`
	Dir     string   `json:"dir,omitempty"`
	Kind    string   `json:"kind,omitempty"`
	Method  string   `json:"method,omitempty"`
	Text    string   `json:"text,omitempty"`
	Outcome string   `json:"outcome,omitempty"`
	Option  string   `json:"option,omitempty"`
	ErrCode int      `json:"errCode,omitempty"`
	Caps    string   `json:"caps,omitempty"`
}

func fakeMain() {
	home := os.Getenv("HOME")
	raw, err := os.ReadFile(home + "/scenario.json")
	if err != nil {
		os.Exit(90)
	}
	var sc scenario
	if json.Unmarshal(raw, &sc) != nil || len(sc.Incarnations) == 0 {
		os.Exit(91)
	}
	// Incarnation counter: one file, appended to, never read by the supervisor.
	f, _ := os.OpenFile(home+"/incarnations", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	_, _ = f.WriteString("x")
	_ = f.Close()
	st, _ := os.Stat(home + "/incarnations")
	n := int(st.Size())
	inc := sc.Incarnations[len(sc.Incarnations)-1]
	if n-1 < len(sc.Incarnations) {
		inc = sc.Incarnations[n-1]
	}
	logf, _ := os.OpenFile(home+"/log.jsonl", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	record := func(l logLine) {
		l.Inc = n
		b, _ := json.Marshal(l)
		_, _ = logf.Write(append(b, '\n'))
	}
	var names []string
	for _, kv := range os.Environ() {
		names = append(names, strings.SplitN(kv, "=", 2)[0])
	}
	sort.Strings(names)
	cwd, _ := os.Getwd()
	record(logLine{Kind: "start", Pid: os.Getpid(), Argv: os.Args[1:], Env: names, Dir: cwd})
	if inc.IgnoreTerm {
		signal.Ignore(syscall.SIGTERM)
	}
	if inc.ExitBeforeInit {
		os.Exit(5)
	}

	if inc.DeafAfterSession {
		// Read exactly two lines with a tiny buffer so nothing past them is
		// consumed, answer them, then stop reading.
		br := bufio.NewReaderSize(os.Stdin, 16)
		w := bufio.NewWriter(os.Stdout)
		for i := 0; i < 2; i++ {
			line, _ := br.ReadString('\n')
			var m map[string]json.RawMessage
			_ = json.Unmarshal([]byte(line), &m)
			res := `{"protocolVersion":1,"agentCapabilities":{},"authMethods":[]}`
			if i == 1 {
				res = `{"sessionId":"sess-1"}`
			}
			_, _ = w.WriteString(`{"jsonrpc":"2.0","id":` + string(m["id"]) + `,"result":` + res + "}\n")
			_ = w.Flush()
		}
		select {}
	}
	if inc.StartupFlood != "" {
		w := bufio.NewWriter(os.Stdout)
		for i := 0; i < 5000; i++ {
			id := fmt.Sprintf(`"%s%d"`, strings.Repeat("k", 100), i)
			if inc.StartupFlood == "big_id" && i == 0 {
				id = `"` + strings.Repeat("b", 200<<10) + `"`
			}
			if _, err := w.WriteString(`{"jsonrpc":"2.0","id":` + id + `,"method":"fs/read_text_file","params":{}}` + "\n"); err != nil {
				break
			}
			if i%50 == 0 {
				_ = w.Flush()
			}
		}
		_ = w.Flush()
		select {} // never reads stdin
	}
	in := make(chan map[string]json.RawMessage, 8192)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
		for sc.Scan() {
			var m map[string]json.RawMessage
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				in <- m
			}
			for deaf.Load() {
				time.Sleep(10 * time.Millisecond)
			}
		}
		close(in)
	}()
	out := bufio.NewWriter(os.Stdout)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = out.Write(append(b, '\n'))
		_ = out.Flush()
	}
	sendRaw := func(s string) { _, _ = out.WriteString(s + "\n"); _ = out.Flush() }
	reply := func(id json.RawMessage, result any) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	replyErr := func(id json.RawMessage, code int, msg string, data json.RawMessage) {
		e := map[string]any{"code": code, "message": msg}
		if data != nil {
			e["data"] = data
		}
		send(map[string]any{"jsonrpc": "2.0", "id": id, "error": e})
	}
	method := func(m map[string]json.RawMessage) string {
		var s string
		_ = json.Unmarshal(m["method"], &s)
		return s
	}
	cancelled := false
	turn := 0
	reqSeq := 100
	// deafFlood floods requests and then never reads again nor exits.
	deafFlood := func() {
		deaf.Store(true)
		for i := 0; i < 5000; i++ {
			sendRaw(fmt.Sprintf(`{"jsonrpc":"2.0","id":"%s%d","method":"fs/read_text_file","params":{}}`, strings.Repeat("k", 100), i))
		}
		select {}
	}
	flood := func(n int) {
		for i := 0; i < n; i++ {
			sendRaw(`{"jsonrpc":"2.0","method":"vendor/x","params":{}}`)
			sendRaw(`garbage`)
			sendRaw(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"other","update":{"sessionUpdate":"plan"}}}`)
			reqSeq++
			send(map[string]any{"jsonrpc": "2.0", "id": reqSeq, "method": "session/request_permission", "params": map[string]any{
				"sessionId": "sess-1", "toolCall": map[string]any{"toolCallId": "tc1", "kind": "read"},
				"options": []any{map[string]any{"optionId": "a", "kind": "allow_once"}}}})
		}
	}

	// waitResponse reads until the response to our request id arrives, handling a
	// cancel that comes in meanwhile.
	waitResponse := func(id int) map[string]json.RawMessage {
		for m := range in {
			if method(m) == "session/cancel" {
				record(logLine{Kind: "notification", Method: "session/cancel"})
				cancelled = true
				continue
			}
			if m["method"] == nil && string(m["id"]) == fmt.Sprint(id) {
				return m
			}
		}
		os.Exit(0)
		return nil
	}

	for m := range in {
		switch method(m) {
		case "initialize":
			var ip struct {
				ClientCapabilities json.RawMessage `json:"clientCapabilities"`
			}
			_ = json.Unmarshal(m["params"], &ip)
			record(logLine{Kind: "request", Method: "initialize", Caps: string(ip.ClientCapabilities)})
			pv := inc.ProtocolVersion
			if pv == 0 {
				pv = 1
			}
			reply(m["id"], map[string]any{"protocolVersion": pv, "agentCapabilities": map[string]any{}, "authMethods": []any{}})
			if inc.FloodAfterInit {
				deafFlood()
			}
		case "session/new":
			record(logLine{Kind: "request", Method: "session/new"})
			if inc.SessionNewError != 0 {
				replyErr(m["id"], inc.SessionNewError, "sign in first", nil)
				continue
			}
			sid := "sess-1"
			if inc.LongSession > 0 {
				sid = strings.Repeat("s", inc.LongSession)
			}
			reply(m["id"], map[string]any{"sessionId": sid})
		case "session/cancel":
			record(logLine{Kind: "notification", Method: "session/cancel"})
			cancelled = true
		case "session/prompt":
			var p struct {
				Prompt []struct{ Text string } `json:"prompt"`
			}
			var params json.RawMessage = m["params"]
			_ = json.Unmarshal(params, &p)
			text := ""
			if len(p.Prompt) > 0 {
				text = p.Prompt[0].Text
			}
			record(logLine{Kind: "request", Method: "session/prompt", Text: text})
			var steps []step
			if turn < len(inc.Turns) {
				steps = inc.Turns[turn]
			}
			turn++
			stop := "end_turn"
			answered := false
			for _, s := range steps {
				switch s.Op {
				case "update":
					upd := map[string]any{"sessionUpdate": s.Kind}
					switch s.Kind {
					case "agent_message_chunk", "agent_thought_chunk":
						upd["content"] = map[string]any{"type": "text", "text": s.Text}
					case "tool_call":
						upd["toolCallId"], upd["title"], upd["kind"], upd["status"] = "tc1", s.Text, s.ToolKind, "pending"
					case "tool_call_update":
						upd["toolCallId"], upd["status"] = "tc1", "completed"
					case "plan":
						upd["entries"] = []any{map[string]any{"content": "a", "priority": "high", "status": "pending"}}
					}
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "sess-1", "update": upd}})
				case "raw":
					sendRaw(s.Line + strings.Repeat("x", s.Pad))
				case "unknown_request":
					reqSeq++
					sendRaw(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"fs/read_text_file","params":{"path":"/x"}}`, reqSeq))
					r := waitResponse(reqSeq)
					var e struct{ Code int }
					_ = json.Unmarshal(r["error"], &e)
					record(logLine{Kind: "response", Method: "fs/read_text_file", ErrCode: e.Code})
				case "permission":
					reqSeq++
					opts := []map[string]any{
						{"optionId": "always1", "name": "Always", "kind": "allow_always"},
						{"optionId": "allow1", "name": "Allow", "kind": "allow_once"},
					}
					if !s.NoReject {
						opts = append(opts, map[string]any{"optionId": "reject1", "name": "Reject", "kind": "reject_once"})
					}
					sess := "sess-1"
					if s.Session != "" {
						sess = s.Session
					}
					send(map[string]any{"jsonrpc": "2.0", "id": reqSeq, "method": "session/request_permission", "params": map[string]any{
						"sessionId": sess, "toolCall": map[string]any{"toolCallId": "tc1", "title": "do thing", "kind": s.ToolKind}, "options": opts}})
					r := waitResponse(reqSeq)
					var res struct {
						Outcome struct{ Outcome, OptionID string }
					}
					_ = json.Unmarshal(r["result"], &res)
					record(logLine{Kind: "response", Method: "session/request_permission", Outcome: res.Outcome.Outcome, Option: res.Outcome.OptionID})
				case "wait_cancel":
					for !cancelled {
						mm, ok := <-in
						if !ok {
							os.Exit(0)
						}
						if method(mm) == "session/cancel" {
							record(logLine{Kind: "notification", Method: "session/cancel"})
							cancelled = true
						}
					}
					stop = "cancelled"
				case "hang":
					for range in { // ignores cancel; ends only when killed or stdin closes
					}
					os.Exit(0)
				case "flood":
					flood(s.Code)
					if s.WaitReplies {
						for n := 0; n < s.Code; {
							mm, ok := <-in
							if !ok {
								os.Exit(0)
							}
							if method(mm) == "session/cancel" {
								record(logLine{Kind: "notification", Method: "session/cancel"})
								cancelled = true
								continue
							}
							record(logLine{Kind: "other", Method: method(mm)})
							if mm["method"] == nil {
								n++
							}
						}
					}
				case "sleep":
					time.Sleep(time.Duration(s.Code) * time.Millisecond)
				case "crash":
					os.Exit(3)
				case "error":
					replyErr(m["id"], s.Code, s.Message, s.Data)
					answered = true
				case "stop":
					stop = s.StopReason
				}
			}
			if !answered {
				reply(m["id"], map[string]any{"stopReason": stop})
			}
			if inc.IdleDeafFlood && turn == 1 {
				deafFlood()
			}
			if inc.IdleFlood > 0 && turn == 1 {
				for inc.IdleFloodGate {
					if _, err := os.Stat(home + "/idle-go"); err == nil {
						break
					}
					select {
					case mm, ok := <-in:
						if !ok {
							os.Exit(0)
						}
						record(logLine{Kind: "other", Method: method(mm)})
					case <-time.After(5 * time.Millisecond):
					}
				}
				flood(inc.IdleFlood)
				record(logLine{Kind: "flood_done"})
			}
		default:
			record(logLine{Kind: "other", Method: method(m)})
		}
	}
}
