// services/extra_args.go
//
// Per-service llama-server flags (aceteam-ai/citadel-cli#2200, slice of #2171).
// The llamacpp and bonsai compose files render only a fixed command. Serving a
// large MoE GGUF on a single card needs engine flags (-ngl, --n-cpu-moe, -ot,
// ...), so a manifest service may carry an `extra_args:` list that is validated
// here against an allowlist and handed to compose as ONE env var.
//
// Mechanism (the same shape as the #1023 bind hatch and the LLAMACPP_MODEL
// substitution): the compose `command:` ends with
// `${CITADEL_<SVC>_EXTRA_ARGS:-}`, and every Citadel compose-up path normalizes
// that variable through ExtraArgsComposeEnv: a validated manifest value wins,
// and an unset manifest value becomes an explicit empty entry so an ambient
// shell or .env value can never carry unvalidated flags into the engine. Unset,
// the rendered command is token-for-token identical to the pre-#2200 command.
//
// Compose splits the interpolated command string into arguments itself (it is
// not run through a shell), so the validator only admits tokens that survive
// that split unchanged: no whitespace, quotes, backslash, `$`, backtick, `|`,
// `;`, `&`, `<` or `>`. Each manifest list element is therefore exactly one
// argument.
//
// Known gap (#2218): the bonsai service runs a llama.cpp fork that lacks
// several allowlisted flags. The validator cannot track the fork's option
// set, so a flag bonsai does not know is accepted here and the container
// restart-loops instead of being refused up front. A per-engine refusal would
// mean maintaining a second allowlist that mirrors the fork's CLI, so the gap
// is documented rather than refused; when targeting bonsai, prefer flags the
// fork itself documents.
package services

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Compose env var names the llamacpp/bonsai templates reference.
const (
	EnvLlamacppExtraArgs   = "CITADEL_LLAMACPP_EXTRA_ARGS"
	EnvBonsaiExtraArgs     = "CITADEL_BONSAI_EXTRA_ARGS"
	EnvLlamAmpereExtraArgs = "CITADEL_LLAMAMPERE_EXTRA_ARGS"
)

// extraArgsEnv maps each service that honors `extra_args` to its compose var.
// All run the llama-server CLI; every other service refuses the field.
var extraArgsEnv = map[string]string{
	"llamacpp":   EnvLlamacppExtraArgs,
	"bonsai":     EnvBonsaiExtraArgs,
	"llamampere": EnvLlamAmpereExtraArgs,
}

// extraArgsModelRoot is where the engine containers mount the model cache. A
// model, draft model or multimodal projector path must stay under it.
const extraArgsModelRoot = "/models"

const (
	maxExtraArgs      = 32
	maxExtraArgLength = 256
)

// ExtraArgsEnvVarName returns the compose env var a service reads its extra
// args from, and whether the service honors `extra_args` at all.
func ExtraArgsEnvVarName(service string) (string, bool) {
	v, ok := extraArgsEnv[service]
	return v, ok
}

// ExtraArgsServices lists the services that honor `extra_args`, sorted.
func ExtraArgsServices() []string {
	names := make([]string, 0, len(extraArgsEnv))
	for name := range extraArgsEnv {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ComposeConsumesExtraArgs reports whether the service's `command:` in a
// compose file interpolates its extra-args variable. A hand-edited or stale
// materialized file that lacks it would silently ignore the manifest flags, so
// the start paths refuse instead of pretending they applied.
//
// The check is deliberately structural (#2218): only the named service's
// command string (or exec-form list) counts, so a comment, an environment
// mention or another service's interpolation cannot pass the check. Content
// that does not parse as YAML is reported as not consuming it, which the
// strict start paths turn into a refusal naming the file.
func ComposeConsumesExtraArgs(composeContent, service string) bool {
	name, ok := ExtraArgsEnvVarName(service)
	if !ok {
		return false
	}
	var doc struct {
		Services map[string]struct {
			Command any `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeContent), &doc); err != nil {
		return false
	}
	cmd, ok := doc.Services[service]
	if !ok {
		return false
	}
	// A compose interpolation of the variable: ${NAME...} or bare $NAME, cut
	// off at the next character that cannot belong to the name. A longer
	// variable name (${NAME_FOO}) therefore does not match. A `$` preceded by
	// `$` is compose's escape for a literal dollar sign, so `$$NAME` and
	// `$${NAME:-}` are not interpolations and do not match; neither does an
	// unclosed `${NAME (#2218).
	re := regexp.MustCompile(`(?:^|[^$])(?:\$\$)*\$(?:\{` + regexp.QuoteMeta(name) + `(?:\}|:?[-+?][^}]*\})|` + regexp.QuoteMeta(name) + `(?:[^A-Za-z0-9_]|$))`)
	switch c := cmd.Command.(type) {
	case string:
		return re.MatchString(c)
	case []any:
		for _, entry := range c {
			if s, ok := entry.(string); ok && re.MatchString(s) {
				return true
			}
		}
	}
	return false
}

type extraArgKind int

const (
	kindSwitch        extraArgKind = iota // takes no value
	kindInt                               // non-negative integer
	kindGPULayer                          // integer (llama.cpp accepts -1), "auto" or "all"
	kindFlash                             // on, off or auto; the value is required
	kindEnum                              // one of enum
	kindIdent                             // short lowercase identifier
	kindModelPath                         // absolute path under /models
	kindOverride                          // tensor override, CPU target only
	kindModelPathList                     // comma-separated absolute paths under /models
	kindIntOrEnum                         // non-negative integer or one of enum
)

type extraArgSpec struct {
	kind extraArgKind
	enum []string
}

// cacheTypes are the KV cache element types llama-server accepts for
// --cache-type-k/--cache-type-v.
var cacheTypes = []string{"f32", "f16", "bf16", "q8_0", "q4_0", "q4_1", "iq4_nl", "q5_0", "q5_1"}

// extraArgAllowlist is the complete set of flags a manifest may pass. Aliases
// are listed individually so the refusal message can name exactly what the
// operator typed.
var extraArgAllowlist = map[string]extraArgSpec{
	"-ngl":               {kind: kindGPULayer},
	"--n-gpu-layers":     {kind: kindGPULayer},
	"--gpu-layers":       {kind: kindGPULayer},
	"-c":                 {kind: kindInt},
	"--ctx-size":         {kind: kindInt},
	"--jinja":            {kind: kindSwitch},
	"--n-cpu-moe":        {kind: kindInt},
	"-ncmoe":             {kind: kindInt},
	"--cpu-moe":          {kind: kindSwitch},
	"-cmoe":              {kind: kindSwitch},
	"--moe-cache-mib":    {kind: kindInt},
	"-ot":                {kind: kindOverride},
	"--override-tensor":  {kind: kindOverride},
	"-fa":                {kind: kindFlash},
	"--flash-attn":       {kind: kindFlash},
	"--spec-type":        {kind: kindIdent},
	"--spec-draft-n-max": {kind: kindInt},
	"-md":                {kind: kindModelPath},
	"--model-draft":      {kind: kindModelPath},
	"--mmproj":           {kind: kindModelPath},
	"--cache-type-k":     {kind: kindEnum, enum: cacheTypes},
	"-ctk":               {kind: kindEnum, enum: cacheTypes},
	"--cache-type-v":     {kind: kindEnum, enum: cacheTypes},
	"-ctv":               {kind: kindEnum, enum: cacheTypes},
	"--load-mode":        {kind: kindIdent},
}

// extraArgServiceAllowlist adds flags only one service's llama-server build
// has. llamacpp and bonsai would exit on an unknown flag, so these stay out of
// the shared table (citadel-cli#2612). --spec-type and -md are shared already.
var extraArgServiceAllowlist = map[string]map[string]extraArgSpec{
	"llamampere": {
		// Extra GGUF shards, used for the per-layer-embedding side file.
		"--ple":         {kind: kindModelPathList},
		"--preset":      {kind: kindEnum, enum: llamAmperePresets},
		"--moe-ram-mib": {kind: kindIntOrEnum, enum: []string{"off", "auto"}},
		"--moe-cache":   {kind: kindIntOrEnum, enum: []string{"auto", "on", "soft", "off"}},
	},
}

// llamAmperePresets are the card profiles of the pinned llamAmpere build, each
// also accepted with upstream's "-headless" suffix. Recheck on an image bump.
var llamAmperePresets = withHeadless("auto",
	"24dense", "16dense", "12dense", "10dense", "8dense",
	"24ink", "24ink-mu4", "12ink", "10ink", "8ink",
	"16qwen4", "12qwen4", "10qwen4", "8qwen4")

func withHeadless(names ...string) []string {
	out := make([]string, 0, 2*len(names))
	for _, n := range names {
		out = append(out, n, n+"-headless")
	}
	return out
}

// lookupExtraArg returns the spec for flag on service: the shared table, then
// the service's own additions.
func lookupExtraArg(service, flag string) (extraArgSpec, bool) {
	if spec, ok := extraArgAllowlist[flag]; ok {
		return spec, true
	}
	spec, ok := extraArgServiceAllowlist[service][flag]
	return spec, ok
}

// extraArgRefusals names flags that are refused for a reason worth stating,
// rather than the generic "not in the allowlist" message. Anything absent from
// both tables is refused as unknown.
var extraArgRefusals = map[string]string{
	"--host":               "changes the listen address",
	"--port":               "changes the listen port",
	"--path":               "changes the served web root",
	"--api-prefix":         "changes the API route prefix",
	"--api-key":            "changes the API key",
	"--api-key-file":       "changes the API key",
	"--ssl-key-file":       "changes the TLS configuration",
	"--ssl-cert-file":      "changes the TLS configuration",
	"-m":                   "selects a model path (use LLAMACPP_MODEL / LLAMAMPERE_MODEL / BONSAI_MODEL)",
	"--model":              "selects a model path (use LLAMACPP_MODEL / LLAMAMPERE_MODEL / BONSAI_MODEL)",
	"-mu":                  "downloads a model from a URL",
	"--model-url":          "downloads a model from a URL",
	"-hf":                  "downloads a model from the network",
	"-hfr":                 "downloads a model from the network",
	"--hf-repo":            "downloads a model from the network",
	"-hff":                 "downloads a model from the network",
	"--hf-file":            "downloads a model from the network",
	"-hft":                 "supplies a network credential",
	"--hf-token":           "supplies a network credential",
	"--lora":               "loads an adapter file",
	"--lora-scaled":        "loads an adapter file",
	"--control-vector":     "loads a control vector file",
	"--chat-template-file": "reads a file outside the model directory",
	"--grammar-file":       "reads a file outside the model directory",
	"--log-file":           "writes outside the container",
	"--slot-save-path":     "writes outside the model directory",
	"--media-path":         "reads files outside the model directory",
	"--tools":              "enables built-in tools that run code",
	"--webui-config-file":  "reads a file outside the model directory",
	"--ssl":                "changes the TLS configuration",
	"--rpc":                "connects to remote compute hosts",
	"--embedding":          "changes the served API",
	"--embeddings":         "changes the served API",
	"--reranking":          "changes the served API",
	"--rerank":             "changes the served API",
	"-a":                   "changes the served model alias",
	"--alias":              "changes the served model alias",
	"--no-webui":           "changes the served web UI",
	"--webui":              "changes the served web UI",
	"--metrics":            "changes the served API",
	"--props":              "changes the served API",
	"--offline":            "changes network behavior",
	"--system-prompt-file": "reads a file outside the model directory",
	"-sysf":                "reads a file outside the model directory",
	"--draft-model-path":   "selects a model path (use -md / --model-draft under /models)",
	"--mmproj-url":         "downloads a model from a URL",
}

var (
	reUint     = regexp.MustCompile(`^[0-9]{1,12}$`)
	reGPULayer = regexp.MustCompile(`^(-1|[0-9]{1,6}|auto|all)$`)
	reIdent    = regexp.MustCompile(`^[a-z0-9][a-z0-9_+-]{0,47}$`)
	// A tensor-name regex fragment. Deliberately narrow: no backslash, quote,
	// `$`, `|`, `;`, `&`, `<`, `>`, parentheses or `#`, none of which survive
	// compose's command splitting unchanged. `.` already matches the dot a
	// backslash would have escaped; `[0-9]+` expresses layer ranges.
	reTensorPattern = regexp.MustCompile(`^[A-Za-z0-9_.*+?^\[\]-]{1,200}$`)
	reModelPathRune = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)
)

// ValidateExtraArgs checks a manifest `extra_args` list for service and
// returns the arguments to render (the input, unchanged, when valid). It
// refuses:
//   - a service that does not honor `extra_args`;
//   - an empty element, whitespace, quotes or shell metacharacters inside an
//     element (one list element is one argument);
//   - any flag that changes the listen address, port, API key, loads a model
//     from outside /models or from the network, or is otherwise not on the
//     allowlist;
//   - a value of the wrong shape for its flag;
//   - `-ot`/`--override-tensor` with any non-CPU target.
//
// Every error names the offending flag or value.
func ValidateExtraArgs(service string, args []string) ([]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	if _, ok := ExtraArgsEnvVarName(service); !ok {
		return nil, fmt.Errorf("extra_args is not supported for service %q (supported: %s)",
			service, strings.Join(ExtraArgsServices(), ", "))
	}
	if len(args) > maxExtraArgs {
		return nil, fmt.Errorf("extra_args has %d entries; the limit is %d", len(args), maxExtraArgs)
	}
	for _, a := range args {
		if err := checkExtraArgToken(a); err != nil {
			return nil, err
		}
	}
	for i := 0; i < len(args); i++ {
		tok := args[i]
		flag := tok
		if eq := strings.IndexByte(tok, '='); eq > 0 && strings.HasPrefix(tok, "-") {
			// Only the separate `--flag value` form is accepted here. Name a
			// refused flag as refused even when written with `=`.
			if reason, refused := extraArgRefusals[tok[:eq]]; refused {
				return nil, fmt.Errorf("extra_args: flag %s is refused: it %s", tok[:eq], reason)
			}
			return nil, fmt.Errorf("extra_args: entry %q uses the --flag=value form, which is not accepted here; pass the flag and its value as separate list entries", tok)
		}
		if !strings.HasPrefix(flag, "-") {
			return nil, fmt.Errorf("extra_args: unexpected argument %q (expected a flag; pass each flag and its value as separate list entries)", tok)
		}
		if reason, refused := extraArgRefusals[flag]; refused {
			return nil, fmt.Errorf("extra_args: flag %s is refused: it %s", flag, reason)
		}
		spec, ok := lookupExtraArg(service, flag)
		if !ok {
			return nil, fmt.Errorf("extra_args: flag %q is not in the allowlist (allowed: %s)", flag, strings.Join(allowedFlagNames(service), " "))
		}
		if spec.kind == kindSwitch {
			continue
		}
		if i+1 >= len(args) {
			return nil, fmt.Errorf("extra_args: flag %s needs a value", flag)
		}
		i++
		value := args[i]
		if err := checkExtraArgValue(flag, spec, value); err != nil {
			return nil, err
		}
	}
	return args, nil
}

func isFlashValue(v string) bool { return v == "on" || v == "off" || v == "auto" }

func allowedFlagNames(service string) []string {
	names := make([]string, 0, len(extraArgAllowlist))
	for name := range extraArgAllowlist {
		names = append(names, name)
	}
	for name := range extraArgServiceAllowlist[service] {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func checkExtraArgToken(a string) error {
	if a == "" {
		return fmt.Errorf("extra_args: empty entry")
	}
	if len(a) > maxExtraArgLength {
		return fmt.Errorf("extra_args: entry is longer than %d characters", maxExtraArgLength)
	}
	for _, r := range a {
		switch {
		case r <= ' ' || r == 0x7f:
			return fmt.Errorf("extra_args: entry %q contains whitespace or a control character; each list entry must be exactly one argument", a)
		case strings.ContainsRune("'\"`\\$|;&<>#!{}~", r):
			return fmt.Errorf("extra_args: entry %q contains the character %q, which is not allowed", a, r)
		}
	}
	return nil
}

func checkExtraArgValue(flag string, spec extraArgSpec, v string) error {
	bad := func(want string) error {
		return fmt.Errorf("extra_args: flag %s has invalid value %q (expected %s)", flag, v, want)
	}
	switch spec.kind {
	case kindInt:
		if !reUint.MatchString(v) {
			return bad("a non-negative integer")
		}
	case kindGPULayer:
		if !reGPULayer.MatchString(v) {
			return bad("an integer, auto or all")
		}
	case kindFlash:
		if !isFlashValue(v) {
			return bad("on, off or auto")
		}
	case kindEnum:
		for _, e := range spec.enum {
			if v == e {
				return nil
			}
		}
		return bad(strings.Join(spec.enum, ", "))
	case kindIdent:
		// llama.cpp accepts comma-separated lists for identifier flags
		// (--spec-type draft-mtp,draft-eagle) and `+`-joined modes for others
		// (--load-mode mmap+mlock) (#2218). Every comma-separated element must
		// still be a lowercase identifier on its own, so a dangling or doubled
		// comma is refused.
		for _, part := range strings.Split(v, ",") {
			if !reIdent.MatchString(part) {
				return bad("a lowercase identifier such as draft-mtp or mmap (comma-separated lists allowed)")
			}
		}
	case kindModelPath:
		return checkModelPath(flag, v)
	case kindModelPathList:
		for _, p := range strings.Split(v, ",") {
			if err := checkModelPath(flag, p); err != nil {
				return err
			}
		}
	case kindIntOrEnum:
		if !reUint.MatchString(v) && !slices.Contains(spec.enum, v) {
			return bad("a non-negative integer, " + strings.Join(spec.enum, ", "))
		}
	case kindOverride:
		return checkTensorOverride(flag, v)
	}
	return nil
}

// checkModelPath requires an absolute, already-clean path strictly under
// /models, the only host directory the engine container mounts.
func checkModelPath(flag, v string) error {
	if !reModelPathRune.MatchString(v) {
		return fmt.Errorf("extra_args: flag %s path %q contains characters outside A-Za-z0-9._/+-", flag, v)
	}
	if !strings.HasPrefix(v, extraArgsModelRoot+"/") || path.Clean(v) != v || v == extraArgsModelRoot+"/" {
		return fmt.Errorf("extra_args: flag %s path %q must be a normalized file path under %s/", flag, v, extraArgsModelRoot)
	}
	return nil
}

// checkTensorOverride accepts a comma-separated list of `<pattern>=CPU`
// entries. A non-CPU buffer type would let a manifest move weights onto a
// device the operator did not size the node for, so only the CPU target is
// allowed.
func checkTensorOverride(flag, v string) error {
	for _, entry := range strings.Split(v, ",") {
		pattern, target, ok := strings.Cut(entry, "=")
		if !ok || pattern == "" {
			return fmt.Errorf("extra_args: flag %s entry %q must look like <tensor-pattern>=CPU", flag, entry)
		}
		if target != "CPU" {
			return fmt.Errorf("extra_args: flag %s entry %q targets %q; only the CPU target is allowed", flag, entry, target)
		}
		if strings.HasPrefix(pattern, "-") || !reTensorPattern.MatchString(pattern) {
			return fmt.Errorf("extra_args: flag %s pattern %q must not start with - and may only contain letters, digits and _ . * + ? ^ [ ] -", flag, pattern)
		}
	}
	return nil
}

// ExtraArgsComposeEnv returns env with exactly one effective
// CITADEL_<SVC>_EXTRA_ARGS entry at the end for a service that honors
// `extra_args`, after removing every inherited duplicate: the validated,
// space-joined manifest value, or an explicit empty value when the manifest
// field is unset. It does not mutate env.
//
// An invalid value returns the same safe, explicit-empty environment plus an
// error: strict callers refuse the start, best-effort callers log the error and
// proceed, and in neither case can an ambient value reach the engine.
//
// For a service that does not honor the field, env is returned unchanged, with
// an error only when the manifest nevertheless sets extra_args.
func ExtraArgsComposeEnv(env []string, service string, args []string) ([]string, error) {
	name, ok := ExtraArgsEnvVarName(service)
	if !ok {
		_, err := ValidateExtraArgs(service, args)
		return env, err
	}
	value := ""
	valid, err := ValidateExtraArgs(service, args)
	if err == nil {
		value = strings.Join(valid, " ")
	}
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if key != name {
			out = append(out, entry)
		}
	}
	return append(out, name+"="+value), err
}

// EffectiveExtraArgs renders the args an operator surface should display for a
// service: the joined list when the service honors the field and the list is
// valid, "" otherwise.
func EffectiveExtraArgs(service string, args []string) string {
	valid, err := ValidateExtraArgs(service, args)
	if err != nil || len(valid) == 0 {
		return ""
	}
	return strings.Join(valid, " ")
}
