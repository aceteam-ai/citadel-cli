# Media job templates

`media-fetch` and `video-frames` are compiled-in `RunNodeJob` handlers. A Flow
uses the existing `RUN_JOB_TEMPLATE` dispatch with `runner.kind: "builtin"` and
`runner.handler: "media-fetch"` or `"video-frames"`. The owner registers each
manifest and approves its content hash on the executing node after installation;
installing the binary does not register or approve templates.

## Node dependencies

Install ffmpeg and Node.js 22 or newer on the node's PATH, and install the pinned
Python dependencies into the node's managed media tool environment:

```sh
python -m pip install -r docs/media-tools-requirements.txt
```

The `default` dependency group includes the matching `yt-dlp-ejs` challenge
scripts. The runner explicitly enables Node with `--js-runtimes node:<path>`.
See the [upstream runtime instructions](https://github.com/yt-dlp/yt-dlp/wiki/EJS).
Keep yt-dlp and its default dependencies together when refreshing the pin;
automatic engine refresh and health reporting are tracked in #2776. The current
pin is the [2026.12.12 release](https://github.com/yt-dlp/yt-dlp/releases/tag/2026.12.12).

Commands use argument arrays, ignore yt-dlp configuration and plugins, and never
accept shell commands or arbitrary command options. Children use the existing
minimal environment, bounded log capture, process cleanup and resource limits.
Linux requires the same delegated systemd resource scope as other media builtins.
The fetch deadline is ten minutes; frame extraction has a two-minute deadline.

## media-fetch

Params are a closed object:

| Param | Contract |
| --- | --- |
| `url` | Required HTTP(S) URL, without embedded credentials |
| `max_height` | Integer 144 to 4320, default 720 |
| `audio_only` | Boolean, default false; return audio without video |
| `info_only` | Boolean, default false; takes precedence and downloads no media |

No input files are accepted. Outputs are standard workspace-backed artifacts:

| Mode | Files |
| --- | --- |
| Default | `video.mp4`, `audio.m4a`, `info.json` |
| `audio_only` | `audio.m4a`, `info.json` |
| `info_only` | `info.json` |

`info.json` contains title, uploader, description, duration, language, categories,
tags and chapters when yt-dlp provides them. Transport URLs, cookies and headers
are excluded. The Flow can read this artifact as `info_json` before choosing
whether to download. `video.mp4` and `audio.m4a` correspond to `video_mp4` and
`audio_m4a` in the consumer flow. Default downloads select MP4 video up to the
requested height with M4A audio. Audio-only downloads select an audio stream and
convert to M4A if needed. The per-download file limit is 2 GiB, with four parallel
fragments and bounded retries. Playlist processing is limited to one entry.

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

Focused deterministic tests cover both fetch modes and defaults, metadata
filtering, URL validation, workspace refusal, frame candidates and data URIs,
and the 46-artifact result through the live dispatch adapter. The opt-in
`TestVideoFramesLocalPerformance` measures 45 real FFmpeg extractions against a
generated local video. Public-video download timing, a home connection's
sub-minute fetch target and an approved Flow run on an enrolled node remain
owner integration checks.
