# Co-browse-only appliance

## Browser data retention

Browser session `type` and `key` actions need their input only while the job
runs. The node removes those fields from job renderings, failure status and
dead-letter records. In direct-Redis mode, it deletes the original stream
entry after terminal acknowledgement. API and WebSocket delivery modes retain
the original stream entry until the server trims it; those paths need a server
retention change. A pending retry still needs its original delivery payload.
The node masks password, one-time-code and payment-card inputs before publishing
a screenshot or browser stream frame. It recognizes password types, sensitive
autocomplete tokens (including `cc-*`), and common code or PIN field names; other text fields
remain visible to the viewer.
The form commit fingerprint excludes password and one-time-code controls.
Payment-card and other masked fields remain bound in a digest computed inside
the page; their values are never included in the snapshot returned to the node.
The mask runs in an isolated browser world so page code cannot replace its DOM
query methods. This field mask protects benign pages only: a page controls its
own content and can deliberately paint a secret elsewhere or delay styling.
Same-origin child frames are masked in their own isolated worlds.
Cross-origin frames remain visible and are captured unmasked until #2060. A
frame with an opaque origin, including a sandboxed frame without same-origin
permission, has the same unmasked capture limit.
A closed shadow root present before mask installation refuses capture; one created
after installation does not stop later captures and its contents are unmasked.
A new open root is masked and its first stream image is replaced with a fresh
capture after verification. PDF plugins and cross-origin object or embed
documents remain visible and are captured unmasked under the #2060 limit.
The node never changes a frame's visibility in the live page. A
failed mask installation at stream start refuses capture. A frame whose mask
verification fails is dropped while the stream retries. Masking does not
change the submitted form value. A page that deliberately paints a value
outside its input field (for example in a canvas) is outside this field mask's
scope.

On upgrade, rotate pre-upgrade node logs and dead-letter records under the
operator's retention policy: older versions may have retained typed text.

To dedicate a machine to public-web co-browse, run as the account that owns its
Citadel configuration:

On POSIX systems, run without sudo or root; existing configuration and lock
paths must be owned by the current user. Windows retains its file ACL checks.
The command refuses `--node-dir`/`CITADEL_NODE_DIR` overrides before resolving or
modifying the real node. It does not change file ownership or write a different
user's automatic-update preference.

```sh
citadel appliance apply
```

The command reuses the setup page's co-browse-only posture writer. Browser is
explicitly enabled (`browser: true`). Console, Desktop, Files, Shell, Services,
SSH synchronization and provisioning are off;
the meeting capability is off because its browser has no public-only egress
guard. Co-browse remains available, restricted to public addresses. The existing
posture marker prevents remote configuration from granting surfaces again.
Files and Shell remain human-only toggles; this command never grants them.

The profile enables the existing automatic-update preference and saves one
browser slot by default. Existing explicit update opt-outs, development-build
policy and busy-session deferral still apply. Optional settings:

```sh
citadel appliance apply --browser-slots 2 --window-size 1280,720
```

Slots range from 1 to 64. Window dimensions range from 320 to 8192 pixels.
Omitting the window flag preserves an existing size. Repeating the same command
is idempotent and reports unchanged settings. Unrelated device configuration
and any passcode hash are retained. Malformed permissions or device YAML are
refused, not replaced with defaults. A later write failure leaves the restrictive
posture in place and can be retried.

The command does not enroll a machine, install software, start or restart a
worker, pull an image or launch a browser. An existing worker picks up the saved
slot/window settings on its next normal start. `CITADEL_COBROWSE_MAX_SESSIONS`
retains its existing slot override; an explicit `CITADEL_COBROWSE_RESOLUTION`
retains its virtual-display override. Nodes that never apply this profile keep
their existing defaults.

## Readiness

`citadel doctor` adds a co-browse readiness section:

- Chromium/Chrome discovery and, on Linux, Xvfb discovery.
- Host OS and architecture.
- Fontconfig queries for installed fonts, CJK coverage and emoji coverage.
- ffmpeg on the host, and in the browser-runtime image when the release pins one.
- Linux namespace sysctl gates and an AppArmor restriction warning.
- The stored public-only egress posture and its setup-posture marker.

The new missing-browser and missing-Xvfb checks affect the exit code only when
the appliance profile is applied. A known namespace prohibition or broken
appliance egress posture also fails that profile's readiness.

An unreadable or damaged device configuration fails readiness instead of being
treated as an unapplied profile. The existing co-browse-only posture marker also
requires browser readiness when the device profile marker is missing.
Missing ffmpeg only affects browser recording, so it warns and never fails
readiness. Missing font coverage, an unavailable fontconfig tool or an unknown namespace
policy warn.
Existing engine, service and resource checks retain their own exit-code rules.

These are read-only preflights, not proof that a browser can successfully create
its sandbox. In particular, a restrictive AppArmor policy needs operator
validation for the installed Chromium profile. Doctor never starts a browser,
namespace, display server, updater or container to make these checks.

The Browser permission controls isolated `COBROWSE_SESSION`, `COBROWSE`, and
`COBROWSE_TASK` jobs independently of Desktop. Use the Control Center Browser
toggle or `citadel permission browser on|off` to change it locally. Disabling it
also refuses new session jobs under the appliance posture. The posture still
waives the session passcode check and enforces public-only egress; legacy and
task jobs retain their passcode requirements and existing posture restrictions.
Remote configuration may revoke Browser but cannot enable it under posture.
