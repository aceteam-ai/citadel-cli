# Basalt on Windows

Basalt is an engine for NVIDIA Blackwell GPUs (RTX 50-series, compute capability
12.x). On Windows x64 it runs as a normal process, without Docker or WSL2. You
need an NVIDIA driver from the R580 branch or newer.

```text
citadel local models engine install --variant basalt
citadel local models run <path to a .basalt pack>
```

`install` downloads about 530 MB: the engine, NVIDIA's cuBLAS library and the
`uv` tool. Each is checked against a size and SHA256 compiled into Citadel. `uv`
then downloads a private Python and the server's packages, which are checked
against the engine's own lock file. Your own CUDA and Python installs are not
used or changed. The install is kept only if `basalt doctor` passes on this
computer. Everything goes under `engines\basalt` in the Citadel config folder,
readable only by you.

`run` serves the pack on a random local port with a new API key, and prints both
once the model is loaded. Loading a large pack can take several minutes. Press
Ctrl+C to stop the engine.

Citadel does not download `.basalt` packs for this command yet. Get one from the
model's Hugging Face page. This engine runs in your terminal only: the Citadel
worker does not start it or offer it to the fabric.
