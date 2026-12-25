# llama.cpp engine image pin

The embedded `llamacpp` compose files pin the upstream engine image by digest
(citadel-cli#2202, slice of #2171). `docker compose up` pulls only a missing
image, so a floating tag such as `server-cuda` leaves a node on whatever build
it first pulled, and that build cannot load a model family released later. The
same failure hit the diffusers sidecar before it was pinned (citadel-cli#1346).

`TestThirdPartyEngineImagesArePinnedByDigest` and `TestLlamaCppImagesShareOneBuild`
in `services/image_refs_test.go` own the rule: every file in
`thirdPartyDigestPinnedComposeFiles` must name
`ghcr.io/ggml-org/llama.cpp:<server|server-cuda>-b<build>@sha256:<index digest>`,
and the CUDA and CPU files must name the same build. The build tag is kept for
readability; compose pulls by the digest. Bonsai builds its own image from the
PrismML fork and is not covered.

Current pin (also recorded in a comment in each compose file):

| File | Tag | Platforms | Upstream commit | Published |
|------|-----|-----------|-----------------|-----------|
| `compose/llamacpp.yml` (CUDA) | `server-cuda-b13499` | linux/amd64, linux/arm64 | `79513e8fb` | 2026-12-19 |
| `compose/llamacpp.darwin.yml` (CPU, also GPU-less Linux and macOS) | `server-b13499` | linux/amd64, linux/arm64, linux/s390x | `79513e8fb` | 2026-12-19 |

Both digests are the multi-arch OCI index, not one platform manifest, so a node
resolves its own architecture. Qwen4 support (`model: qwen4`, upstream #33626)
was merged 2026-12-03. Muse Glimmer 1.5 text and vision support (upstream
#35153) was merged 2026-12-18. Build b13499 is past both; this was checked
with the upstream compare API against the image's
`org.opencontainers.image.revision` annotation. Two later Muse Glimmer fixes are
not in b13499: video frame sampling (#35170; Citadel sends no video) and BF16
accumulation in the vision graph (#35195; the reported failure was on Vulkan,
not CUDA). Take them with the next bump.

## Bump procedure

1. Resolve the new build without pulling layers. The index digest is the
   `Docker-Content-Digest` response header of the tag, and the annotations on
   the index give the build and commit:

   ```bash
   docker buildx imagetools inspect ghcr.io/ggml-org/llama.cpp:server-cuda
   docker buildx imagetools inspect ghcr.io/ggml-org/llama.cpp:server
   ```

   Use the same build for both flavors (the CPU and CUDA images of one build
   are published together; if one lags, wait or pick the newest build both
   have). Prefer the immutable `-b<build>` tag form and confirm it resolves to
   the digest you recorded.
2. If a particular model family motivates the bump, confirm its upstream commit
   is an ancestor of the image's revision (for example
   `gh api repos/ggml-org/llama.cpp/compare/<commit>...<revision>` reports
   `ahead`).
3. Edit the two compose files and the comments naming the build, then update
   `linuxImage`/`darwinImage` in `services/darwin_variants_test.go`.
4. Register the two new template hashes in `KnownComposeHashes["llamacpp"]`
   (`services/known_hashes.go`). Keep the old hashes: an unedited file from the
   previous release is then recognized as citadel-written and refreshed to the
   new pin, while an operator-edited file is preserved.
5. Run the smoke test below, then the `services` and `internal/compose` tests.

## llamAmpere

`services/compose/llamampere.yml` pins `ghcr.io/jakeatx/llamampere`, a llama.cpp
fork for NVIDIA Ampere cards, the same way. Upstream does not publish a
container image for every release, so pick the newest `server-cuda12-v<version>`
tag that resolves (`docker manifest inspect`), not the newest release. The tag
is an OCI index for linux/amd64 only; the image is built for compute capability
8.6 and needs an AVX2 CPU. On a bump, also recheck the preset names in
`services/extra_args.go`, that `--no-cache-disk` still exists, and register the
new template hash in `KnownComposeHashes["llamampere"]`. The smoke script below
does not cover this image; its check is a chat completion on an Ampere node.

## Release smoke step

Before the `VERSION` bump PR merges (so before any tag exists), the release
operator runs the smoke script on a host with Docker and a small local GGUF:

```bash
scripts/smoke-llamacpp-image.sh --model /path/to/small.gguf            # CUDA image, needs the nvidia runtime
scripts/smoke-llamacpp-image.sh --model /path/to/small.gguf --variant cpu
```

It reads the pinned image from the compose file, refuses an image without a
digest, starts `llama-server` on a random loopback port with the model mounted
read-only, waits for `/health`, and requires one chat completion to return a
`choices` array. It never downloads a model and removes its container on exit.
When the release is meant to carry a new model family, use a small GGUF of that
family so the run proves the build can load it. See
[Release signing](release-signing.md) for where this sits in the release flow.
