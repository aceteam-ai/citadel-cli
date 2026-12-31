# browser-steps (proposed job-template builtin, citadel-cli#1847)

`browser-steps` is a proposed RUN_JOB_TEMPLATE builtin that drives a headless
browser through a declarative step list, so a flow can run an end-to-end test
of a hosted AceTeam app without an agent driving co-browse step by step.

## What exists

`internal/browsersteps` owns the v1 step-list contract. It is pure and is not
registered as a builtin, so no node runs it yet.

- `browsersteps.Parse` decodes the document `{"version":1,"profile":"throwaway","steps":[...]}`
  through `jobs.DecodeTemplateJSON` (duplicate keys, trailing JSON and lone
  surrogates refused) and checks exact keys per action. Case aliases and
  unknown keys are refused, never ignored.
- Actions are a closed set: `goto` (`url`), `click` (`selector`), `type`
  (`selector`, `text`), `select` (`selector`, `value`), `check` (`selector`,
  `checked`), `wait_for` (`selector`), `extract` (`selector`, `name`),
  `screenshot` (`name`) and `assert_text` (`selector`, `text`). Every step
  carries `timeout_ms`. No action runs page script or a shell command.
- Bounds are constants in `plan.go`: step count, selector, text and URL length,
  per-step and total timeout, screenshot count. `extract` and `screenshot`
  names are unique lowercase tokens, safe to use as output file names.
- The first step is a `goto`. Every `goto` URL must pass the egress allowlist.
- Credentials never ride in a step list. `type` into a selector that names a
  credential field (password, token, one-time code and similar) is refused at
  parse time. This is only the static half: the runner must also refuse to
  type into any password input at run time, since a selector need not name
  the field it matches.
- `browsersteps.Allowlist` is fixed per template version (`V1Hosts`, which is
  `aceteam.ai` and the names below it) and is never read from the step list.
  `Permits` takes https only, the default port, no user information and no IP
  address in any browser spelling. `PermitsHost` is the per-request check an
  egress proxy applies.

## Not built yet

- The runner: a headless browser launched with the existing co-browse
  hardening (sign-in and sync disabled, unattended dialog policy), behind an
  egress proxy that applies `Allowlist.PermitsHost` to every request,
  redirects and subresources included.
- Registration as an approved builtin, with its input and output schemas.
- Output: per-step results, `extract` values, screenshots as node-local files
  under the attempt `out` root, and a pass/fail summary.
- The persistent co-browse profile, unlocked through the PIN-at-approval path.
  `Parse` refuses every profile but `throwaway` until that path exists.
- A capacity signal so the platform can avoid placing a browser test on the
  node that serves the app's inference.
