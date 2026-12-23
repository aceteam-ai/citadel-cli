# Per-person browser PIN for saved node browser profiles

**Issue:** aceteam-ai/citadel-cli#2594 (library slice; wiring to job actions and
the sealed transport is a later slice).
**Code:** `internal/cobrowseprofile/browserpin.go` (`BrowserPINStore`),
`internal/nodevault/kdf.go` and `nodevault.Lockout.AttemptPrecounted`.

## Why

A node-mode persistent co-browse profile was sealed under the node master
secret. Every wrong profile guess counted against the master lockout, and the
master secret had to be a passphrase (#820) because a disk holder could
otherwise guess it offline. The browser PIN is a separate secret per person
that never touches the master vault or its lockout.

## Construction

Per owner (opaque owner id, `^[a-z0-9-]{1,64}$`), under
`<node config dir>/cobrowse-browser-pin/<owner>/`, owner-only:

- `keys.yaml`: Argon2id parameters (the nodevault set), a random salt, a
  verifier sealed under the KEK, and one wrap per profile.
- `lockout.yaml`: this owner's attempt counter.
- `profiles/<profile>.enc`: sealed profile blobs (same archive, lock and
  atomic write as every other `cobrowseprofile.Handle`).

The store keeps its own node-held pepper at `cobrowse-browser-pin/pepper`,
created with the nodevault pepper construction. It is not the master vault's
pepper file, so a node without a master vault never gains a `vault/`
directory and forgetting the master vault never breaks browser profiles.

```
stretched = Argon2id(pin || pepper, salt)
KEK       = HKDF-SHA256(stretched || S, info = "cobrowse-profile-kek/v1")
wrap(DK)  = AES-256-GCM(KEK, random nonce, DK,
                        aad = "cobrowse-profile-wrap" 0x00 lp(owner) lp(profile) lp("v1"))
blob      = AES-256-GCM(DK, random nonce, profile tar,
                        aad = "cobrowse-browser-profile/v1/<owner>/<profile>")
```

S is a 32-byte share the platform releases only on a fresh human unlock. The
caller supplies it on every call; the PIN, S and the KEK are never written.
Each profile has its own random 32-byte DK, so changing the PIN rewrites
`keys.yaml` in one atomic write and never re-encrypts a blob. A wrong PIN and a
wrong S are indistinguishable.

## #820 amendment

The at-rest entropy refusal (`nodevault.UnlockAtRest`) does not apply to this
wrap. A browser PIN of six or more characters is accepted, so six digits is the
shortest. The reason is S: an attacker with the disk alone has the salt,
parameters, pepper and wraps but cannot form the KEK input, so no PIN guess can
be tested offline. The platform alone has S but not the disk. An attacker with
both can guess a short PIN offline; that trade-off is deliberate. The master
vault's own at-rest surfaces keep the #820 rule unchanged.

## Lockout

Each owner has its own limiter with the master vault's thresholds (five free
attempts, then backoff from 30 seconds over a 24 hour window) and none of its
state. `AttemptPrecounted` writes the attempt as a failure before the KDF runs,
so a crash mid-attempt still counts; a correct PIN then removes that one
pending failure. A secret that fails the policy, or a share of the wrong
length, is refused without counting.

## Migration

`MigrateFromMaster` opens a master-sealed profile once through the existing
at-rest path, seals the same archive under a fresh DK, writes the new blob,
then the wrap, and only then removes the old blob. A crash before the wrap is
written leaves the old blob in place, so the migration can be retried.
