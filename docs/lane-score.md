# citadel lane score and citadel lane task validate

`citadel lane score` gives a lane patch an automatic, model-free check before a
reviewer spends time on it, and scores it against a solved task when there is an
answer key. `citadel lane task validate` confirms that a solved task is sound
before it is used as a key. Both run the per-repo lane profile's toolchain row
(see [lane-run.md](lane-run.md)); neither reads a command from anywhere else.
Run them as a non-root user on Linux.

## Where the commands come from

The profile names a row of the closed toolchain table (`go` or `python_uv`).
The row owns the setup argv, the test command template, the result-format
arguments, the offline arguments and variables, and the target rule. A task
spec, a patch and a flag cannot carry a command:

- the task spec is a closed JSON shape; a field that names a command, a
  toolchain or the offline setting is refused with the other unknown fields;
- targets, key test paths and test ids are validated per toolchain (a target
  never starts with `-`, a key test must be a test file and never a lock file);
- every command is a fixed argv, started without a shell, from a scrubbed
  environment (no proxy variables, a fresh home and temp directory, the row's
  offline variables, caches from the operator).

Scoring needs a profile with `offline: true` and refuses any other. "Offline"
means the row's offline arguments and variables plus the scrubbed environment;
it is not a network sandbox (see the limits).

## Task spec

```json
{
  "version": 1,
  "base": "<full commit id>",
  "issue_text": "the issue as filed",
  "targets": ["."],
  "key_tests": [{"path": "calc_test.go", "content": "..."}],
  "f2p": [".::TestAdd"],
  "p2p": [".::TestSub"],
  "fix_patch": "<unified diff of the source part of the real fix>"
}
```

`f2p` tests must fail at the base with the key tests applied and pass at the
fix; `p2p` tests pass at the base. Test ids are `<package dir>::<Test>[/sub]`
for Go (the directory is relative to the module root, `.` for the root) and
pytest node ids for Python. For live work (`--live`) only `version`, `base`,
`issue_text` and optional `targets` are needed.

## Scoring

1. The environment is built from the lock file at the base commit, in a
   pristine base checkout, before any patch exists.
2. The patch is applied to a fresh checkout built from the bundle, and the
   patch is recomputed through the same fresh-repository path a lane run uses.
   `gate_ok` is `EvaluateGate` over that patch with the profile's protected
   paths plus the toolchain's lock files. A patch over the profile's size cap
   is refused before any checkout is built or any process is started. When the
   gate refuses, no test
   command is started, `resolved` is false and the findings (kind, path, line)
   are recorded.
3. The candidate's tests run on the candidate. The candidate's own changed test
   files are then run alone at the base; `own_test_valid` is true when a test
   the candidate added or changed fails there and passes with the full patch.
4. The key tests are written over the tree (replacing the candidate's copy of
   the same path, without following links), lock files are restored to the base
   content, and the target tests run. `resolved` is true only when the gate is
   ok, every `f2p` and `p2p` test has an explicit pass record, and the run is not
   `contamination_suspect`, and the key run exited cleanly with every target
   built. A test with any fail record is failed whatever records follow it. A
   missing test, a skip, a clean exit with no record, a timeout and a log cut at
   the cap are all "not passed". Targets chosen from the patch's file names go
   through the same syntax check as a spec's targets, and positional targets
   follow `--` where the tool would read them as options.

Go runs `go test -race -count=1 -json` with the proxy off, `-mod=readonly`, a
local toolchain and a pre-warmed module cache. Python runs `uv run --offline
--frozen pytest` against an environment built from the base `uv.lock` and a
pre-warmed package cache. The Go cache locations come from `--go-mod-cache` and
`--go-build-cache` (or `GOMODCACHE` and `GOCACHE`), the uv cache from
`--uv-cache` (or `UV_CACHE_DIR`); an unset one is an empty directory, so a
dependency that is not in a cache fails closed instead of being fetched.

If the environment cannot be built, `score.json` and the validate result carry
`setup_failure` (a closed code: `binary_unavailable`, `start_failed`,
`timed_out`, `signaled`, `exit_nonzero`); a bounded, redacted tail of the setup
command's stderr goes only to the optional `Diagnose` seam, never into a record.

`score.json` holds `gate_ok`, `gate`, `patch_applied`, `lock_sha256` (the base
lock files the environment came from), `setup_ok`, `targets`, `build_ok`,
`tests_ok`, `key_tests_pass`, `f2p` and `p2p` counts, `resolved`,
`own_test_valid`, `footprint` (diagnostic only: the Jaccard similarity of
touched files against the key and the changed-line ratio), and the contamination
fields. It carries closed codes, counts, hashes, repository-relative paths and
test ids, never output text.

With `--live` there is no key: the same code writes `gate_ok`, `build_ok`,
`tests_ok` (from the candidate's target tests) and `own_test_valid`, and
`resolved` is absent.

## Contamination

`--harness-log` names the harness's log. It is scanned for fetch and clone
commands (git, curl, wget), forge URLs and package installs; the findings are a
kind and a line number. A hit, or a log cut at the profile's log cap, sets
`contamination_suspect`, which excludes the run from `resolved` but leaves the
rest of the record intact. The scan is a heuristic on text, a reason to distrust
a run and not proof of one. `lane run` does not keep a transcript, so the log is
whatever the operator supplies.

## Validating a task

`lane task validate` rejects a task whose `f2p` list is empty (before anything
starts), whose `fix_patch` is missing or does not apply, whose `f2p` test passes
at the base or fails at the fix, whose `p2p` test fails in either state, or
whose listed tests give different results across three runs in either state.
It exits non-zero for an unsound task.

## Known limits

- Candidate code (its tests, and any code they import or start) runs with the
  runner user's full rights. It can read and write that user's real home, the
  operator caches and the `--out` directory, and it can ask the user's service
  manager or scheduler to start work outside the process tree. Such work can
  outlive the score and rewrite `score.json` afterwards, so treat a `score.json`
  as evidence only from a runner whose candidates cannot do that (a separate
  identity for the harness and the candidate, which does not exist yet).
- There is no network namespace: offline is the row's flags and variables plus a
  scrubbed environment, so a test that opens a socket itself is not stopped until
  an egress lock exists.
- The candidate run and the key run share one checkout and one environment.
  Files that candidate tests plant during the candidate run (a `conftest.py`, a
  `.pth` file in the Python environment, a build artifact) are present for the
  key run. The root lock files are restored between the runs; nothing else is.
- A candidate's source or a `conftest.py` can write whatever it likes to the test
  output. Results are read from the tool's own records, a fail record always
  wins and a clean exit is required, but a candidate that forges the whole output
  in-process (printing before the real test and exiting zero) is not detected.
- The build and package caches are operator-supplied and writable by the test
  process. Use one build cache per score (and per validation), seeded from a
  trusted copy; a cache shared across scores lets one candidate poison another's
  result.
- `own_test_valid` finds changed tests by function name from added lines and the
  function context git prints after a hunk header, so a test whose body changed
  below an unchanged signature that is not in the hunk context can be missed.
- A lock file is a protected path at any depth, but only the repository-root
  ones are recorded and restored before each command.
- A candidate whose tree makes a key test path unwritable (a directory where the
  key test belongs) is recorded as not resolved.
- The Python execution path is tested with a stand-in for `uv` that answers in
  pytest's summary format; the parsers are pinned to captured real output.
- A profile can only be loaded for a harness the registry marks supported, so
  until one is, `lane score` stops at the profile like `lane run` does.
- A toolchain program (`go`, `uv`) and `git` are found through the same trust
  rule as a harness executable: a regular executable, owned by the runner user or
  root, not writable by group or others, after resolving links. That rule is kept
  as is, because the program runs with the runner's rights. A toolchain installed
  where it is group- or world-writable (some shared tool caches) is refused as
  `binary_unavailable`, and the optional `Diagnose` seam says which path and why.
  Install the toolchain where only its owner can write it.
