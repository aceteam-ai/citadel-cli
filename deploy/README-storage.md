# Interim storage Docker Project

Use `storage.compose.yaml` in the Docker Project editor. It runs the existing release binary in a pinned Alpine base image; it does not build or publish an image.

1. Extract the release archive matching the appliance architecture, `citadel_<version>_linux_amd64.tar.gz` or `citadel_<version>_linux_arm64.tar.gz`. Point `CITADEL_BINARY` at its executable `citadel` file. The release build uses `CGO_ENABLED=0`.
2. Create a persistent state directory and one archive directory on the data volume. Set `CITADEL_STATE_DIR` and `CITADEL_ARCHIVE_DIR` to their absolute host paths. Make both writable by the fixed non-root UID/GID `65532:65532`; keep the state directory out of group/world write access.
3. Complete the supported device-code approval and enrollment flow so the state directory contains the node's `config.yaml` with a device API credential and platform node ID. Set `files: true` in its `permissions.yaml` using the node permission flow. The storage worker does not perform enrollment itself.
4. Set the three variables in the Docker Project editor and paste the compose file. Verify the project has no published ports, the binary mount is read-only, and the state and archive mounts point only to the intended data volume. Start the project after C2's no-mesh platform checks have passed.

For a syntax check before importing, run `docker compose -f deploy/storage.compose.yaml config --quiet` with the three variables set to synthetic local paths. A live smoke run needs a Docker daemon, an already enrolled disposable node, and a fake coordinator; do not use production credentials for it. The worker's memory and CPU limits are 128 MiB and 0.5 CPU; `oom_score_adj: 500` makes it a preferred kill target under host memory pressure. The root filesystem is read-only, the process is non-root with all capabilities dropped, and it uses bridge networking without published ports.
