# Media job templates

`video-frames` is a compiled-in `RunNodeJob` handler. A Flow uses the existing
`RUN_JOB_TEMPLATE` dispatch with `runner.kind: "builtin"` and
`runner.handler: "video-frames"`. The owner registers its manifest and approves
its content hash on the executing node after installation; installing the
binary does not register or approve templates.

`media-fetch` is unavailable. A fetch subprocess needs OS-enforced network
confinement and a public-destination check on every connection, including
redirects and helper traffic, before this handler can be enabled. The owner
must decide and approve that confinement design.

## Node dependencies

Install ffmpeg on the node's PATH. Commands use argument arrays and the existing
minimal environment, bounded log capture, process cleanup and resource limits.
Linux requires a delegated systemd resource scope. Frame extraction has a
two-minute deadline.

## video-frames

Supply exactly one node-local, self-contained MP4 in `input_files`, using the
standard `{node_id, node_path, path}` reference. Inputs are staged and hashed
through the existing workspace boundary; paths in params, traversal and
workspace-escaping symlinks are refused. MP4 preflight rejects external media
references; FFmpeg uses only the file protocol and forced MOV demuxing. Convert
other video containers to a self-contained MP4 before dispatch.

| Param | Contract |
| --- | --- |
| `timestamps` | Required array of 1 to 32 unique seconds, each in [0, 86400] |
| `candidates_per_t` | Integer 1 to 3, default 3 |
| `width` | Integer 64 to 1920, default 640; maximum output width |
| `jpeg_quality` | FFmpeg JPEG quantizer 2 to 31, default 4; lower means higher quality |

One candidate uses offset 0; two use -2 and 0; three use -2, 0 and +3 seconds.
Negative seek times clamp to zero and the reported offset reflects that clamp.
Times must leave room for the positive candidate before the end of the video;
a missing or empty frame fails the job. Images preserve aspect ratio with a
2160-pixel height ceiling and a 512 KiB size ceiling per JPEG.

Outputs include `frame-00-0.jpg`, one JPEG per candidate, and `frames.json`
(the flow's `frames_json`). JSON keys are decimal timestamp strings:

```json
{"10.5":[{"offset":-2,"data_uri":"data:image/jpeg;base64,..."},
         {"offset":0,"data_uri":"data:image/jpeg;base64,..."},
         {"offset":3,"data_uri":"data:image/jpeg;base64,..."}]}
```

The data URI bytes match the corresponding JPEG files, allowing a vision step
to select a candidate and a hosted page to embed it without external assets.
Fifteen timestamps with default candidates produce 45 JPEGs plus `frames.json`.
All outputs retain the standard seven-day artifact retention and lazy node-file
reads; data URIs live in the JSON artifact, not the worker result envelope.

## Verification

Focused deterministic tests cover the unavailable fetch handler, workspace
refusal, frame candidates and data URIs, and the 46-artifact result through the
live dispatch adapter. The opt-in `TestVideoFramesLocalPerformance` measures 45
real FFmpeg extractions against a generated local video. An approved Flow run
on an enrolled node remains an owner integration check.
