# Document-parse benchmark

`citadel docparse bench` runs one set of page images through each chosen
document-parse engine and model and reports speed, memory and a rough output
check, so the engines can be compared on the same pages and the result
reproduced by someone else. It is part of the document-parse role (#2298); the
engines it compares are Unlimited-OCR and Granite Docling V2 in its 2B and 500M
sizes.

The numbers it produces are comparisons on the operator's own page set. They are
not the engines' published scores, and they are not a layout or table-structure
evaluation. Read "What the numbers mean" before quoting one.

## Running it

Run it on the GPU host, with the node's compose files and cache. For a first
check that needs no documents of your own, use the bundled synthetic pages:

```
citadel docparse bench --sample
```

With your own pages:

```
citadel docparse bench --pages ./pages --out ./results
citadel docparse bench --pages ./pages --engine granite-docling:2b --engine granite-docling:500m
```

`--pages` is a directory of `.png`, `.jpg`, `.jpeg` or `.webp` images. A Markdown
file with the same base name is that page's ground truth (`page-01.png` and
`page-01.md`). Pages without ground truth are still timed and checked for
failures; they just get no similarity or table result. Only regular files
directly in the directory are read (no subdirectories or symlinks), at most 1000
pages, each image at most 20 MiB.

`--engine` is repeatable and takes `engine[:model]`. Granite Docling's model is
`2b`, `500m` or a full model id; Unlimited-OCR serves the model its install
carries, so naming one is refused. With no `--engine` the run compares
`unlimited-ocr`, `granite-docling:2b` and `granite-docling:500m`.

### Two ways to reach an engine

**Managed (the default).** The harness starts each engine itself, one at a time,
through the node's own start path (the same code behind a `SERVICE_START` job and
model hotswap), so it uses the node's compose file, env and cache. For each
engine it:

1. stops any benchmarked engine that is running, then reads the GPU's idle
   memory as the baseline (so each measurement starts from a cold engine and the
   baseline is the card without any benchmarked engine on it);
2. starts it and waits, up to `--start-timeout` (default 20 minutes, which
   covers a first model download), until the engine serves the model;
3. refuses to measure an engine serving a different Granite size than the one
   asked for;
4. runs the pages;
5. stops it. `--keep-running` leaves the last engine of a normal run up instead.

Consequences to know before running it on a node that is serving work:

- It stops the benchmarked engines and does not restart the ones that were
  running before.
- A start persists the chosen model in the engine's env file next to its compose
  file, as it does for a node. When the run ends, however it ends, the harness
  puts the earlier selection back (an absent selection is restored as the
  default 2B, which is what absent means). The exception is an engine left
  running by `--keep-running`: its selection stays as the start set it, so the
  node's setting matches the running container. If that is not the size the
  node's default asks for, `DOCUMENT_PARSE` refuses until you restart the engine
  or change the setting.
- A start adds a missing engine to the node's manifest and clears a stop marker,
  which would make the next worker boot start it. When the run ends the harness
  marks an engine stopped again if it was absent from the manifest or marked
  stopped before. An engine that was in the manifest and unmarked is left
  unmarked, as it was. The engine's compose file stays in the node's services
  directory, so the node still counts a newly benchmarked parser as installed
  (and advertises it); remove the manifest entry and file by hand if that is not
  wanted.
- The harness takes the node's worker lock for the whole run and refuses to start
  if a `citadel work` worker holds it, or if the lock state cannot be read (it
  cannot tell that no worker is running, so it does not assume so). A live worker
  would send jobs to the engine being measured, swap engines while the harness
  stops them, and rewrite the manifest while the harness restores it. Stop the
  worker first and restart it afterwards. Holding the lock also keeps a worker
  from starting mid-run. `--base-url` runs start and stop nothing and take no
  lock.
- It refuses when a benchmarked engine is listed in `pinned_services`: measuring
  an engine means stopping it, so it neither stops a pinned engine nor leaves one
  running under the measurement. Unpin it for the run, or use `--base-url`.
- It refuses when `CITADEL_RESOURCE_ISOLATION` is set, because a start could then
  durably evict other services and the harness does not restore that. Unset it
  for the run.
- It refuses under `--node-dir` or `CITADEL_NODE_DIR`. Engines are found by their
  fixed host ports, which that override does not isolate, so a run against an
  alternate node directory could mistake another node's engine on the same host
  for the one it started.
- Stop other GPU engines first. Granite Docling reserves its configured share of
  the card (`GRANITE_DOCLING_GPU_UTIL`, 0.40 by default), and a start that
  does not fit fails.

If the harness is killed rather than interrupted (SIGKILL, power loss), none of
the restoring happens; the engine and the node settings are as the last start
left them.

**Already running (`--base-url`).** `--base-url http://127.0.0.1:PORT` benchmarks
one engine you started yourself and starts and stops nothing. The address must be
`http` and a loopback IP literal (`127.0.0.1` or `[::1]`, not `localhost`), the
client uses no proxy, dials only loopback and refuses redirects. Give exactly one
`--engine`. The harness cannot read the image of an engine it did not start;
`--image REF` records one you declare, marked as unverified. The VRAM baseline is
taken with the engine already loaded, so the delta is close to zero.

### Other options

| Flag | Default | Meaning |
|---|---|---|
| `--warmup N` | 1 | Discarded requests of the first page before each engine's measured pages |
| `--repeat N` | 1 | Times each page is measured; more repeats give steadier percentiles |
| `--timeout` | 5m | Timeout for one page request |
| `--max-tokens N` | 0 | Generation bound passed to the engine (0 is the adapter's default) |
| `--vram-interval` | 500ms | nvidia-smi sampling interval |
| `--gpu-index N` | all | Sample one GPU only |
| `--out DIR` | `docparse-bench-<UTC time>` | Output directory; results are never overwritten |

Pages are sent one at a time. Concurrency is 1 by design, so the figures are
single-request latency and throughput, not a load test.

## Output

`--out` receives:

- `results.jsonl`, one JSON object per line, in this order: one `run` record,
  then for each engine its `page` records and a `summary` record.
- `summary.md`, the table and reproduction facts below, also printed to stdout.
- `sample-pages/`, with `--sample`.

A `run` record holds the citadel version, Go version, OS and architecture, the GPU
names and driver, the page set (each page's name and SHA-256, whether it has
ground truth and that file's hash, and one SHA-256 over the whole set), the
options, and the methods used. It holds no host name or node identifier.

A `page` record is one request: engine, requested and served model, page name,
repeat number, whether it was a warm-up, `ok`, latency, output size, block count,
whether the adapter marked it degraded and why, the error (one bounded line that
never carries page content) and its kind, and, for pages with ground truth, the
similarity and the table fields. Warm-up records are kept for transparency and
excluded from every statistic.

A `summary` record carries what is needed to cite or reproduce one engine's
result: engine, requested model, the models the engine reported, the image
(reference, digest and where the digest came from, the local image id, and the
`transformers` version inside the image when it could be read), the citadel
version, the GPU, the page-set hash, whether the harness started the engine and
how long it took to serve, and the statistics below.

Image digests are never inferred. `digest_source` says how one was established:
`container_inspect` (read from the running container's image), `compose_pin` (the
compose file pins it, which is what was requested and not proof of what ran),
`operator_declared`, or `unknown`. Unlimited-OCR's compose file uses a floating
tag, so without a successful inspect it has no digest.

## What the numbers mean

| Metric | Meaning |
|---|---|
| OK / runs, Failed | Measured requests (warm-up excluded), and how many failed (error, timeout, unusable reply). Failures are kept, not retried. |
| Degraded | Successful requests the adapter marked degraded (for example `no_geometry`, `output_truncated`, `unknown_tags`). The per-reason counts are in the summary. A degraded page is real output with a stated limitation, so it counts as OK. |
| p50, p90 | Latency percentiles by the nearest-rank method, over successful requests only, in milliseconds. Latency is the time of one request including the adapter's parsing. |
| Pages/min | Successful pages divided by the total measured request time, failures included in the time, at concurrency 1. |
| Similarity (n) | Mean text similarity over successful pages that have ground truth, with the number of runs averaged. |
| Similarity counting failures as 0 | The same mean with failed runs counted as 0, so an engine cannot look better by failing its hard pages. Shown in the reproduction facts. |
| Tables found / expected | Over runs of pages whose ground truth contains a table: how many responses contained one, as a table block or as table markup. Failed runs count as not found. Table blocks alone are also recorded, and the false-positive runs (a table where the ground truth has none). |
| VRAM peak (delta) | Peak `memory.used` seen on the GPU(s) while the engine started and ran, and the peak minus the baseline read after the previous engine was stopped and before this one started. |

### Similarity

Both texts are reduced to plain words: markup tags, table separator rows, list
markers and Markdown punctuation are removed, text is lower-cased and whitespace
collapsed. Similarity is `1 - editDistance / max(length)` in characters over the
two reduced texts, so 1 is identical and 0 shares nothing. A page whose reduced
text is longer than 12000 characters is recorded as not compared, not truncated.

This is a rough proxy and is limited in these ways:

- It ignores structure. A table with its cells in the wrong order, or a heading
  rendered as body text, can score the same as a correct one, and a different
  but equally valid reading order is penalized.
- It rewards matching the ground truth's wording and spelling, so a reference
  written by hand is itself a source of error.
- It cannot tell a missed word from a wrong one, and it says nothing about
  bounding boxes.
- It is not a layout, table-structure (TEDS-style), formula or reading-order
  metric. IBM's and Baidu's published numbers use their own metrics, datasets and
  settings; they are not comparable to these figures and should not be set beside
  them.

### Tables

The check asks whether a table showed up, not whether it is right. A table is a
Markdown pipe table with a header separator row, an HTML or OTSL table element,
or a table block in the response. Cell contents still count toward similarity,
but their arrangement does not.

### VRAM

The reading is the whole device's `memory.used` from `nvidia-smi`, summed over
the sampled GPUs. It includes anything else running on the card, so benchmark on
an otherwise idle GPU. vLLM reserves its configured fraction of the card up
front, so the peak mostly reflects that setting (`--gpu-memory-utilization`),
not how much memory the model needs. Treat it as "what this configuration takes
from the card", and use the delta to see what the start added. It is sampled
periodically and can miss a short spike. When `nvidia-smi` is missing the VRAM and
GPU fields are `null` (not zero) and the summary says so.

### Latency and throughput

Latency includes everything between sending the request and receiving the
adapter's result, on the same host as the engine. The first request to a cold
engine is slower; the warm-up discards one. For small page sets, use `--repeat`
so percentiles rest on more than a handful of points. Results from different
GPUs, drivers, images or page sets are different experiments: compare only
summaries whose GPU, image digest and page-set hash agree.

## Reproducing a result

A summary line names the image digest and its source, the model id, the citadel
version, the GPU and the page-set hash. To repeat a run, use the same image (by
digest), the same model, the same citadel version, a card of the same model with
a comparable driver, and a page set whose hash matches the recorded one. The
page-set hash covers the page images and ground-truth files by content, so it
does not change with file location.

## The bundled sample

`--sample` writes four synthetic pages and their ground truth to
`<out>/sample-pages`: a memo, a table, a checklist and a mixed page, drawn in a
bitmap font from text written for this purpose. They exist to exercise the
harness and to give a first run that needs no documents. They are too few and
too clean to say anything about real documents. The real benchmark set is chosen
by the operator. `bench.GenerateSample` produces them and a test pins the
committed files to it.
