// Code generated from git history of services/compose/*.yml. DO NOT EDIT BY HAND.
// Regenerate with: go run ./services/compose/genhashes (or the shell snippet in PR #426).
//
// KnownComposeHashes maps each citadel-owned service to the set of sha256
// hashes of every compose template content that a prior citadel binary shipped
// for it. Used by internal/composerefresh to safely bootstrap pre-#426 nodes
// that carry no .citadel-managed.json stamp: an on-disk file byte-identical to
// one of these is provably citadel-written (never operator-edited), so it is
// safe to re-materialize; a file matching none is preserved as an operator edit.
package services

// KnownComposeHashes is the historical-template allowlist (see file header).
var KnownComposeHashes = map[string]map[string]bool{
	"ollama": {
		// Ollama image pinned by digest to 0.40.25 (Linux and Darwin variants).
		"cbf3798f9ce4472e371ae0df4f5ca315df6fa1111224f09f42cf5bfa639e3dc4": true,
		"1c2acf1fa0e8819d18550d5b7cf34d27e91c88aea178814bd067774e19a497a7": true,
		// Loopback defaults on the floating :latest tag (Linux and Darwin variants).
		"cabf98494c3df215ea365881724be09babe157458bb6eb310525d7a49d3b7d56": true,
		"d8e6a39e54e2bd1504d42b71eadcb03495560cf4d7af0f87662944e678d45034": true,
		// #1531 shared CPU template documentation, Linux and Darwin.
		"b2bb8d68c3a7638a6cf534ed8527466928888bfd8c7c09e9e8226db20f4d014c": true,
		"423edb3435749d6b1c4047b9bfdd2851be733e42e28f189a913701b0aa491e97": true,
		"7e97a822ad30ef8a2cc8e2c20096b24f95a12742bbe533c7bb7de43d37404869": true,
		"fdd34b5e8019bac3330ce25e763135250d1e4ad732109aa10a6e15f2fa16b09d": true,
		// aceteam-ai/aceteam#9523: documents why ollama is NOT loopback-bound
		// (unlike its siblings below); no functional change.
		"6d0779e549255b52eb40d4f78a0a581a9cabf2bd712f645a2eae00a3fa8c7583": true,
		// aceteam-ai/citadel-cli#1023: bind hatch defaulting to all-interfaces
		// (${CITADEL_OLLAMA_BIND:-0.0.0.0}), tightenable via `bind: loopback`.
		"de8c7513caf02c4685d69fa8b28c4a5d2cfb97897ac6463ed970fd830908c1bd": true,
		// aceteam-ai/citadel-cli#1048: historical CPU variant, now shared with Linux
		// (compose/ollama.darwin.yml, GPU reservation dropped). Registered so a
		// node's composerefresh recognizes the materialized variant as
		// citadel-written; pinned by TestKnownComposeHashesCoverDarwinVariants.
		"35eded55d912833bb7076c144ed58722a72019c471817de75cd40dc4ff6e7a5b": true,
		// citadel-cli#1188: explicit docker.io registry (linux + darwin).
		"756169d49cbc99b77f89ac6512597690d45abd8c018a61ff7f9f11c1521400e8": true,
		"820145af6625731c91da613c0fab47d04a973b7529fa029cc1af05e51bb6eae3": true,
		// citadel-cli#1209: key-only OLLAMA_MAX_LOADED_MODELS environment entry
		// (linux + darwin), injected only when ollama_max_loaded_models: is set.
		"3fdd289266040a94f4b37211d352be156e0f24cc6c5992ee95b9e4182c41041d": true,
		"36a620df59728701394cefd54ab7f27bb1605b09a088713a24ef2db654b8b1c3": true,
		// citadel-cli#1258 review fix: documents explicit-empty normalization
		// (linux + darwin); semantic policy change is in the Go env builder.
		"bd7bc9fc5e040e41ec2b85dadd8b9e28f6a6d570d2fb5eb27cf905dfbfb3e28e": true,
		"75c1ac0a8b3af9d8cf8e344c389ebe2ef7289148296e03d70013eb9bb8df81e8": true,
		// citadel-cli#1560: key-only OLLAMA_KEEP_ALIVE environment entry (linux + darwin).
		"6840cac7aed4088861c4a3c8e4043aa1eb6eb1118563cfb2a761a373b2062102": true,
		"b2803792f706393d39078d0d0c56d1640625bba1050591a82eafb2a46f867b63": true,
	},
	"vllm": {
		"07588f4ef245f011396874bcdd7c6aa0c463a356c5f6601618c3b4e213be812a": true,
		"a0c1a0a6bd20054021e1d353b725e7104709326f6d9284c9649a356eab5917b8": true,
		"1f8a0b2fc4f49467eec8e9dab860cfae45977634c081f564a796546357f88c94": true,
		"3c19a64a6c7b5f46fac4e621b42cf9505f913759c0fe0bfb10f267b42b3782e9": true,
		"5a6291887c9a317a19b03390a9f9d0cf2cccb2464fb06023927f1ff6095606f6": true,
		"ad24ce421c2358d3214b71efcb57ae2e1d902c44af052e67267e1b5010761f9c": true,
		"af0d1ba61ce68f9ab3ba0811bf0521b6e2af7c868a05051e80288c0f53735258": true,
		"b9d3f74f83089cba9cf7dfc36cdabd18def5f3b17f2a2718ed3125aa34fed593": true,
		"bee8e52e0a1e2cbd47450edb4731f5b63fbc1e5e717e7cc088e5405e6e548afa": true,
		"e24ce8d2eee81f868d4e0d56324726c982d5a7e472eb82fcad54227883051d1e": true,
		"faafb47b3ce0e7755a773177a80597defa7ee59a07d97285f55425ebe7910ef3": true,
		"fbb22432970140a45794760f0775be51d40555aa66aa3a96142b91438776a2ae": true,
		// aceteam-ai/aceteam#9523: loopback-only host publish (127.0.0.1).
		"58b4576aa49864067d040e719c929f8d19ee74ca137c4c83350f9c3c3f71df54": true,
		// aceteam-ai/citadel-cli#1023: bind hatch (${CITADEL_VLLM_BIND:-127.0.0.1}).
		"937570137f5758ddd72fd20d0d24e5b78c84ae31e486cf34c9b89bd4c1fb8a19": true,
		// citadel-cli#1188: explicit docker.io registry for Podman.
		"9237f28c7c3f0b2a210ca63ee5a871042e722ff226fa34473be0bc0280d34440": true,
	},
	"llamacpp": {
		// Build b13499 pin (Muse Glimmer 1.5), CUDA and CPU.
		"7b4226975b14a5da927ad447a075a195eddf17f8dd917739118fe035be1935eb": true,
		"d650bc278a3e22c5e4644fac956dd2e3c13a5ec57a4111f2bae4a6d089d1df29": true,
		// #1531 shared CPU template documentation, Linux and Darwin.
		"e6050ee77a6341b40e63a5596ec1a1cc7b5507af69158c3dc9ab7d645e594372": true,
		"03985065ef91d7ea3a512b3dc3029f08e57ca72a9d6ac96e5a6c3d52d1d9f249": true,
		"2fcefa5327f63af9d1d2fbac8e44f92ac44ca595d9fcd1cb27ec42498f084061": true,
		"586347f463e368ff0c9d81f911c935cc8816851be64a20cb14d2b3eb0252251b": true,
		"b0977ce71d1572e45ff818068ebd84cfb4aff57cf51f116cc8a51d3c4d9d65ca": true,
		"b3bbfbe895ee67e0ea60da4151ef3ef40158941e892a94a8b01f05e6d36bb2ea": true,
		// citadel-cli#685 §1a: adds the optional LLAMACPP_MODEL --model flag,
		// via three non-nested substitutions (see llamacpp.yml's command
		// comment for why nesting a $VAR inside another substitution's
		// alt-text was replaced before merge -- PR #905 review).
		"ea38cf731d5330b96aacee62ad787b1b2ebfd1679df01b508a08638acb4f01f2": true,
		// aceteam-ai/aceteam#9523: loopback-only host publish (127.0.0.1).
		"73503ad8531bffd4bcf1774d81ddf5e53e4c34b3ab0ea23c64cd1e0ac638d680": true,
		// aceteam-ai/citadel-cli#1023: bind hatch (${CITADEL_LLAMACPP_BIND:-127.0.0.1}).
		"a093bfc26312a2c1fdf79b03fa5712154d586e94948c635d4a3db91ed84c6866": true,
		// aceteam-ai/citadel-cli#1048: historical CPU variant, now shared with Linux
		// (compose/llamacpp.darwin.yml, GPU reservation dropped + :server CPU
		// image). Registered for CPU-template refresh; pinned by
		// TestKnownComposeHashesCoverDarwinVariants.
		"097cdb8500b3f9b5e2c2f018a5124578744e2e0364a5b9c3e390239af8ef12c3": true,
		// aceteam-ai/citadel-cli#2200: manifest extra_args via
		// ${CITADEL_LLAMACPP_EXTRA_ARGS:-} (CUDA template, then CPU variant).
		"52f28350072b40e8f945961ce30cc64143a494880aded9d38a72d47b5b80a240": true,
		"82c7e082ff1276a1a70cdc10b8558eae23516acf972997f8fc30506bb30acfa5": true,
		// aceteam-ai/citadel-cli#2202: engine image pinned by digest (CUDA
		// template, then CPU variant). The two hashes above stay known so an
		// unedited template from the previous release is refreshed in place.
		"d4f6f3ef9ba8b04c6e9d54d4dcaf93173e35a27cde8c79439ad44bbc0ef479cb": true,
		"1bc2b6190ae85cf4731f5b347902bf96c2954426a50d67ac52a49a91e9c5a89a": true,
		// aceteam-ai/citadel-cli#2203: operator-configurable model store via
		// ${CITADEL_LLAMACPP_MODEL_STORE:-~/citadel-cache/llamacpp} (CUDA template,
		// then the shared CPU/darwin variant).
		"f74436175f07a68980eeb1e098718e99530786e7297c8f7ba84567b3b99ed173": true,
		"5f4ea6e2d4e41ae7946aca5055de614cca6369c7666a255129907d790828d486": true,
		// aceteam-ai/citadel-cli#2171: manifest memory_limit via
		// ${CITADEL_LLAMACPP_MEM_LIMIT:-0} (CUDA template, then the shared
		// CPU/darwin variant).
		"c808ccc66b880067ca8be99ae4c7005babc79e1f3c8cbdace85971c5fcdbaf54": true,
		"db8dfca7bd16dd97a7c2dab0f4689c8dca38394f8f779d1af2605eaca20f9d81": true,
	},
	"sglang": {
		"2531d9e78484785543f196082ce38e46ef21dd1d6cd380b69665c331bc21acfb": true,
		"2e46554d84a142f549b0481b068b14d2bc65fd02829956ea2288c089b5ad518a": true,
		// aceteam-ai/aceteam#9523: loopback-only host publish (127.0.0.1).
		"53bb28a964349de503495857d0f73368a0489109f273822ee5b91c87dacb6f1f": true,
		// aceteam-ai/citadel-cli#1023: bind hatch (${CITADEL_SGLANG_BIND:-127.0.0.1}).
		"59af61468b3d158164e9725ed57f6fbadef160e58d7e707da13d8cc71f35689e": true,
		// citadel-cli#1188: explicit docker.io registry for Podman.
		"b4a7d3a0a751bb14a373b0fc498757669dbe4c71bb6e24f7fa19c33e99c1897d": true,
	},
	"extraction": {
		"3f7f02536458773d7f8b22da3e7d4213b943db47c457ce669d9270ff2e0a7260": true,
		"62e82d9afdd1fb109942a71d6f33f9289af21e9391091f5f33103423ee4f854c": true,
		"9f826faa089bf5cba91c9437c1d9feb9e376332f15cdd6fb21539e80ebf3d45e": true,
		// aceteam-ai/citadel-cli#1060: bind hatch (${CITADEL_EXTRACTION_BIND:-127.0.0.1}).
		"5f3ffcbf8256d40c5abfa26302a09b2618593edca5a4380ab03b17c8420d13e7": true,
	},
	"transcribe": {
		"26407f6fde85b0f6af362b25e23b1b3be3342ecc4f47ac38ee43abf96bd719ee": true,
		"e365f728ef81782455a2a18a00a6f7e41d377ae2375d6f6660816cc7f3e0c77d": true,
		// citadel #1045: documents the per-request model_size override (on-demand
		// model loading); WHISPER_MODEL stays the fallback default. Comment-only
		// change to the template.
		"8afe0d514760ab96a5289f1b56de278e7d57af761de716aeb76e1d41c29ebdbf": true,
		// aceteam-ai/citadel-cli#1060: bind hatch (${CITADEL_TRANSCRIBE_BIND:-127.0.0.1}).
		"6e6ac50fcc5b911e08931759f0e4a0f5b622b66c5d034e065adb6461e2b9daa7": true,
		// citadel-cli#522: gated speaker diarization with retryable fallback.
		"b5d09243cf6183c8eaae38caa0746fdf4990c0a79c5bc32502e29a14935eb82b": true,
	},
	"diffusers": {
		"3f2059400959adcc0f55ea8134cb492530ca65d4faf51778a68f35d0d5d9c93a": true,
		"6d57a7a04565fe8954ffe2a2b364813ec2fe700b06f2dfb05567a1a33662d445": true,
		"81bac6f3c78623c1c08761b1fb99718717e84891459cc50d012d02e88cdd32f7": true,
		"83842c7faf86de64d7728e0178690f69a0819354d0f290edbcf3d40ea5f01807": true,
		// citadel #958: adds the DIFFUSERS_VIDEO_MODEL passthrough env var
		// (text-to-video, Wan2.1) alongside the existing DIFFUSERS_MODEL one.
		"91649ba0dc4f9817c05782ea90066f601f8ba0b1d86584cb03dcd6ed7ea7fbcc": true,
		// aceteam-ai/citadel-cli#1060: bind hatch (${CITADEL_DIFFUSERS_BIND:-127.0.0.1}).
		"55a62093c8cfdb8fd0165cf4ad35d34fa1a916c673927abfa737a8a9298528d0": true,
		// citadel-cli#1335: per-request image model selection env passthrough
		// (DIFFUSERS_ALLOWED_MODELS / _VRAM_BUDGET_GB / _QUANT / _WARM_WAIT_SECONDS).
		"8fe0987b5ef79d4111ef878867fe357166688b7b8ebd3d6b16fe90efb2791a73": true,
		// citadel-cli#1335 review: FLUX.2-klein-4B default model, residency,
		// backoff and free-disk-floor env.
		"93385effc412fe5dbb7e8d321f5a35dc11d59a6dd30a2dc0771941243fa07a34": true,
		// citadel-cli#1346: image pinned by digest instead of the floating :latest.
		"4e96fcad81ed6e11534f3300de593db0ac47d385cba4aae5149c5d83ade41b9f": true,
		// citadel-cli#1383: idle-unload and explicit image/video pin environment.
		"f64ec83ab86d0070f289a39d93e30d9a1c841cfb4d7dae831986e8dd6d2225b1": true,
	},
	"llamampere": {
		// aceteam-ai/citadel-cli#2612: first template.
		"d6acfc2052ef9609f629e79d72a07b7b20066e1aeca863ca6d388852134b1bcc": true,
		// aceteam-ai/citadel-cli#2171: manifest memory_limit via
		// ${CITADEL_LLAMAMPERE_MEM_LIMIT:-0}.
		"117c724bf30a64f666e55efe4ef15119719ad0508dca33edfedfea8d65da090f": true,
	},
	"bonsai": {
		"124af757f45e93b689bc6a59f08187d48f59c0e62eb2d10c6a006c8ac4d24609": true,
		"50132811ec60f1d628599cd0c971cb2732087ee11bca58a3bda1312a8ef13ff0": true,
		// aceteam-ai/aceteam#9523: loopback-only host publish (127.0.0.1).
		"a97ea6b823df5fde3cb20c8d53d2e486b55833900a949f49851bb934405bb78d": true,
		// aceteam-ai/citadel-cli#1023: bind hatch (${CITADEL_BONSAI_BIND:-127.0.0.1}).
		"3eebefe135279f62e56d984de0454c9ba69c20c3d8c9af848a78861c738948af": true,
		// citadel-cli#1188: explicit localhost/ tag for the local build.
		"73bb0598090577df97ef92d568b8744920c82a0ea1bfdd0c45ccc3ec00db1168": true,
		// aceteam-ai/citadel-cli#2200: manifest extra_args via
		// ${CITADEL_BONSAI_EXTRA_ARGS:-}.
		"d7e1de9323ea18612ee9b45f01394485bec2e40e8ca7427baab721d4fc6eceec": true,
		// aceteam-ai/citadel-cli#2203: operator-configurable model store via
		// ${CITADEL_BONSAI_MODEL_STORE:-~/citadel-cache/bonsai}.
		"9ffe1eb03eca71597eb27a4698e9bc17496ac77f0976ca8f43c4df90ff00a50c": true,
		// aceteam-ai/citadel-cli#2171: manifest memory_limit via
		// ${CITADEL_BONSAI_MEM_LIMIT:-0}.
		"380edd68d54c01736297812b1c1058c305460364bdb27e7ca76c7c93872fd2b8": true,
	},
	"kokoro": {
		"3ce764e232b286c75f776872bb3554e15b2e03b229863abce271324a815ab777": true,
		// aceteam-ai/aceteam#12088: reviewed Kokoro OCI index digest pin.
		"584f4f21e627ec4869bab8ec4263eaba5275d3e50bac8b69e4b320bdaac89575": true,
	},
	"tei": {
		"274a82d682918124ae2472413b3a2246cd99c706b225cd6c4806505a230d44ca": true,
		// aceteam-ai/citadel-cli#1269: GPU-aware image tag
		// (${CITADEL_TEI_IMAGE_TAG:-cpu-1.6}) + opt-in CPU thread count
		// (${CITADEL_TEI_NUM_THREADS:-1}); --dtype float32 preserved on both paths.
		"81a1ef70f613f18c72ce9d7d68f523d4fb9d50b2348dc014719f2942433e4b6d": true,
		// citadel-cli#1918: neutral wording in the embedded compose comment.
		"9292268ccf61886bbba4aad8bcb04963dfccc33d32e7b69eb8958f05bd3ee563": true,
		// Pin the gte-multilingual-base revision: upstream's 2026-11-21 config
		// change makes TEI 1.6 refuse to load the model from "main".
		"4de1fdcc119020c0eee39060de2baae0492917da514c958ddbab0df589e5e3e4": true,
	},
	"unlimited-ocr": {
		"2f1e1f1ffae72db007b65d1b8d275f69c33c0c7e3207f8139ee8c2c1c8d2c9c0": true,
		// aceteam-ai/aceteam#9523: loopback-only host publish (127.0.0.1).
		"75fe75f1342aedc35fad293a8836baab47048c00f35c6dab0b3c288282fc73e0": true,
		// aceteam-ai/citadel-cli#1023: bind hatch (${CITADEL_UNLIMITED_OCR_BIND:-127.0.0.1}).
		"baa1d24e1729af469aaf3cd6b7e171b73dcf8e99dfce99cb8209fa83bbc9b387": true,
		// citadel-cli#1188: explicit docker.io registry for Podman.
		"a1d9dc59a39103e6a2fcc971a748ea7da3d070bca5927cb2c05a4dc8c209bf8c": true,
		// citadel-cli#2347: build a derived image from the digest-pinned base
		// and install the modeling code's missing addict/matplotlib packages.
		"8dcd56ce662a1f640d578713b7ce30b093e0114199ea023751a77a8e8f3e8c2c": true,
	},
	"omnivoice": {
		"5a58ceded5200f2dd1d67a199b407edddd3bfe1bd91dd2700cbbed55ee2abe39": true,
	},
	// citadel-cli#1027: the sanotts (sanoTTS edge TTS) engine, second consumer
	// of the CIS tts image. First template shipped by this binary.
	"sanotts": {
		"c8c72f0407830e4764f65605dd445ed636c6c3e8ff0cf4f4b8c140092b2024c6": true,
	},
	// citadel-cli#2298: the granite-docling document_parse engine.
	"granite-docling": {
		"257fc6b57c5e8fb8c60698054c6d1457f3d0742d4c5a0661d7bd81c727e10006": true,
	},
	// citadel-cli#2613: the basalt engine for Blackwell GPUs.
	"basalt": {
		"958a674e51f15ab3b326cff573ec5110ba8bef888805928512eea3b5a9c9d633": true,
	},
}
