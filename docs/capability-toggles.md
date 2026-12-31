# Capability Toggles

Citadel node capabilities are **config toggles**, but they come in two postures
depending on risk:

- **Default-ON (opt-out)** — low-stakes capabilities (meeting notetaker,
  telemetry, keep-awake, services/ssh/provision). A node that *can* do the thing
  advertises it and registers the handler out of the box; the operator may **opt
  out** from the Control Center, and the platform may set the same value
  programmatically via `APPLY_DEVICE_CONFIG`.
- **Default-OFF (opt-in) + passcode** — sensitive remote-access surfaces
  (**console/terminal**, **screen/VNC/desktop**, **file hosting/browsing**, and
  **shell**). A freshly joined node does **not** expose these: it neither
  advertises them nor serves the corresponding jobs until the operator explicitly
  enables each one, and even then a **per-node passcode** gates actual access.

The default-ON pattern mirrors the opt-out model used for anonymous telemetry
(`internal/config/telemetry.go`) and the meeting capability
(`internal/config/meeting.go`). The rest of this doc first describes that pattern,
then the sensitive default-OFF + passcode posture (aceteam#6524) and **why they
differ**.

## The default-ON (opt-out) pattern

Each capability toggle is a small per-concern config file in
`platform.ConfigDir()` with a default-true value, following the
Telemetry/Meeting shape:

- **Config** (`internal/config/<cap>.go`): a struct with one bool, a
  `Default<Cap>()` returning **enabled**, and `Load<Cap>` / `Save<Cap>`. Absent
  file or absent key falls back to the default (enabled).
- **Detector** (`internal/capabilities/detector.go`): the capability is
  advertised only when `Load<Cap>(...).<Enabled> && depsPresent`. The toggle
  gates advertisement; the deps gate feasibility. Both must hold.
- **Handler** (`internal/worker/handler_adapter.go`): the job handler registers
  under the same `Load<Cap>(...).<Enabled>` gate, so a node that does not
  advertise the tag also refuses the job.
- **Control Center** (`internal/tui/controlcenter/settings_page.go`): a numbered
  toggle in the Settings pane that `Save<Cap>`s the flip. Applies on the next
  worker start / capability detection.
- **Programmatic** (`internal/jobs/config_handler.go`): `DeviceConfig` carries a
  `*bool` field (pointer so an omitted field is a no-op, not a silent opt-out).
  When non-nil, `APPLY_DEVICE_CONFIG` writes the **same** per-concern config file
  the detector and Control Center use.

### Precedence

There is a **single persisted toggle** per capability. Both the Control Center
and `APPLY_DEVICE_CONFIG` write that one file, so the effective value is
**last-writer-wins**, defaulting to **enabled** when neither has written it. (The
org owns the node config, so a device-config push re-applying an opt-out over a
local change is intentional — same as VNC/SSH.)

### Concrete instance: the `meeting` capability (aceteam#5098)

The auto-join meeting notetaker is the first capability wired this way:

- Config: `internal/config/meeting.go` — key `meeting_enabled` in `meeting.yaml`,
  default **true**.
- Advertised as the `meeting` tag when `meeting_enabled` is set **and** the audio
  + Chromium + Xvfb deps are present.
- Control Center: Settings pane, toggle **5** ("Meeting Notetaker").
- Programmatic: `DeviceConfig.MeetingEnabled *bool` (`meetingEnabled` in the
  APPLY_DEVICE_CONFIG payload), driven by the platform's `citadel_config` MCP
  tool.

## The default-OFF (opt-in) + passcode posture (aceteam#6524)

The sensitive remote-access surfaces live in a single per-node config,
`internal/config/permissions.go` (`permissions.yaml`) under
`network.GetNodeConfigDir()`. The machine-convergent directory is intentional:
the system worker and an interactive control center must enforce the same local
policy even when their users and home directories differ.

| Permission  | Surface                                  | Default |
|-------------|------------------------------------------|---------|
| `console`   | Terminal/shell WebSocket access          | **OFF** |
| `browser`   | Isolated co-browse sessions and tasks | **OFF** |
| `desktop`   | Screen/VNC, screenshots, remote actions  | **OFF** |
| `files`     | Filesystem browse/host (FILE_* jobs)     | **OFF** |
| `shell`     | `SHELL_COMMAND` (arbitrary code as root)  | **OFF** |
| `services`  | Service list/management                  | ON      |
| `ssh`       | SSH authorized_keys sync                 | ON      |
| `provision` | Container provisioning API               | ON      |

`DefaultPermissions()` returns the console/desktop/files/shell surfaces
**disabled**. This flips the previous default-on model.

### Why these three differ from meeting/telemetry

Telemetry is anonymous debug data; the meeting notetaker joins a call the org
already scheduled. Neither exposes the operator's own machine. Console, desktop,
and files are categorically different: the moment a node joins the fabric,
default-on put the operator's **terminal, screen, and filesystem** on the org
mesh before they decided to expose them. For a privacy-first operator ("your data
stays in this box") that is a trust-breaking surprise (the White Whale onboarding
incident). So these surfaces are **default-deny, opt-in** — joining to serve a
model must never, by itself, expose remote access. Inference/model-serving is
**not** a permission and is unaffected: a node serves models with all three
surfaces off.

### The passcode gate — "enabled" is not "open"

Enabling a surface is not the same as opening it to anyone on the org mesh. A
**per-node passcode** (bcrypt hash in `permissions.yaml`, never plaintext) gates
actual access:

- Set/verified via `Permissions.SetPasscode` / `Permissions.VerifyPasscode`
  (bcrypt, salt embedded in the hash).
- **Scope:** one passcode **per node**, with **per-capability enablement**
  (enable console and desktop independently; one passcode unlocks whatever is
  enabled). This matches the issue's recommended scope.
- **Fail-closed:** a surface that is enabled but has **no passcode set** stays
  denied. Enablement without a passcode never silently opens the surface.

Dispatched `COBROWSE`, `COBROWSE_TASK`, and `COBROWSE_SESSION` jobs require live
Browser permission independently of the desktop passcode or setup posture.
Agent callers still require the platform's approval consent, and the public-only
egress guard remains mandatory. Desktop controls real-screen capture and input
independently, with its existing passcode gate; Shell also keeps its passcode gate.

Use the Control Center Built-in Services **Browser** toggle or
`citadel permission browser on|off`. Changes take effect on the next job and
produce the standard `[permission] audit browser=on|off actor=human via=...` line.
Control Center records the same audit line for each permission toggle.
Remote `APPLY_DEVICE_CONFIG` accepts `browserEnabled` on the same per-node stream
as `desktopEnabled`; setup posture blocks remote grants while allowing revocation.
Heartbeats report the saved `permissions.browser` value and the worker's applied
Browser value separately.
A disabled Browser returns `browser_disabled` with instructions to enable it.

When loading an older permissions file without `browser`, Browser inherits the
stored `desktop` value. A file with a setup posture retains its existing
co-browse session access even when Desktop is off. Other previously denied
nodes stay denied. Saving writes an explicit `browser` value, so later Desktop
changes do not change Browser. Explicit `browser: false` always stays off.

### Enforcement points (all must hold; each fails closed)

1. **Advertisement** (`internal/status/capabilities_flags.go`): the heartbeat
   capability flags for console/desktop/files report available only when the
   node is capable **and** the permission is enabled. A fresh node reports them
   false, so the web console does not present a live surface. (Enablement stays
   separately visible via the `PermissionState` heartbeat block, so the web can
   still render an "enable + set passcode" call to action.)
2. **Redis fabric handlers** (`internal/worker/handler_adapter.go`): the
   VNC/screenshot/actions handlers and the FILE_* browse/host handlers are
   registered **only** when `desktop` / `files` are enabled (`DesktopDisabled` /
   `FilesDisabled` opts). A fresh node refuses those jobs. `TRANSCRIBE_AUDIO` and
   `MEETING_JOIN` share the workspace but belong to the default-ON meeting
   capability and are deliberately **not** gated.
   - **Shell** (`SHELL_COMMAND`) is the odd one out: it has **no gateway/HTTP
     route** (`categoryForPath` never returns `shell`), so it is gated entirely on
     the Redis job path. The handler is always registered (so a disabled node
     returns the "disabled" refusal rather than "unsupported job type"), but it
     refuses unless `shell` is enabled **and** the job presents the correct node
     passcode. The passcode travels in the `SHELL_COMMAND` payload's `passcode`
     field (there is no header, unlike console/desktop/files). Fail-closed: an
     enabled handler whose passcode signals were never wired, a node with no
     passcode set, or a wrong/absent payload passcode, refuses every command. This
     governs the platform's node-management tabs (logs/services/docker), which run
     shell commands.

     **Machine-readable refusal (aceteam#6559/#6597/#6598).** A refused
     `SHELL_COMMAND` returns a typed error (`jobs.ShellRefusal`) whose message is a
     JSON object so the platform frontend can prompt the operator precisely instead
     of surfacing a raw string:

     ```json
     {"reason":"<code>","message":"<human readable>"}
     ```

     The common `reason` codes, in the order they are checked:

     | `reason` | When | Frontend prompt |
     |----------|------|-----------------|
     | `shell_disabled` | The shell surface is off (`shell: false`). | Offer "enable Shell". |
     | `passcode_not_set` | Shell is enabled but **no** node passcode is configured, so there is nothing to check against. | Offer "set a node passcode". |
     | `passcode_invalid` | A passcode **is** configured but the payload passcode is absent or wrong. | Re-prompt for the correct passcode. |
     | `containment_unavailable` | The node cannot contain every process a shell job starts, so the command did not run. Linux needs cgroup v2 on kernel 5.14 or later and a cgroup the worker owns; macOS is not supported. | Say that shell is unavailable on this node, and why. |
     | `permission_revoked` | Shell was turned off while the command ran. The command and everything it started were killed. | Report the command as stopped. |

     The node distinguishes `passcode_not_set` from `passcode_invalid` via a
     `HasPasscode` signal (reports only whether a passcode exists, never the hash)
     alongside `VerifyPasscode`. Both are wired from `permissions.yaml` at every
     construction site (`worker.CreateLegacyHandlersWithOpts`, the `citadel work`
     and control-center worker builds, and the legacy `cmd/job_handlers` map). The
     JSON is produced with `encoding/json` (not string concatenation), so a
     `message` containing quotes stays valid JSON.
3. **HTTPS gateway** (`internal/gateway/gateway.go`): `permissionMiddleware`
   blocks a disabled category, and for an enabled sensitive category additionally
   requires the passcode (`X-Citadel-Passcode` header, or `?passcode=` for
   WebSocket clients).
4. **Direct mesh listeners** — because a mesh peer can dial these listeners
   directly (not only through the gateway):
   - **Terminal server** (`internal/terminal/`): started only when `console` is
     enabled (`cmd/work.go`), and every connection additionally requires the
     passcode (`Config.PasscodeVerifier`) on top of token/mesh-identity auth.
   - **Desktop endpoints** on the status server (`internal/status/server.go`
     `/api/screenshot`, `/api/actions`): gated on `desktop`, and `requireAuth`
     additionally requires the passcode (`ServerConfig.PasscodeVerifier`).

### Enabling a surface

- **Control Center:** the Built-in Services modal toggles
  console/desktop/files/shell. Enabling one with no passcode set warns that
  access stays denied until a passcode is set.
- **Local CLI:** `citadel permission` reports the Shell policy and passcode
  presence. `citadel permission shell enable` and `citadel permission shell
  disable` update the same node policy without exposing a secret on the command
  line.
- **Programmatic (`APPLY_DEVICE_CONFIG`):** `DeviceConfig` carries
  `consoleEnabled` / `desktopEnabled` / `filesEnabled` / `shellEnabled` (`*bool`,
  nil = untouched) and `nodePasscode` (`*string`, bcrypt-hashed before persist;
  empty clears it). This writes the same `permissions.yaml` the gates read. To
  enable remote shell for the node-management tabs, send
  `{"shellEnabled": true, "nodePasscode": "<pin>"}`; the tabs must then present
  that same `<pin>` in each `SHELL_COMMAND` payload's `passcode` field.

Shell permission and passcode changes are read from that file for each shell
job, so they take effect without restarting the worker. A local Shell disable
is therefore an immediate kill switch. A `node:exec` grant authorizes a caller
but never changes this file on its own.

### Optional permission expiry

An explicit enable can be permanent (the default) or carry an RFC 3339
deadline. This applies to `browser`, `desktop`, `files`, `console`, `shell`,
and `container_host`. Browser jobs read their own flag so its deadline can
revoke them independently; the broader Browser UI and refusal copy are tracked
in #2821. Existing passcode,
setup-posture and dedicated-stream requirements still apply. Container hosting
can only be enabled locally by the node owner.

For example, enable Shell until a particular instant:

```sh
citadel permission shell on --expires-at 2027-01-01T12:00:00Z
citadel permission shell off
```

The other surfaces accept the same `on|off` and `--expires-at` arguments;
`enable|disable` also work. To offer 24-hour or 7-day grants, the controller
computes the corresponding absolute deadline. Device config carries a map
keyed by surface, alongside the existing enable fields:

```json
{"shellEnabled":true,"filesEnabled":true,"expiresAt":{"shell":"2027-01-01T12:00:00Z","files":"2027-01-07T12:00:00Z"}}
```

Each map entry requires an explicit change for its surface. An omitted surface
is unchanged. An explicit re-enable replaces its previous deadline, or becomes
permanent when its deadline is omitted. Disable always clears the deadline,
including when an unused deadline is invalid. Malformed enable deadlines are
refused before any configuration changes.

The node persists timestamps in `permissions.yaml` under `expires_at`, next to
the boolean flags, and reports the same per-surface map in heartbeat
`permissions.expires_at`. Live permission reads treat a grant as off at or
after its deadline without a restart. The worker also rewrites expired flags
to `false` and removes their deadlines at startup and on a one-second timer,
logging `[permission] audit <surface>=off actor=expiry`. Gate enforcement does
not depend on the rewrite succeeding.

Expiry is evaluated against the **node's wall clock**, not the controller's
clock. Clock skew or an incorrect node time changes the effective duration;
keep the node clock synchronized. A forward clock correction can expire a
grant early. Once the worker persists a revocation, a later backward clock
correction cannot re-enable it. A worker offline at the deadline starts with
that surface off and persists the revocation before taking startup permission
snapshots.

### Cross-repo follow-up (aceteam web console, not in this repo)

The web console should render console/desktop/files/shell as **opt-in** (an
"enable + set passcode" call to action) rather than presenting a live surface for
a node that has not enabled it, and must send the passcode on the
`X-Citadel-Passcode` header (or `?passcode=` for the WebSocket terminal/VNC). For
**shell** specifically (the node-management logs/services/docker tabs, aceteam
#6559), the enable call is `APPLY_DEVICE_CONFIG {"shellEnabled": true,
"nodePasscode": "<pin>"}` and each dispatched `SHELL_COMMAND` must carry the pin
in its `passcode` payload field (shell has no HTTP header path). How the web
attaches that pin per dispatch (human-entered once vs stored for the session) is
the web side's decision. Track alongside the mesh-ACL / cross-org work
([[citadel-mesh-security]] #5028): that work is about cross-org exposure, this is
per-node owner consent.

## Peer compute serving (`borrow-serve.yaml`)

Peer-service borrowing lets a same-owner peer run embeddings (and
transcription) on this node's loopback services over the mesh. Serving uses
this node's GPU for another node's work, so it is **default-OFF** and opt-in
per node. The toggle is a per-concern file in the node config directory:

```yaml
# <node config dir>/borrow-serve.yaml
enabled: true    # serve /borrow/ routes to same-owner mesh peers; absent or false = off
```

Precedence, highest first:

1. `enabled` set in `borrow-serve.yaml` (true or false) decides.
2. If the file is unreadable or malformed, serving stays **off** and the worker
   says so at start. The environment cannot turn it on.
3. If the file is absent or does not set `enabled`, the deprecated
   `CITADEL_BORROW_SERVE` env var (1/true/yes/on) is honoured for one release,
   with a deprecation line at worker start.
4. Otherwise off.

The setting is read when `citadel work` starts. When off, the `/borrow/`
routes are not registered at all.

### Batch class and load shedding

Background callers (index backfill, digests; `internal/peercompute`) mark every
request `X-Citadel-Priority: batch`. The serving gateway sheds batch work first:
while any unmarked (interactive) call is in flight on `/borrow/` or
`/v1/chat/completions` / `/v1/completions`, while the node's worker has a job in
flight, or while a batch call already runs, a new batch call gets `429` with
`Retry-After` and `X-Citadel-Queue-Depth`. The shed
happens before any usage reservation, receipt, model swap or engine contact. A
batch chat call is never allowed to swap a stopped model in. Unmarked requests
are served exactly as before. On a busy answer the caller tries another
eligible peer at once and remembers the busy one for a short while; it backs
off exponentially with jitter (capped) only when every eligible peer is busy.
It honours its deadline and cancellation, bounds each attempt, cools a failing
peer down, and caps its own concurrency.

Neither side logs request or response bodies. The serving work record keeps
byte counts and a request count only; the caller writes no usage of its own, so
same-owner calls are not charged.
