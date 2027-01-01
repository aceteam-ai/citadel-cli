# Local GGUF fit plan

Run `citadel local models plan <Hugging Face repository or link> <quantization>` before pulling a model. The command pins the repository to a commit, reads a bounded prefix of each selected GGUF file, and reports a memory estimate. The prefix may include the start of the weight data; the command does not download the complete model or start an engine.

If the link points to a base checkpoint without GGUF files, the command searches the Hub for a conversion tagged as a quantization of that base model. The output identifies the selected conversion repository, commit and files. The command currently makes a fit recommendation only for the `qwen4exp` architecture. Other architectures are refused until their KV cache and offload rules are modeled.

The default context is 32,768 tokens. Set `--context` explicitly for another length. The plan counts routed expert tensors separately from always resident tensors, keeps `per_layer_token_embd.weight` disk backed, and includes a vision projector when `--images` is true. It uses currently available GPU memory, system RAM and disk, with reserves for runtime buffers and other applications. The fit tier is an estimate; actual memory use and speed must be confirmed when the model loads.

On Linux, the GPU probe reads free memory and driver version from `nvidia-smi` on `PATH`. On Windows, it reads the installed NVIDIA tool from standard locations. If free GPU memory cannot be detected, `--gpu-free-mib` and `--driver` allow an advisory plan with values supplied by the operator. The command never treats an advisory override as a measured hardware fact.

## Using a running model from agent apps

While `citadel local models run <gguf file>` is serving, it publishes an owner-only record (`engine.json`) in the local model state directory, naming the loopback port, the key file and the model id. The model id is the one the engine serves: `--alias` when given, otherwise the GGUF file name without its extension or shard suffix. The run removes the record when it stops, unless another run has replaced it.

`local_list_models` and `local_chat` (in `citadel local mcp` and `citadel mcp`) list this engine as `llamacpp-local` and call it with its key. A record counts only while the engine on the recorded port accepts that key and reports that model id, so a record left behind by a killed run is ignored. The key is sent only to that engine, never to other local engines, and never appears in a listing.
