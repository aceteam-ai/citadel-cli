package cmd

// `citadel computer-use run` (citadel-cli#2587, S7.6 of #1214): the local
// operator command that wires one computer-use task end to end. Every decision
// is owned elsewhere (internal/computeruse); this file only orders them, and
// owns the terminal approval prompt and the exit code.

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/computeruse"
	"github.com/aceteam-ai/citadel-cli/internal/proxmox"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Exit codes of `computer-use run`: success, failed, refused (nothing started),
// stopped (operator signal).
const (
	cuExitOK      = 0
	cuExitFailed  = 1
	cuExitRefused = 2
	cuExitStopped = 3
)

// cuPromptTimeout stays under the agent's own 60 s request timeout (upstream
// Settings.limits.request_timeout_seconds): a paused call that outlives it fails on
// the agent side as an uncertain timeout while the operator is still reading.
// A var so tests need not wait.
var cuPromptTimeout = 45 * time.Second

const (
	cuLogTimeout      = 30 * time.Second
	cuTeardownTimeout = 60 * time.Second
	cuAnswerCap       = 8000
	cuLogCap          = 1 << 20
)

// cuRunDeps is every edge the run touches, so tests reach none of them.
type cuRunDeps struct {
	configDir func() string
	runtime   func() catalog.ContainerRuntime
	exec      func(*exec.Cmd) ([]byte, error)
	preflight func(...string) error // nil uses the runtime's own check
	gateway   func() (string, error)
	check     func(context.Context, computeruse.Target, string, string) computeruse.Report
	listen    func(netip.Addr) (net.Listener, error)
	ownAddr   func(netip.Addr) (bool, error)
	tempDir   func() (string, error)
	isTTY     func() bool
	exit      func(int)
	now       func() time.Time
	owner     string
	image     string // PinnedAgentImage unless the operator passed --agent-image
	tick      time.Duration
	in        io.Reader
	out, err  io.Writer
}

type cuRunOpts struct {
	Target, Model, PlannerModel, Task string
	Auto                              bool
}

func liveCURunDeps(dir func() string, cmd *cobra.Command) cuRunDeps {
	return cuRunDeps{
		configDir: dir, runtime: catalog.SelectContainerRuntime,
		gateway: cuGatewayOrigin, check: computeruse.Check, listen: computeruse.ListenBridge,
		ownAddr: platformLocalAddress,
		tempDir: func() (string, error) { return os.MkdirTemp("", "citadel-cu-") },
		isTTY:   func() bool { return term.IsTerminal(int(os.Stdin.Fd())) },
		exit:    os.Exit, now: time.Now, owner: fmt.Sprintf("citadel-%d", os.Getuid()),
		image: computeruse.PinnedAgentImage, tick: 15 * time.Second,
		in: cmd.InOrStdin(), out: cmd.OutOrStdout(), err: cmd.ErrOrStderr(),
	}
}

// cuGatewayOrigin owns what "the node gateway is running" means here: the
// facts file the running gateway wrote names a port, a plain-HTTP gateway is
// the only kind the model face can reach (it admits http on loopback only),
// and something must actually answer on that port.
func cuGatewayOrigin() (string, error) {
	f, ok := readGatewayFacts()
	if !ok {
		return "", errors.New("the node gateway is not running: start it with 'citadel work --gateway --gateway-no-tls'")
	}
	if f.UseTLS {
		return "", errors.New("the node gateway serves TLS, but the model face reaches it over plain http on loopback: restart it with --gateway-no-tls")
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(f.Port))
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return "", errors.New("the node gateway is not answering on its recorded port: start it with 'citadel work --gateway --gateway-no-tls'")
	}
	_ = c.Close()
	return "http://" + addr, nil
}

func newComputerUseRunCommand(dir func() string) *cobra.Command {
	var o cuRunOpts
	var image string
	c := &cobra.Command{
		Use:   "run --target <alias> --model <name> \"<task>\"",
		Short: "Run one computer-use task on a registered guest",
		Long: "Runs the pinned agent image against a registered guest. Every guest call goes through a\n" +
			"node-owned broker that records it in a hash-chained ledger. By default (ask mode) the\n" +
			"first action that can change the guest asks you on this terminal; one yes covers\n" +
			"act-class calls for 15 minutes. --auto skips the question for this one run.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o.Task = args[0]
			d := liveCURunDeps(dir, cmd)
			if image != "" {
				d.image = image
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			code := runComputerUseTask(ctx, d, o)
			stop()
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			if code != cuExitOK {
				d.exit(code) // teardown finished inside runComputerUseTask
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&o.Target, "target", "", "alias of a registered guest (required)")
	f.StringVar(&o.Model, "model", "", "model every agent role uses, served by the node gateway (required)")
	f.StringVar(&o.PlannerModel, "planner-model", "", "model for the planner role only (must be served at the same time)")
	f.BoolVar(&o.Auto, "auto", false, "do not ask before act-class calls in this run (never read from config or environment)")
	f.StringVar(&image, "agent-image", "", "operator-only: agent image as <repo>@sha256:<digest>; replaces the release pin, which is empty until one is cut")
	_ = c.MarkFlagRequired("target")
	_ = c.MarkFlagRequired("model")
	return c
}

func cuRunID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "cu-" + hex.EncodeToString(b[:])
}

// runComputerUseTask orders one run and returns its exit code. It never exits the
// process, so every deferred teardown has run before the caller does.
func runComputerUseTask(ctx context.Context, d cuRunDeps, o cuRunOpts) (code int) {
	say := func(format string, a ...any) { fmt.Fprintf(d.out, format+"\n", a...) }
	refuse := func(err error) int { fmt.Fprintf(d.err, "Refused: %v\n", err); return cuExitRefused }
	if strings.TrimSpace(o.Task) == "" || len(o.Task) > 4000 || strings.ContainsRune(o.Task, 0) {
		return refuse(errors.New("the task must be 1 to 4000 characters of text"))
	}
	// Refuse before any side effect: permission, target, image, terminal, gateway.
	if err := computeruse.Allowed(d.configDir()); err != nil {
		return refuse(err)
	}
	tg, err := computeruse.NewRegistry(d.configDir()).Get(o.Target)
	if err != nil {
		return refuse(err)
	}
	token, err := computeruse.ReadToken(tg.TokenFile)
	if err != nil {
		return refuse(err)
	}
	runID := cuRunID()
	spec := computeruse.RunSpec{RunID: runID, Owner: d.owner, Image: d.image, ConfigDir: "/unset", Pids: 0}
	if err := spec.Validate(); err != nil { // the image pin, before anything exists
		return refuse(err)
	}
	if !o.Auto && !d.isTTY() {
		return refuse(errors.New("ask mode needs a terminal to prompt on; run it from one, or pass --auto"))
	}
	upstream, err := d.gateway()
	if err != nil {
		return refuse(err)
	}
	models := map[string]string{"default": o.Model}
	allowed := []string{o.Model}
	if o.PlannerModel != "" && o.PlannerModel != o.Model {
		models["planner"] = o.PlannerModel
		allowed = append(allowed, o.PlannerModel)
	}
	scratch, err := d.tempDir()
	if err != nil {
		return refuse(errors.New("could not create a private scratch directory"))
	}
	defer os.RemoveAll(scratch) // holds the rendered stand-in credentials
	say("Checking guest %s...", tg.Alias)
	rep := d.check(ctx, tg, token, filepath.Join(scratch, "readiness.png"))
	if !rep.OK() {
		if ctx.Err() != nil {
			return cuExitStopped
		}
		for _, s := range rep.Services {
			if !s.Ready {
				fmt.Fprintf(d.err, "  %s is not ready\n", s.Name)
			}
		}
		return refuse(fmt.Errorf("target %s is not ready (see: citadel computer-use target check %s)", tg.Alias, tg.Alias))
	}

	led, err := computeruse.Open(filepath.Join(d.configDir(), "computer-use", "ledgers"), runID, d.now)
	if err != nil {
		return refuse(err)
	}
	mode := computeruse.ModeAsk
	if o.Auto {
		mode = computeruse.ModeAuto
	}
	defer func() {
		seq, head := led.Head()
		say("Ledger: %s\nLedger head: seq %d hash %s", led.Path(), seq, head)
	}()
	hyper, err := cuHypervisorAddrs(ctx, d.configDir())
	if err != nil {
		return refuse(err)
	}
	ctrl, err := computeruse.NewControllerFace(computeruse.ControllerFaceConfig{
		RunID: runID, Target: tg, Ledger: led, Mode: mode, OwnAddr: d.ownAddr, HypervisorAddrs: hyper, Now: d.now})
	if err != nil {
		return refuse(err)
	}
	defer ctrl.Close()
	model, err := computeruse.NewModelFace(computeruse.ModelFaceConfig{RunID: runID, Models: allowed, Upstream: upstream})
	if err != nil {
		return refuse(err)
	}

	eng := computeruse.Engine{RT: d.runtime(), Exec: d.exec, Preflight: d.preflight}
	bridge, err := eng.Prepare(ctx, spec)
	if err != nil {
		if ctx.Err() != nil {
			return cuExitStopped
		}
		return refuse(err)
	}
	defer func() { // fresh context: a cancelled one would kill the removals
		tctx, cancel := context.WithTimeout(context.Background(), cuTeardownTimeout)
		defer cancel()
		if err := eng.Teardown(tctx, spec, false); err != nil {
			fmt.Fprintln(d.err, "Warning: some run resources could not be removed; remove containers and networks labelled aceteam.computer-use.run="+runID)
		}
	}()
	ln, err := d.listen(bridge)
	if err != nil {
		return refuse(err)
	}
	var ctrlH http.Handler = ctrl
	if mode == computeruse.ModeAsk {
		pr := newCUPrompter(ctx, d.in, d.out)
		ctrlH = (&cuApprover{face: ctrl, now: d.now, ask: pr.ask}).wrap(ctrl)
	}
	srv := &http.Server{Handler: computeruse.BrokerHandler(model, ctrlH), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cfg, err := computeruse.RenderAgentConfig(computeruse.RenderInput{Bridge: bridge, Port: ln.Addr().(*net.TCPAddr).Port,
		ModelCred: model.Credential(), ControllerCred: ctrl.Credential(), Models: models})
	if err != nil {
		return refuse(err)
	}
	if spec.ConfigDir, err = computeruse.WriteAgentConfig(scratch, cfg); err != nil {
		return refuse(err)
	}
	spec.Command = []string{"run", "--task-id", runID, "--query=" + o.Task, "--mode", "sequential", "--approve-tools"}
	say("Starting the agent (mode %s, run %s)...", mode, runID)
	if _, err := eng.Start(ctx, spec); err != nil {
		if ctx.Err() != nil {
			return cuExitStopped
		}
		fmt.Fprintf(d.err, "Failed: %v\n", err)
		return cuExitFailed
	}

	exitCode, waitErr := cuWait(ctx, d, eng, spec, func() {
		seq, _ := led.Head()
		say("  progress: %d ledger records, %d model requests", seq, len(model.Receipts()))
	})
	lctx, lcancel := context.WithTimeout(context.Background(), cuLogTimeout)
	logs, _ := cuEngine(d, eng, lctx, "logs", "--tail", "50", spec.ContainerName())
	lcancel()
	res := cuAnswer(logs, model.Credential(), ctrl.Credential(), token)
	switch {
	case ctx.Err() != nil:
		say("Stopped by the operator.")
		return cuExitStopped
	case waitErr != nil || exitCode != 0 || !res.Succeeded:
		fmt.Fprintf(d.err, "Failed: the agent did not complete the task (exit %d, task status %q).\n", exitCode, res.Status)
		if res.Text != "" {
			say("%s", res.Text)
		}
		return cuExitFailed
	}
	say("Task status: %s\nAnswer: %s", res.Status, res.Text)
	say("Task state volume kept: %s", spec.VolumeName())
	return cuExitOK
}

// cuEngine runs one engine command through the same exec seam Engine uses.
func cuEngine(d cuRunDeps, e computeruse.Engine, ctx context.Context, args ...string) (string, error) {
	run := d.exec
	if run == nil {
		run = func(c *exec.Cmd) ([]byte, error) { return c.CombinedOutput() }
	}
	out, err := run(e.RT.EngineCommandContext(ctx, args...))
	if len(out) > cuLogCap {
		out = out[len(out)-cuLogCap:]
	}
	return strings.TrimSpace(string(out)), err
}

// cuWait blocks until the container exits and returns its exit code. A
// cancelled ctx asks the container to stop first (SIGTERM, then the engine's kill).
func cuWait(ctx context.Context, d cuRunDeps, e computeruse.Engine, s computeruse.RunSpec, progress func()) (int, error) {
	wctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type res struct {
		code int
		err  error
	}
	done := make(chan res, 1)
	go func() {
		out, err := cuEngine(d, e, wctx, "wait", s.ContainerName())
		n, perr := strconv.Atoi(out)
		if err == nil && perr != nil {
			err = perr
		}
		done <- res{n, err}
	}()
	tick := time.NewTicker(d.tick)
	defer tick.Stop()
	for {
		select {
		case r := <-done:
			return r.code, r.err
		case <-tick.C:
			progress()
		case <-ctx.Done():
			sctx, c := context.WithTimeout(context.Background(), cuTeardownTimeout)
			_, _ = cuEngine(d, e, sctx, "stop", "-t", "10", s.ContainerName())
			c()
			select {
			case r := <-done:
				return r.code, r.err
			case <-time.After(5 * time.Second):
				return 0, ctx.Err()
			}
		}
	}
}

// cuResult is what the agent's last JSON line says about the task.
type cuResult struct {
	Status    string // the task status the agent reported, "" when none
	Text      string // the final answer or error message, scrubbed and capped
	Succeeded bool   // only the agent's own "succeeded" status counts
}

// cuAnswer reads the agent's last JSON line ({"ok":..., "data":{"status","final",...}}
// or {"ok":false,"error":{...}}, NVIDIA/NOCA agent/src/noca_agent/cli.py and
// store.read_task) out of its logs. Only status "succeeded" is success: a run can
// return ok with waiting_approval, paused or another state. Output that is not
// that shape is shown but never counts. The text is scrubbed of the run's
// credentials, stripped of control characters and capped before it is shown.
func cuAnswer(logs string, secrets ...string) cuResult {
	line := ""
	for _, l := range strings.Split(logs, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "{") {
			line = l
		}
	}
	var out cuResult
	var env struct {
		OK   bool `json:"ok"`
		Data *struct {
			Status string          `json:"status"`
			Final  json.RawMessage `json:"final"`
		} `json:"data"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	text := line
	if line != "" && json.Unmarshal([]byte(line), &env) == nil {
		switch {
		case env.Error != nil:
			text = env.Error.Message
		case env.Data != nil:
			out.Status = env.Data.Status
			text = string(env.Data.Final)
			if text == "null" {
				text = ""
			}
			out.Succeeded = env.OK && out.Status == "succeeded"
		}
	}
	for _, s := range secrets {
		if s != "" {
			text = strings.ReplaceAll(text, s, "[redacted]")
			out.Status = strings.ReplaceAll(out.Status, s, "[redacted]")
		}
	}
	text = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' || r == 0x7f {
			return -1
		}
		return r
	}, text)
	if r := []rune(text); len(r) > cuAnswerCap {
		text = string(r[:cuAnswerCap]) + "..."
	}
	out.Text = text
	return out
}

// cuPrompter reads operator answers from one persistent line reader, so a
// timed-out prompt never leaves a second reader racing for the next line. Each
// line carries the time it was read: one typed before the question was shown
// (type-ahead, or a late answer to an earlier question) is discarded, never
// taken as the answer.
type cuPrompter struct {
	ctx   context.Context
	out   io.Writer
	lines chan cuLine
}

type cuLine struct {
	text string
	at   time.Time
}

func newCUPrompter(ctx context.Context, in io.Reader, out io.Writer) *cuPrompter {
	p := &cuPrompter{ctx: ctx, out: out, lines: make(chan cuLine)}
	go func() {
		sc := bufio.NewScanner(in)
		for sc.Scan() {
			select {
			case p.lines <- cuLine{sc.Text(), time.Now()}:
			case <-ctx.Done():
				return
			}
		}
		close(p.lines)
	}()
	return p
}

// ask returns true only for an explicit y or yes typed after the question was
// shown. End of input, a timeout or a cancelled run is a no.
func (p *cuPrompter) ask(question string) bool {
	fmt.Fprintf(p.out, "\n%s [y/N] ", question)
	asked := time.Now()
	t := time.NewTimer(cuPromptTimeout)
	defer t.Stop()
	for {
		select {
		case l, ok := <-p.lines:
			if !ok {
				fmt.Fprintln(p.out)
				return false
			}
			if l.at.Before(asked) {
				continue
			}
			a := strings.ToLower(strings.TrimSpace(l.text))
			return a == "y" || a == "yes"
		case <-t.C:
			fmt.Fprintln(p.out)
			return false
		case <-p.ctx.Done():
			fmt.Fprintln(p.out)
			return false
		}
	}
}

// cuApprover is the pause the controller face lacks: it answers the face's
// approval_required before the face does. A request that does not carry the run's
// stand-in credential never prompts, and the prompt names only service, method and
// path, never a body or a query. A "no" is passed on with no window open, so the
// face refuses the call and the refusal reaches the ledger.
type cuApprover struct {
	face *computeruse.ControllerFace
	now  func() time.Time
	ask  func(string) bool

	mu    sync.Mutex
	until time.Time
	n     int
}

func (a *cuApprover) wrap(next http.Handler) http.Handler {
	cred := []byte(a.face.Credential())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") && subtle.ConstantTimeCompare([]byte(auth[len("Bearer "):]), cred) == 1 {
			service, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
			if class, ok := computeruse.ClassifyRoute(service, r.Method, "/"+path); ok && class == computeruse.ClassAct {
				a.decide(service, r.Method, "/"+path)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *cuApprover) decide(service, method, path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.now().Before(a.until) {
		return
	}
	q := fmt.Sprintf("The agent wants to act on the guest (%s %s %s). Allow act-class calls for %d minutes?",
		service, method, strconv.Quote(path), int(computeruse.ApprovalWindowTTL/time.Minute))
	if a.ask(q) {
		a.n++
		if a.face.OpenApprovalWindow("op-"+strconv.Itoa(a.n)) == nil {
			a.until = a.now().Add(computeruse.ApprovalWindowTTL)
			return
		}
	}
	a.until = time.Time{}
	a.face.CloseApprovalWindow()
}

// cuHypervisorAddrs returns the addresses of the saved Proxmox API host, which
// the controller face must never dial. No saved config means none. A host that
// is configured but cannot be resolved refuses the run: the face would
// otherwise be unable to refuse it.
func cuHypervisorAddrs(ctx context.Context, configDir string) ([]netip.Addr, error) {
	cfg, err := proxmox.LoadConfig(configDir)
	if err != nil {
		return nil, errors.New("the saved Proxmox settings are unreadable, so the hypervisor address cannot be excluded")
	}
	if cfg == nil || cfg.BaseURL == "" {
		return nil, nil
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("the saved Proxmox address is not a valid URL, so the hypervisor address cannot be excluded")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		return []netip.Addr{ip.Unmap()}, nil
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(rctx, "ip", u.Hostname())
	if err != nil || len(ips) == 0 {
		return nil, errors.New("the saved Proxmox host does not resolve, so the hypervisor address cannot be excluded")
	}
	for i := range ips {
		ips[i] = ips[i].Unmap()
	}
	return ips, nil
}
