# Packaged mesh feature selection

Refs #1884. Packaged CLI builds select the dependency's
`ts_omit_peerapiserver` feature tag. The CI draft builder, legacy recovery builder,
local Bash/PowerShell packaging scripts, desktop sidecar staging and optional Nix package use
the same selection. The updater's existing
version stamp, CPU limits, archive layout and signing/publication boundaries
are unchanged. No release or running worker is changed by this source update.

The pinned mesh dependency implements this tag through
`buildfeatures.HasPeerAPIServer`. With the server feature absent, its backend
does not initialize the optional peer API service or publish its service port.
The peer API client remains included. Citadel's status, control, gateway,
terminal and co-browse mesh listeners are separate and are not removed by this
selection. Citadel has no direct caller requiring the optional peer service.

This is a packaging policy, not a dependency fork, runtime switch, mesh UDP
policy or Firewall configuration. An unadorned `go build` retains upstream's
default feature set; developers reproducing packaged behavior must use the
same tag. Source selection does not prove that a shipped artifact has been
built, installed or accepted on a particular platform.

Offline release tests inspect the actual fake build invocations for all six
archives and both launcher builds. They also check all four script build paths.
The desktop staging shim tests check exact arguments for every supported target.
The optional Nix expression has a source contract for its declared tag; native
Nix evaluation/build and native PowerShell execution remain unverified. A tagged network test checks the
compiled server/client feature constants without
starting a mesh process or reading configuration. These checks are not native
setup or connectivity acceptance.

After an authorized release, an operator must verify the packaged worker's
listener inventory and Connect flow on a fresh standard-user Windows setup,
then verify status, gateway, terminal and co-browse connections. Check Linux
as well. Mesh UDP behavior and any remaining platform prompts must be recorded
independently; this change makes no claim that every platform prompt disappears.
Code visibility and browser first-run guidance remain separate #1884 work.
