# Local GGUF fit plan

Run `citadel local models plan <Hugging Face repository or link> <quantization>` before pulling a model. The command pins the repository to a commit, reads a bounded prefix of each selected GGUF file, and reports a memory estimate. The prefix may include the start of the weight data; the command does not download the complete model or start an engine.

If the link points to a base checkpoint without GGUF files, the command searches the Hub for a conversion tagged as a quantization of that base model. The output identifies the selected conversion repository, commit and files. The command currently makes a fit recommendation only for the `qwen4exp` architecture. Other architectures are refused until their KV cache and offload rules are modeled.

The default context is 32,768 tokens. Set `--context` explicitly for another length. The plan counts routed expert tensors separately from always resident tensors, keeps `per_layer_token_embd.weight` disk backed, and includes a vision projector when `--images` is true. It uses currently available GPU memory, system RAM and disk, with reserves for runtime buffers and other applications. The fit tier is an estimate; actual memory use and speed must be confirmed when the model loads.

On Windows, the GPU probe reads the installed NVIDIA tool from standard locations. If free GPU memory cannot be detected, `--gpu-free-mib` and `--driver` allow an advisory plan with values supplied by the operator. The command never treats an advisory override as a measured hardware fact.
