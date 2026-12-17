# Local model cache paths

Add an existing local directory before pulling a model:

```text
citadel local models cache add <path>
citadel local models cache list
citadel local models pull <Hugging Face repository or link> <GGUF quantization>
```

Paths are tried in the order added. A path can be a local Hugging Face hub
cache, a mounted network share, or a Windows UNC share. Citadel stores only the
path; access to a share uses the operating system's credentials. The pull still
contacts Hugging Face to resolve the repository and revision to a pinned commit
and file manifest. It then checks each configured cache before requesting model
file bytes from Hugging Face.

A Hugging Face cache source has `models--<org>--<repo>/snapshots/<commit>/...`
and `models--<org>--<repo>/blobs/<sha256>`. Citadel accepts a cached GGUF only
after computing its SHA256 and matching the manifest's LFS object ID. Snapshot
links must resolve inside that repository's cache tree. Missing or changed
files fall through to the next path and then to the guarded network download.
The model is copied into Citadel's private store before publication.

The same source can hold pinned engine archives in `engines/<sha256>` or
`engines/<sha256>.zip`. Those bytes are checked against the compiled size and
SHA256 before use. Cache paths do not enable automatic downloads.
