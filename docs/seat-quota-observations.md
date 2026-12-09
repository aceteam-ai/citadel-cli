# Report-only seat quota observations

This checkpoint introduces pure functions over supplied observations. There is
no process, filesystem, network, timer, admission or routing caller. It does not
enable a seat probe or relax registry identity and isolation holds.

`seatquota.Codex` projects the result/params object of a quota read or push into
two bounded window observations. The receipt time, seat reference and source
are caller assertions, not authenticated evidence. The parser handles only the
default `codex` metered bucket and does not combine buckets or infer a model from
their identifiers. A supplied multi-bucket view takes precedence; an unsupported
bucket cannot fall back to an apparently free legacy view.

The [official app-server documentation](https://learn.chatgpt.com/docs/app-server)
describes `account/rateLimits/read`, the update notification, the compatibility
and multi-bucket views, minute-based durations, second-based reset timestamps,
and the authoritative available reset count. This projection follows those
documented field shapes; its synthetic examples are not a generated or
installed-version-verified schema. Unknown fields, labels, account data and
credit detail records are not published.

Only five-hour and seven-day windows are recognized in this increment. Missing,
malformed or unsupported windows remain unknown with null percentages. A bad
optional window or credit block does not discard a valid independent window.
Unknown vendor-wide limit states withhold the allowance projection. Reset
credits are counts only; they never replenish quota or authorize consumption.
Overage remains unknown rather than inferred. Duplicate JSON keys, deep input,
unbounded labels and oversized records are refused with a finite error.

`Freshness` marks known observations fresh through 120 seconds, aging through
30 minutes and stale thereafter. A past reset is unconfirmed, never evidence of
replenishment. `Due` is only a pure proposal with a 60-second attempt floor and
a jittered 15-minute idle interval. A future collector must independently prove
idle state, serialize reads, bind a trusted seat, preserve every attempt including
failures and provide a trustworthy clock. This function does none of those.

`ReadCadence` adds an in-memory model for one supplied seat/provider binding.
Concurrent `Begin` calls issue at most one opaque local attempt. Failed or
canceled attempts complete with no observation, but retain their attempt time
and its 60-second floor. A still-active attempt stays held until its matching
completion; no timer, automatic retry or expiry launches another read. Idle
reads follow the jittered 15-minute cadence, while on-demand proposals require
an observation older than 120 seconds. Turn-only providers cannot reserve reads.
Successful completions accept a receipt within that attempt and never replace
a newer push receipt. Duplicate, stale, foreign and invalid completions cannot
release another attempt. Clock rollback is refused, and snapshots own no mutable
internal pointers. These timestamps track supplied observations, not allowance.

This model has no production caller, transport, scheduler, persistent state or
native process. It is not a seat-identity proof or permission to probe. A future
collector must retain exactly one instance for each trusted seat binding, prove
idle state, durably record every attempt before I/O, and arrange completion on
failure/cancellation. Creating a new instance loses the in-memory floor; it is
not restart-safe cadence ownership. Native integration and its existing holds
remain unchanged.

`Consumption` copies bounded caller-supplied counts and the actual reported
model. Unknown remains null; consumption is not a plan percentage or entitlement.
`EstimateTurns` accepts at most sixteen supplied turn brackets for the same seat,
model, window and reset epoch. It requires asserted exclusive use and fresh
bracketing observations; ambiguous activity or a changed epoch yields unknown.
The sample's explicit `ModelActual` must be the reported actual model, never a
requested-model fallback. Account quota keeps its account scope and empty model;
model-scoped quota must match the actual model. Unknown models, unsupported
dimensions, consumption-only provenance and overlapping observation brackets
yield unknown rather than a partial estimate. A real zero delta stays zero.
Its derived estimate is not an admission decision or verified work-size history.

`TurnHistory` owns at most sixteen supplied brackets for one seat, provider,
actual model, scope, window and reset epoch. Construction requires a valid first
sample. Append requires compatible non-overlapping brackets and a strictly newer
receipt; replayed, unknown, mixed or invalid input is refused atomically without
evicting accepted samples. A successful seventeenth sample drops the oldest.
Snapshots carry the latest accepted receipt and a copied derived estimate, not
a fresh-read assertion. Refusing an append does not refresh that receipt.

History owns bounded copies of estimator inputs and does not retain unused
vendor details. It is in-memory only, has no production caller, and does not
persist or restore itself, infer identity, run a collector, publish a probe or
route work. A future owner must bound the number of histories, keep one per
trusted binding/epoch, and explicitly start a separate history at reset without
inferring replenished allowance. Caller-supplied exclusivity and actual-model
attribution are not independently verified by this model.

`CollectionMethodAllowed` allows only the read method as future collection
policy. It is not yet applied by a transport, and therefore does not prove a
live method boundary. No reset consumption, login, logout, email or model-turn
method is enabled here.

## Supplied quota-envelope correlation

`NewCodexQuotaRead` binds supplied seat and request aliases to a single-use
exchange. `Request` returns owned JSON bytes for only `account/rateLimits/read`;
it accepts no method or parameter override. The supported request explicitly
sets `excludeResetCreditDetails: true` and `supportsLunaReserve: false`. These
parameter shapes were checked against static schema output from CLI 0.163.0;
the helper does not discover or verify an installed version at runtime. This
does not replace the separately held generated-schema CI checkpoint.

`Complete` accepts only a matching string-ID response with an object result.
The supported alias subset is at most 64 ASCII characters, not the full native
numeric-or-string RPC-ID vocabulary. A successful result is normalized through
`Codex` with `vendor_read` source. Any completion after issuance consumes the
exchange, including an invalid response, so it cannot later accept a replay.
Copies share that state and concurrent calls cannot duplicate issuance or
completion. The future transport must demultiplex unrelated messages before
completion and use a new ID after a failed exchange or delivery attempt.

`CodexQuotaPush` accepts only the `account/rateLimits/updated` notification with
an object `params`, normalizing it with `vendor_push` source. Read and push
envelopes cannot carry each other's fields or RPC error/action fields. Frames
may omit `jsonrpc` or declare exactly `2.0`. Closed top-level shapes, bounded
UTF-8 input, structural limits, duplicate-key checks and finite errors apply;
raw messages and native error text are not retained. Malformed optional quota
detail still follows the existing unknown-field behavior, without discarding
an independent valid window. Exchange diagnostics omit the supplied bindings.

These helpers do not send bytes or read a pipe, initialize a process, inspect
credentials, record cadence, authenticate provenance, establish a seat binding,
or authorize a probe. No production caller or native collector is wired. Caller
seat, receipt time and transport incarnation remain assertions; single-use
correlation does not prove vendor identity or freshness. The existing unknown
identity, native isolation and live acceptance holds remain unchanged.

Remaining acceptance for #1749 includes trusted native collectors and isolation,
registry/CLI and live protocol integration, vendor-version schema-diff CI, verified
formats for the other harnesses and durable bounded history/cadence ownership.
Unknown vendor identity stays held. Tests use supplied synthetic data only.

The additive candidate payload and pure projection helpers are described in
`harness-driver-protocol.md`. They accept these normalized observations without
adding a native reader or a live event publisher. This is partial protocol work,
not completion of the probe acceptance.
