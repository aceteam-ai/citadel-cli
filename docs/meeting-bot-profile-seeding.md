# Meeting bot profiles: the sealed bot store and the legacy shared profile

Part of the browser runtime epic (citadel-cli#1757), slice C9.

## Summary

A meeting bot joins calls as a real, signed-in account, because many
organizations reject anonymous participants. Where that account's browser
profile lives is changing:

| | Legacy shared profile | Bot store |
| - | - | - |
| Where | `meeting-profile` under the invoking user's config dir, or `CITADEL_MEETING_PROFILE_DIR` | `bot-profiles/` under the node config dir (`botprofile.Dir`) |
| At rest | plaintext, dir mode 0700 | sealed: one blob per identity row, AES-256-GCM |
| Key | none | `botprofile.deriveKey`: HKDF over a node share (a 0600 key file that never leaves the node) and an AceTeam share released per job to that node |
| Accounts | one per node, shared by every meeting | one per identity row (org, bot account, node) |
| Signed in by | a person at the node's desktop, by hand | a person through a co-browse handoff session (`bot_sign_in`) |
| Used by | the host meeting bot (`platform.MeetingBrowser`) | the browser runtime, through `botprofile.OpenFor` |

The legacy profile is retired one way: it is sealed into the bot store, probed,
and the plaintext dir is deleted only once the sealed copy is shown to be signed
in. The host meeting stack itself is removed one release later (slice C10).

## Importing the legacy profile

`internal/botprofile/legacy.go` owns the node side of the import. In order:

1. **Report.** `botprofile.InspectLegacy` says whether the legacy dir is
   `absent`, `empty` (the host bot creates the dir on every start, seeded or
   not) or `present` (a browser has written a profile there). Only that word is
   reported: no path, account name or cookie leaves the node. A symlinked dir,
   a non-directory, or a dir another user can reach is an error and is never
   imported.
2. **Bind.** The platform binds the reported profile to one identity row. When
   exactly one Google identity is registered for the node it can bind it
   automatically; otherwise an admin confirms which bot account it is. The
   legacy profile was always a Google account: the host Teams flow refused a
   signed-in Microsoft profile.
3. **Seal.** The caller opens that identity through `botprofile.OpenFor` (the
   gate decides whether it may) and calls `botprofile.ImportLegacy`. It refuses
   a profile that a browser currently holds open (Chromium's `Singleton*`
   files, including a stale one left by a crash), and refuses when the identity
   already has a sealed profile, so an account signed in through the bot store
   is never replaced by the old one. The plaintext dir is left in place.
4. **Probe.** A `bot_probe` session runs the sealed copy and returns a
   `botprobe.Verdict` (`signed_in`, `signed_out` or `unknown`).
5. **Delete.** `LegacyImport.Retire` removes the plaintext dir only for a Google
   `signed_in` verdict checked at or after the import, while the sealed blob is
   still in the store and the dir is still the same directory that was sealed
   and not open in a browser. Every other outcome keeps the dir and can be
   retried with a later verdict.

A `signed_out` result is expected when the legacy profile was seeded by a newer
host Chrome than the runtime's Chromium, or when its session simply expired. The
admin then signs the identity in once through the bot sign-in flow; the legacy
dir stays until a later probe of the sealed copy passes.

### What is not wired yet

The steps above are library code. These pieces are separate slices, and until
they land nothing runs the import:

- the AceTeam share delivery for an identity (the platform half of the key);
- the platform's report and binding of the legacy profile;
- a `bot_probe` purpose in the opener gate bound to evidence for the identity,
  and the browser runtime session that runs the probe;
- the caller that sequences report, seal, probe and delete on the node.

Until then the host meeting bot keeps using the legacy dir exactly as before.

## Re-seeding the legacy profile in the meantime

Only do this on a node that still runs the host meeting bot and has no
signed-in identity in the bot store. New accounts should be signed in through
the bot store once it is wired, not seeded here.

1. Stop the citadel worker on the node, so no browser holds the profile.
2. Resolve the dir: `CITADEL_MEETING_PROFILE_DIR` if set, else
   `meeting-profile` under the config dir of the user the worker runs as
   (`platform.ConfigDir`; for a non-root worker that is `~/.citadel-cli`).
   Create it with mode 0700 if it is missing.
3. On the node's own desktop (not a job), launch Chrome against it, with
   `--password-store=basic`:

   ```bash
   google-chrome \
     --password-store=basic \
     --user-data-dir="$HOME/.citadel-cli/meeting-profile" \
     --no-first-run --no-default-browser-check \
     https://accounts.google.com/
   ```

4. Sign in to the bot account by hand, including any second factor. Do not
   script the sign-in: providers block automated sign-in. Agents never sign in
   and never drive a signed-in bot account.
5. Check that `https://meet.google.com/` shows the account as signed in, close
   Chrome normally so its cookie store is flushed, and start the worker again.

### Why `--password-store=basic`

Chromium encrypts its cookie store with an os_crypt key. On Linux the default
backend keeps that key in the desktop keyring, which a server worker cannot
reach, and a profile seeded under one key cannot be read under another: the
bot then looks signed out although the session was never revoked. The basic
backend uses a fixed key every build derives the same way, so a profile seeded
with it is readable by the meeting browser and by the browser runtime, which
both launch with `--password-store=basic`. That makes cookie encryption inside
the profile a known constant; the protection at rest is the directory mode for
the legacy profile and the sealed blob for the bot store.

## Signed-out detection

The host join flow checks for a Google sign-in redirect after opening the
meeting (`platform.IsGoogleSignInURL`) and fails the job as signed out rather
than joining anonymously. The browser runtime replaces this with the probe in
`internal/botprobe`, run on demand and before each join.

## Concurrency

Chromium locks a profile dir to one process, so the legacy shared profile is
in at most one meeting per node. In the bot store each identity has its own
profile and its own single-session lock, so one node can hold several
identities, each in one meeting at a time.
