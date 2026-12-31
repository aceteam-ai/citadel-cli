# Work-receipt manifest encoding

A signed work receipt binds its opaque `input_sha256` / `output_sha256` to a
manifest value (`internal/jobs/work_receipt.go`, `manifestSHA256`). The verifier
does not re-derive those manifests from the job result; it checks the signature
over the canonical receipt and treats the digests as opaque. Anyone recomputing
a work-receipt digest off-node, however, must reproduce the node's exact bytes.

The node uses Go's `encoding/json.Marshal` on the value it passes as the
manifest. For the runner-signed `LLM_INFERENCE` path that value is a
`map[string]any` (`internal/worker/capabilities.go`, `runnerOutputManifest`):

```json
{"content":"<the final answer>","sampling":{"seed":42,"temperature":0,"top_p":0.9}}
```

`sampling` is present only when the job recorded effective sampling settings;
when it is absent the manifest is just `{"content":...}`. The digest is
`"sha256:"` followed by lowercase hex SHA-256 of the manifest bytes.

That is the `output_sha256` manifest. The `input_sha256` manifest on the same
path is also a `map[string]any` (`attachRunnerWorkReceipt`, with the payload from
`rawOrPayload`):

```json
{"job_id":"<job id>","payload":"<the job's original wire payload bytes>"}
```

`payload` is the job's original delivered payload bytes as a JSON **string**
whenever the node kept them (the normal case for Redis and API delivery), not a
re-encoded object, so the digest binds the exact bytes the node received. Only a
job with no retained original bytes falls back to the decoded payload object,
encoded by the same rules below. Both manifests are hashed the same way.

## Exact encoding rules

Go's default `encoding/json` behavior is part of the contract:

- **Sorted object keys.** Map keys are emitted in lexicographic (byte) order at
  every depth. `content` precedes `sampling`; inside `sampling`, `seed` comes
  before `temperature`, which comes before `top_p`.
- **Compact separators.** No spaces: `{"a":1,"b":2}`, not `{"a": 1, "b": 2}`.
- **HTML-safe escaping.** `<`, `>`, and `&` are written as `\u003c`, `\u003e`,
  and `\u0026`. U+2028 and U+2029 are also escaped. Non-ASCII characters
  (e.g. `é`, `☃`) are emitted as UTF-8, not `\u` escapes.
- **Arrays keep their order.** Only object keys are sorted.
- **Floats have no trailing `.0`.** An integral float such as `temperature:
  1.0` is written as `1`; `0.5` stays `0.5`. Go emits the shortest
  representation that round-trips. `NaN` and `±Inf` cannot be marshaled and
  make the digest fail rather than produce an alternate spelling.
- **Integers are plain JSON numbers.** A seed of `42` is `42`, not `42.0`.
- **Null is `null`.** Strings use Go's JSON string escaping.

A struct manifest (the handler-signed `FILE_INDEX` / embedding paths) is encoded
in field declaration order instead of sorted-key order, so recompute it from the
declared field list, not alphabetically.

## Worked example

The exact UTF-8 bytes:

```
{"content":"\u003chello\u003e \u0026 bye","sampling":{"seed":42,"temperature":0,"top_p":0.9}}
```

hash to:

```
sha256:a7b01f6b49196ab76fe0f172c75fd0e15996c6401cac8e921390a7e159d54c6c
```

Note the escaped `<`, `>`, and `&`, the sorted keys, and `temperature: 0` rather
than `0.0`. Re-serializing through Python's `json.dumps` with its defaults, or
through Go with `SetEscapeHTML(false)`, produces different bytes and therefore a
different digest.
