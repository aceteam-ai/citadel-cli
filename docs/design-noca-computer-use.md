# Design: NOCA computer-use runtime (#1214 S7)

Design of record for slice S7 of #1214. Design only: nothing here was built, pulled or run. Upstream facts come from the NOCA v0.0.2 docs; Citadel facts come from `origin/main` and cite real paths. Items marked "builder check" must be confirmed by the first slice that depends on them.

### 1. Premise correction

The slice note is right about what NOCA is. Six points in the ask do not match the code or the upstream docs, and they shape the design:

1. **"Viewing reuses the existing VNC/console path" is not available yet.** The guest console (#1601) is design only: `docs/vm-console-proxy.md` says "No code ships with this document", there are no `VM_CONSOLE` handlers and no RFB client in the tree. The existing `VNC_*` jobs and `internal/desktop` act on the node's own display, not a guest. Live viewing of a guest is a dependency, not something to lean on.
2. **"Cloned per task by the existing Proxmox clone ops" needs three additions.** `proxmox.Provisioner` (`internal/proxmox/provisioner.go`) clones one configured `TemplateVMID`, sizes it, injects a mesh authkey through a cloud-init snippet and starts it. It has no template selection, no way to deliver per-clone secrets other than that snippet, and `InstanceStatus` carries no guest address. Snippet delivery also assumes the node runs on the hypervisor host or has its snippets directory mounted, while #1601 fixed that the hypervisor is not a Citadel node. See open decision 5.
3. **A container on the node cannot reach the gateway `/v1` today.** The gateway binds loopback by default (`cmd.defaultGatewayBind`) and `gateway.v1AuthMiddleware` (`internal/gateway/v1_auth.go`) admits only a loopback `RemoteAddr` or a verified same-owner mesh peer. A bridge container is neither. Widening that gate or adding a LAN bind is not proposed.
4. **`vm add` and its SSH password are not needed.** Upstream states that with the current packages a Linux operator's protected VM store cannot complete managed controller deployment to a Linux target, and that standalone controllers take a TLS certificate, key and a bearer-token file directly (`controllers/docs/deployment.md`). A template with controllers preinstalled the standalone way removes SSH from the design completely.
5. **NOCA is not a compose module and does not need a host port.** The agent image has "no background server, exposed port, Docker socket or bundled target desktop" (upstream `agent/docs/container.md`). Every `noca-agent` command is a foreground process that prints one JSON object, with task state in SQLite. The `claudecode` recipe (a long-running wrapper on a loopback port from `services/ports.go`) is the wrong shape. S7 is a job that runs a container per command.
6. **Local-model quality is unknown, and the gateway has limits that matter to an agent loop.** The agent needs tool calls and image input on the chat-completions wire. Tool calls pass through `llm_inference` and the gateway chat route; image input depends on the engine and model. The gateway `http.Server` has a 120 s `WriteTimeout` per response, and a cold model answers 503 `model_warming`.

### 2. Current state: lean on vs build

| Area | Exists (lean on) | Must be built |
|---|---|---|
| Guest lifecycle | `INSTANCE_*` jobs (`internal/worker/instance_handler.go`, `cmd/instance_ops.go`): provision, start, stop, suspend (to disk), resume, snapshot to template, destroy, status; per-org pool cap; instance-id guard | named templates, per-clone controller credentials, guest address read-back |
| Model serving | gateway `/v1/chat/completions` with model routing, hotswap fallback and `model_warming` (`internal/gateway/chat_route.go`); tool-call passthrough | a per-run forwarder a container can reach |
| Credential-holding forwarder | `lanegateway.Forwarder` (`internal/lanegateway/forwarder.go`): per-run listener on loopback or a per-run bridge gateway address, stand-in credential, fresh upstream request, model pin through `modelpin`, receipts | it requires a real upstream key and pins one model, so it is a pattern to copy, not a drop-in |
| Sandboxed one-shot containers | `catalog.ContainerRuntime` seam, cap-drop and cgroup preflight in `internal/jobs/app_pod.go`, per-session network plus label-scoped sweep in `internal/platform/cobrowse_container.go`, engine-managed named volumes in `internal/containersession` | the NOCA run spec |
| Own-address refusal | `egressrelay.PolicyDialer` with `OwnAddrFunc`; `browserurl.EgressGuard` | a dial policy for the controller forwarder |
| Local audit chain | `localaudit.Log` (hash chain over RFC 8785 records) | a ledger for controller actions |
| Signed receipts and usage | `aep.BuildSignedWorkReceipt`, fail-closed posture, `internal/usage` typed units | a new closed action, plus the platform verifier accepting it |
| Local-only permission pattern | `vm_console` design decision 4 (enable locally only), `config.LoadPermissionsStrict` | a `computer_use` permission |
| Template build | `packer/` (node image for Proxmox) | a guest desktop template recipe |
| Viewing a guest | nothing shipped (#1601 design) | out of scope here; see section 9 |

### 3. Wrapper architecture

**Option A: run the NOCA CLI plus its OpenShell gateway as a managed node module.**
For: the upstream-supported path, OpenShell's own sandboxing, upstream's router keeps provider keys out of the sandbox.
Against:
- It needs a systemd user manager, a user D-Bus session and an absolute Unix Docker socket handed to a second supervisor. That excludes root system-unit workers, and Docker socket access is root-equivalent on the node.
- It owns its gateway by exact executable, UID, port and database checks and refuses anything ambiguous. Citadel could only wrap it as a black box, with two supervisors for one lifecycle and state split between `~/.noca` and the node config dir.
- It downloads and checksums its own runtime at `gateway start`, exact-pinned to one OpenShell version at a v0.0.x release. Each upgrade is a coordinated bump of a thing we do not control.
- Its credential store wants Secret Service or `systemd-creds --user`, a second secret system beside the node's owner-only files and `nodevault`.
- Its router and sandbox still need a path to the node gateway, so the admission problem in premise 3 remains.
- Managed Linux-to-Linux controller deployment does not work with current packages (premise 4).

**Option B: run `noca-agent` in our own container, pointed straight at the controllers.**
Simple, but `noca-agent` natively holds the controller bearer token and CA in its own process. That breaks the credential requirement, and the container would need a network route to the guest and to `/v1`.

**Option C (recommended): B plus a node-owned per-run broker, and no other network.**
The node runs the upstream agent image (pinned by digest, signature verified when the pin is bumped) as a one-shot container on a per-run internal network whose only reachable peer is a broker inside the Citadel process. The broker has two faces:

```
                    node (citadel work)
  +-----------------------------------------------------------+
  |  COMPUTER_TASK handler                                    |
  |    |  renders agent.toml (read-only), starts container    |
  |    v                                                      |
  |  per-run internal network (no gateway route out)          |
  |  +----------------+        +---------------------------+  |
  |  | noca-agent     | http   | broker, bridge address    |  |
  |  | container      +------->| model face     ---------->+--+--> 127.0.0.1 gateway /v1
  |  | stand-in creds |        | controller face --------->+--+--> guest :8000/:8001/:8002
  |  +----------------+        +---------------------------+  |      TLS pinned, real token
  |   state: named volume        ledger, receipts             |
  +-----------------------------------------------------------+
```

- **Model face.** Accepts the per-run stand-in credential, allows only the models the run declared (one per role), builds a fresh request to the loopback gateway and records a receipt per request. Loopback admission already exists, so the gateway gate is unchanged.
- **Controller face.** Accepts the stand-in credential, forwards only to the one registered guest and its three service ports, verifies the guest's pinned certificate, replaces the credential with the real controller token, classifies each route as observe or act, and writes a ledger record before it forwards.

The agent's config supports this without a fork: each service takes a full URL and a custom auth header, and each role takes its own `base_url` (upstream `agent/docs/configuration.md`). Builder check: that plain `http` service URLs are accepted; if not, the broker serves TLS with a per-run certificate that is unrelated to the guest's.

Why C wins: one supervisor, engine calls through the existing runtime seam, no new host port, no Docker socket in anyone else's hands, and the same choke point solves four problems at once (secrets stay on the node, a container gets a route it otherwise cannot have, the hypervisor is unreachable by construction, and there is a node-side action record that does not depend on NOCA's own trace, which upstream calls diagnostic only).

Builder check for the run-spec slice: a container on an internal network reaching a host listener bound to that network's gateway address is the pattern `lanegateway.Config.Listen` was written for, but no in-tree caller passes a bridge address yet, and rootless Podman networking differs from Docker here. If a runtime cannot provide that route, the run is refused on that runtime; it is never replaced by host networking or a wider bind.

What C gives up: OpenShell's syscall filtering. Upstream documents that the agent "also runs on its own", and its local command guard applies its own restrictions when `OPENSHELL` is unset (builder check: what that guard needs from the container's seccomp profile). The container gets `--cap-drop=ALL`, no-new-privileges, preflighted cpu, memory and pid limits, a read-only root where the image allows, and no network beyond the broker. The agent image ships `ssh` and `sshpass`; with no route they are inert.

No catalog module in aceteam-ai/citadel-services and no `services/ports.go` entry are needed for v1. The pinned image reference lives in citadel-cli beside the other pinned runtime images, and the broker listens on ephemeral ports on the per-run bridge address.

**Alignment with the merged S5/S0/S6 proposal** (`docs/design-sovereign-agent-stack.md`). That document covers coder runtimes on the existing wrapper seam and says not to invent a second job type or install a second inference proxy there. S7 departs from it on both points, on purpose: NOCA has no wrapper server to deliver a turn to, and a container has no admitted path to `/v1`. The departure stays inside that document's rules: the destination is fixed by the node and never supplied in a turn, the stand-in credential is checked and scoped to one run (it is not a dummy bearer), the gateway gate and its bind are unchanged, no raw engine-port fallback is used, and there is no Docker socket, privileged container or host directory mount. Its requirement that the container threat model gets independent acceptance applies to option C and is part of open decision 1.

### 4. Guest side

**Target record (node-local).** A target is `{alias, address, service ports, pinned leaf SHA-256, token file}` under `<node config dir>/computer-use/`, owner-only, loaded strictly, refused when group or other can read it or another user owns it (same rule as the #1601 token decision). The address never comes from a job payload or from the agent.

**Linux template** (recipe in `packer/`, built by the operator):
- Ubuntu 24.04, Xfce on X11 (not Wayland), AT-SPI 2 with GObject bindings, Chromium, `/bin/bash`.
- A dedicated non-admin desktop user with autologin, screen lock, blanking and suspend disabled.
- NOCA controllers for the guest architecture, downloaded at template build time and checked against the upstream signed manifest, started as that user's session service after the desktop is up (upstream `run_executables.sh` attaches to the existing session bus).
- No credentials baked in. First boot reads the token file and the TLS certificate and key from files written by cloud-init, and the controllers refuse to start without them.
- Guest firewall: 8000 to 8002 accepted only from the node's address. No SSH password login. No noVNC requirement.
- The controller version is recorded in the template and must be in the set the pinned agent image supports. Builder check: upstream documents `/health/live` and `/health/ready` on the computer service; whether a service reports its version over HTTP is not confirmed. If it does not, the template writes the version into the target record at registration.

**Per-clone credentials.** The node generates a token and a key pair per clone, writes them into the clone's cloud-init snippet through the existing `SnippetStore` path, and stores the token plus the leaf fingerprint in the target record. Pinning the exact leaf avoids any dependency on the guest's address appearing in a certificate. Nothing goes through the platform or a job payload. The snippet holds the token and key at rest on the hypervisor's snippets storage until the instance is destroyed, as the mesh authkey does today; whoever administers the hypervisor already controls the guest disk, so this adds no new reader. The node keeps the token and the fingerprint, not the key.

**Guests only, never the hypervisor.** The controller face dials one address. Its dial policy refuses the node's own addresses, loopback, the configured Proxmox API host from `proxmox.json`, and anything other than the three registered ports. The terminal controller runs as the guest's desktop user inside the guest. The agent never receives a Proxmox credential, and `INSTANCE_*` jobs stay a separate platform-driven path.

**Guest network.** The guest should sit on a bridge or VLAN that cannot reach the hypervisor management address or the operator's LAN. In v1 this is an operator requirement stated in the template doc and checked where the node can check it. Guest internet egress is open decision 3.

**Windows guest.** The controllers need a logged-in, unlocked interactive session, never Session 0. A Windows target therefore needs: autologon of a dedicated standard user, controllers launched by an interactive scheduled task for that user at logon, lock screen and sleep disabled, and awareness that a remote-desktop disconnect can remove the display. `renderCloudInit` is Linux-only (it runs a shell installer), so Windows clones are not supported by the current provisioner. Recommendation: Windows is a registered, operator-prepared target only in this epic; clone-per-task for Windows is deferred.

### 5. Model routing

- Every role (`planner`, `computer_use`, `browser_use`, `terminal_use`, `vision`) gets `base_url` = the broker's model face. The job names a model per role, defaulting to one model for all roles.
- The model face checks the requested model against the run's allowed set with `modelpin.Requested` and forwards to `http://127.0.0.1:<gateway port>/v1/chat/completions`. If the gateway is not running the run is refused before any container starts.
- A loopback caller is not metered by `admitMeshChat`. Usage for a run therefore comes from the model face's own receipts (requests, status, token counts read from the engine's `usage` block), attached to the job result.
- Per-role split: allowed only when preflight shows every named model is served by a running engine at the same time. A split that needs a swap on each turn would hit the hotswap residency and swap-rate rules and is refused with a clear reason. A big planner plus a small executor is therefore a two-engine, enough-VRAM configuration, not a default.
- Warm-up: before the container starts, the handler sends one minimal request per distinct model through the gateway and waits (bounded) for `model_warming` to clear. During the run the model face absorbs a `model_warming` 503 by waiting for `Retry-After` up to a bound, because NOCA's own retry window is 120 s and a cold load can exceed it.
- The 120 s gateway `WriteTimeout` cuts a long response. The rendered config sets `max_output_tokens` per role conservatively. Builder check: whether typical planner responses on the target model fit; if not, a follow-up issue decides between a per-route timeout and a direct engine dial.
- Hosted models are not configured. The acceptance run must use a model served by the node.

### 6. Credentials and trust

| Secret | Where it lives | Who never sees it |
|---|---|---|
| Controller bearer token | node target record (owner-only file) and the guest; for a clone also the cloud-init snippet on hypervisor storage until the instance is destroyed | sandbox, platform, job payloads, logs |
| Guest TLS key | registered target: guest only. Clone: generated on the node, written once to the snippet (at rest on hypervisor storage until destroy) and to the guest; the node keeps no copy | sandbox, platform, job payloads, logs |
| Guest leaf fingerprint | node target record | not secret |
| SSH password | does not exist in this design | all |
| Per-run stand-in credential | sandbox env and broker memory | useless off the per-run network, dies with the run |
| Model provider keys | none (local model through loopback) | all |

Sandbox egress: none. The per-run network is internal, the broker is the only peer, and the broker forwards to exactly two destinations. MCP servers and the parser, which NOCA can also call, are left unconfigured for v1 (no MCP registry is passed and the parser stays at its default; builder check that both are off by default). File transfer between sandbox and guest goes only through the controller face.

Gate order for the job, fail closed at each step: per-node stream and matching payload node id; local `computer_use` permission (default off, turned on only by a local command, remote config may only turn it off); node passcode with the desktop gate's semantics and the shared throttle; target alias on the node's allowlist; one active task per target. The job type is refused under setup posture and is not on the HPC positive list.

### 7. Audit and approvals

**Three approval modes per task**, chosen by a human on the platform and carried in the job:
- `observe`: the controller face forwards only observe-class routes. Useful for readiness checks and screenshots.
- `ask` (default): the agent runs without `--approve-tools`. NOCA pauses before any action that could change the target and emits a request with an id. The handler reports stage `waiting_approval` with the request id, tool name and a bounded argument summary (typed text omitted). The platform shows it on the existing approvals surface. The decision returns as a `respond` job, then `resume`. NOCA binds each approval to the exact call. As a coarser backstop that does not trust the agent process, the controller face forwards act-class routes only while a node-recorded approval window for that task is open: each `respond` with an approve decision opens it for 15 minutes (the #1601 precedent). The window is not the approval; it only bounds what a misbehaving agent process could do between human decisions.
- `auto`: `--approve-tools` for one task. File overwrites still ask (upstream behavior). The node window is open for the life of that task and closes at its terminal state.

An agent must not be able to approve its own actions. That rule is enforced platform-side (the approval tools answer only to a human session); the node records which mode and which request id each act-class call rode on.

**Secrets.** Agents never type secrets. When a task needs a login, NOCA's "ask a question" path pauses the task; the answer field is not for passwords, because an answer enters model context and the trace. A human completes the login in the guest. Until live viewing exists that means the operator's own console access.

**Two records, bound together:**
- NOCA's event log (`events --after N`) is the diagnostic trace: plans, model exchanges, tool starts and results, screenshot artifact paths. It stays in the state volume.
- The node ledger is the authority: one hash-chained record per controller call (time, service, method, route, class, status, body hash, never the body), written before the forward. If the write fails the call is refused.

**Signed receipt.** On every terminal outcome the handler signs a work receipt with a new closed action `computer_task`. `input_sha256` is the hash of a binding object (node, job, stream organization, target id, task id, query hash, role to model map, agent image digest, controller version, approval mode). `output_sha256` covers the final status, the assessor outcome and the ledger head hash. Posture follows dispatched work receipts: preflight the signer, fail closed. `BuildSignedWorkReceipt` rejects unknown actions, so the platform verifier must accept the new action before the node emits it.

### 8. Pylon fit

A hosted "desktop agent workspace" is three things the node already models or will after these slices: an instance VM from a desktop template, an agent state volume, and a target record.

| Product verb | Mechanism |
|---|---|
| Create workspace | `INSTANCE_PROVISION` from the named desktop template, target auto-registered |
| Run a task | `COMPUTER_TASK` |
| Sleep | `INSTANCE_SUSPEND` to disk, issued by the platform when no task has run for the idle window |
| Wake | `INSTANCE_RESUME`, then the readiness probe before the next task |
| Fork or save | `INSTANCE_SNAPSHOT` |
| Delete | `INSTANCE_DESTROY`, target record and state volume removed |

Metering hooks, units only, no prices: guest wall time by tier (already implied by the instance lifecycle), model requests and tokens per role from the model face receipts, controller actions from the ledger count, task wall seconds. All ride the job's `usage` object into `internal/usage`. Sovereignty story is unchanged: the customer's node signs the receipts, the model is local, screenshots stay on the node unless requested.

### 9. States and failure modes

Task states: `preflight`, `running`, `waiting_approval`, `waiting_answer`, `paused`, `stopped`, `completed`, `failed`.

| Condition | Detection | Behavior |
|---|---|---|
| Permission off, target unknown, wrong stream | gates | terminal refusal, no container, not retried |
| Target busy | per-target lock | refusal `target_busy` |
| Gateway not running | preflight dial | refusal `gateway_unavailable` |
| Model not served, or lacks tool calls or image input | preflight list, then first engine error | refusal `model_not_served`; `model_capability_missing` failure naming the role |
| Model cold | warm-up request | bounded wait, then `model_warming` failure with the ETA; no container started |
| Model slow or response cut at 120 s | NOCA `model_error` then retries | step fails after NOCA's retry budget; task `failed` with `model_error`; never reported as success |
| Swap thrash on a role split | preflight | refusal `models_not_coresident` |
| Agent image absent | inspect of the pinned digest | pulled once before start; pull failure fails the job with that error |
| Limits not enforceable (rootless without delegation) | cgroup preflight | refusal before create |
| Guest not booted or unreachable | controller face connect error in the readiness probe | `guest_unreachable`; for a just-resumed guest, bounded retry first |
| Certificate does not match the pin | TLS verify | `controller_cert_mismatch`, no token sent |
| Token rejected | 401 from controller | `controller_auth_failed` |
| Controller version drift | recorded or reported controller version checked against the supported set for the pinned image | `controller_version_unsupported`; refuse, never guess |
| Desktop session missing (no X display or session bus) | model-free `lite-view` probe fails | `display_not_ready` |
| Display locked, secure desktop, RDP disconnected | screenshot validation error from the probe or mid-task | probe: `display_locked` refusal; mid-task: task `paused` with that reason |
| Browser or terminal service down | per-service readiness | v1 requires all three; refusal names the service |
| Approval not answered | no `respond` job | stays `waiting_approval`; expires to `stopped` after a TTL; never auto-approved |
| Approval window closed mid-step | controller face | act-class call refused; NOCA sees a rejected call (not uncertain) and pauses |
| Budget exhausted | NOCA `substep_budget_exhausted` or request cap | `failed` with that code |
| Outcome of a mutating call unknown | NOCA `uncertain_call_id` | NOCA reconciles on the next run; surfaced in the result |
| Stop requested | platform cancel marker, cooperative | SIGTERM to the agent, grace, then kill; status `stopped`; receipt still signed |
| Worker restart, shutdown, watchdog abandon | context cancel or process death | container loses its only route and exits; state survives in the volume; status `interrupted` on next read |
| Redelivery of a run | delivery count above 1, or task id exists | refused terminally (`task_exists`); only an explicit `resume` continues, the `MEETING_JOIN` precedent |
| Guest suspended or destroyed mid-task | controller face errors | task `paused` with `guest_unreachable` |
| Orphan containers or networks after a crash | owner and purpose labels | swept at worker start, label-scoped, never by name alone |
| Ledger or NOCA audit write fails | write error | action refused; task fails rather than run untraced |
| State volume full | write error | `failed` with `state_storage`; screenshots are the bulk, bounded by retention |

The job is long-session class: always-async lane, long-tier deadline unless the payload carries `timeout_ms`, cooperative stop. `query`, answers and argument summaries are dropped from retained job copies through `jobprivacy`.

### 10. Slices

Each is one coding-agent task under about 300 changed lines. Stacked PRs follow the repo rule (child branches off the parent, retarget before the parent merges).

| # | Repo | Title | Files (new unless noted) | Acceptance | Depends on |
|---|---|---|---|---|---|
| S7.0 | citadel-cli | Land this design as `docs/design-noca-computer-use.md` | docs only | maintainer decisions recorded in the doc | open decisions |
| S7.1 | citadel-cli | Target registry, local permission and readiness check | `internal/computeruse/target.go`, `cmd/computer_use.go`, permission field in `internal/config` (edit) | **Demo:** `citadel computer-use target add` then `target check` against an operator-prepared guest prints readiness for the three services (upstream `/health/ready`) and saves one screenshot, over pinned TLS with the token. Tests with an `httptest` TLS server: wrong pin refused before the token is sent, group-readable token file refused, permission default off | none |
| S7.2 | citadel-cli | Controller action ledger | `internal/computeruse/ledger.go` | hash chain verifies, a torn tail is detected, bodies are never stored, a failed write returns an error the caller must treat as refusal | none |
| S7.3 | citadel-cli | Controller face | `internal/computeruse/controllerface.go` | fake controller tests: stand-in required, real token injected, caller credential dropped, only the registered address and ports dialed, own address and Proxmox host refused, observe and act classification, approval window, ledger record precedes forward | S7.1, S7.2 |
| S7.4 | citadel-cli | Model face | `internal/computeruse/modelface.go` | fake gateway tests: model outside the run's set refused, receipts carry usage, `model_warming` absorbed up to the bound, non-loopback upstream refused at construction | none |
| S7.5 | citadel-cli | Sandbox run spec and agent config renderer | `internal/computeruse/runspec.go`, `render.go` | argv tests through the `ContainerRuntime` seam: internal network, cap drop, limits preflight, named volume, read-only config, digest-pinned image, no host port; rendered config holds only stand-in credentials and broker URLs | S7.3, S7.4 |
| S7.6 | citadel-cli | Local operator command `citadel computer-use run` | `cmd/computer_use_run.go` | **End-to-end acceptance, run by a human on real hardware:** the command completes "open the text editor and save hello.txt containing hello" on a guest VM with every role served by a local model through the node gateway, in `ask` mode, and the ledger shows the act-class calls | S7.5 |
| S7.7 | citadel-cli | `COMPUTER_TASK` job: run, status, stop | `internal/worker/computer_task.go`, classification edits in `internal/worker/deadline.go`, setup posture and HPC lists | fake-ops tests: every gate in order, per-node stream only, redelivery refused, progress stages, cooperative stop, classification tests updated. The S7.6 task repeated as a dispatched job in `auto` mode | S7.6 |
| S7.8 | citadel-cli | `COMPUTER_TASK` approvals: respond, resume, events | `internal/worker/computer_task_approval.go`, `internal/jobprivacy` (edit) | fake-ops tests: `waiting_approval` stage carries the request id and a summary without typed text, approve opens the window, deny does not, events paging is bounded, query and answers absent from retained copies. The S7.6 task as a dispatched job in `ask` mode | S7.7 |
| S7.9 | citadel-cli | Signed `computer_task` receipt and usage units | `internal/aep` (edit), `internal/jobs/work_receipt.go` (edit), handler wiring | golden receipt, fail closed without signer, ledger head bound, `citadel aep verify` passes | S7.7; platform verifier in S7.13 |
| S7.10 | citadel-cli | Linux desktop guest template recipe | `packer/noca-guest-linux/`, `docs/computer-use-guest-template.md` | a template built from the recipe passes `target check` on first boot with injected credentials and refuses to start controllers without them | S7.1 |
| S7.11 | citadel-cli | Named templates and per-clone controller credentials | `internal/proxmox/provisioner.go` (edit), `provision.go` (edit) | fake-client tests: template chosen by name, token and key pair generated on the node, written only to the snippet, never in the job result or logs | S7.10; open decision 5 |
| S7.12 | citadel-cli | Guest address read-back and automatic target registration | `internal/proxmox/client.go` (edit), `internal/worker/instance_handler.go` (edit) | provision registers a target, destroy removes it and the state volume; builder check on the least Proxmox privilege that reads the guest address | S7.11 |
| S7.13 | aceteam | Platform tools and approval surface for `COMPUTER_TASK`; verifier accepts `computer_task` | platform repo, filed as its own issue | a human approves a paused action from the platform; an agent session cannot | S7.8 contract |
| S7.14 | citadel-cli | Windows registered target: doc plus check adjustments | `docs/computer-use-windows-target.md`, small edits | `target check` passes on an operator-prepared Windows guest; locked-session refusal verified | S7.1 |
| S7.15 | citadel-cli | `citadel doctor` checks and orphan sweep | `cmd/doctor_computer_use.go`, sweep in `internal/computeruse` | fake-probe tests; sweep removes only labelled, owned containers and networks | S7.5 |

S7.1 alone is demoable and touches no model and no container. S7.1 to S7.6 give the full local loop on an existing guest with no Proxmox changes. S7.10 to S7.12 are the clone path.

Not in this epic: live viewing of the guest (waits on #1601 or a later guest display forwarder), a guarded egress proxy for guests, MCP tools inside the agent, per-task ephemeral Windows clones, any catalog module in citadel-services.

### 11. Privacy, money, schema

- **User data.** Yes. Task text, model exchanges and screenshots of a desktop are user data. They stay in the node's state volume and the model is local. The job result carries text events and action summaries; screenshots leave the node only through an explicit, bounded `events` request. Retained job copies drop the query and answers. The state volume needs a retention rule (open decision 7).
- **Money.** No price is set here. The design emits units only. Windows guests carry operator-owned licensing. A role split costs a second resident model.
- **Schema.** No database or DDL in citadel-cli. The node adds files under the node config dir and one permission key. Whether the platform tools and grant in S7.13 need DDL is decided in that issue; the recommendation is to reuse the existing approvals and grant tables.

### 12. Decisions (2026-12-23)

1. **Wrapper: option C.** Run the upstream agent image only, as a one-shot container behind the node-owned broker. OpenShell and the NOCA CLI are not used. The container threat model gets its own review before S7.7 makes the runtime remotely dispatchable.
2. **Approval mode:** `ask` by default. `auto` is allowed only when a human selects it for one task. An agent or remote config can never set it.
3. **Guest egress:** public internet only. The hypervisor management address and the operator LAN are unreachable. v1 enforces this through the guest network; a later slice adds a node-run guarded proxy.
4. **Workspace default:** a persistent workspace per user or agent, with sleep and wake. Clone-from-snapshot is an explicit "fresh run" option.
5. **Topology:** the registered-guest path (S7.1 to S7.9) ships first. The existing `INSTANCE_*` snippet constraint is accepted for S7.11 and S7.12, and #1601 is unchanged.
6. **Windows:** registered, operator-prepared targets only. The operator owns licensing, and no Windows template is distributed.
7. **Retention:** screenshots and traces are kept 7 days after a task reaches a terminal state, then swept. Workspaces can pin a task to keep it.
8. **Template distribution:** ship the build recipe only. No prebuilt guest image is published until a release owner exists.
9. **Capability claims:** none for local-model computer use until a small fixed task set has run on a reference node.
