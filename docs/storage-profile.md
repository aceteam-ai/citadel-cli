# Storage worker profile

`citadel work --profile storage --storage-state-dir /data/citadel-state --workspace /data/archive` runs an API-only storage worker. Both directories must exist. The state directory holds the enrolled `config.yaml`, `permissions.yaml`, the worker lock and heartbeat marker. Keep it on a persistent data volume with owner-only access; the worker refuses to fall back to a home directory or invent a second node identity.

The profile serves `FILE_LIST`, `FILE_READ_BYTES_RANGE_V2`, `OBJECT_PULL`, and `RESOURCE_SNAPSHOT`. The resource snapshot reports the workspace filesystem's disk capacity without probing GPUs or containers. It does not register whole-file reads. The file jobs require `files: true` in the live node permissions; revocation removes them from capability advertisement and execution. `OBJECT_PULL` still enforces its own HTTPS, size, and safe staging checks.

`OBJECT_PULL` runs on the bounded heavy execution lane, leaving the fetch loop free for other jobs. Before making an HTTPS request it requires space for `max_bytes` plus at least 2 GiB of workspace headroom. On filesystems that support allocation reservation, it reserves `max_bytes` on the anonymous staging file and rechecks the remaining headroom. Unsupported reservation falls back to the conservative free-space check; a failed transfer closes the anonymous file and releases any reservation.

The worker accepts only `--workspace`, `--poll-ms`, and `--max-retries` among work flags. It uses one execution slot and a 64 MiB Go memory target. No gateway, terminal, managed service, desktop, GPU detection, or mesh startup path is entered. It polls the node's pinned API queue and attempts the outbound WebSocket wake path. A heartbeat advertises only the storage handlers and workspace disk capacity.

The profile requires an existing enrolled device API credential and platform node ID in the state directory. Provision those through the approved enrollment flow before starting the worker. No-mesh platform authorization and storage-appliance RSS must be checked in the deployment environment before changing a production node's mesh configuration.

The existing platform `/nodes/{id}/files/read-binary` route dispatches `FILE_READ_BYTES`. This profile deliberately does not serve that whole-file job. The route needs a range-read variant or a separate decision to permit bounded whole-file reads before binary preview can work on storage nodes. Keep this as a C2 acceptance gate.
