# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **compose** — Report why a service failed to start.
  `Engine.ComposeServiceReport(ctx, project, service, opts)` returns
  the service container's state, exit code, restart count and last
  output lines. `compose.PartialUpError` gains `Project`, so a caller
  can pair the two: `errors.As(err, &partial)`, then
  `ComposeServiceReport(ctx, partial.Project, partial.Failed, …)`.
  The lines are bounded by `runtime.LogTailOptions` (at most `Lines`
  lines and `MaxBytes` bytes, newest kept, `Truncated` set when older
  output was left out) and keep their stream.
- **runtime** — `runtime.LogTailer`, an optional backend interface:
  `ContainerLogTail` reads the end of a container's output, split into
  stdout and stderr lines, without reading all of it. The docker
  backend implements it (the daemon's `tail`; a TTY container's output
  is all stdout). Its lines are ordered by the time the daemon read
  them, not by where the daemon's log stored them, and the bound is
  applied after ordering. The daemon reads the two streams separately,
  so lines written close together on stdout and stderr can still be
  out of order. `ContainerDetails.RestartCount` reports how many
  times the daemon restarted the container under its restart policy.

- **runtime** — `MountSpec.BindPropagation` sets a bind mount's mount
  propagation (Docker's `BindOptions.Propagation`: `rslave`, `rshared`,
  …). The older `Propagation` field is Docker's bind *consistency* and
  keeps that meaning. Compose sources carry it too: an extra bind's
  propagation becomes the service volume's `bind.propagation` on both
  backends.
- **events** — BuildKit build output says which step and stream it
  came from. `events.BuildLogEvent` and `events.BuildLayerEvent` gain
  `Vertex` (the BuildKit vertex digest) and `VertexName` (e.g.
  `[2/3] RUN make`), so log lines can be joined to their step even
  when stages run in parallel; `runtime.BuildEvent` gains `Stream`,
  `Vertex` and `VertexName` to carry them. Classic builder output and
  image pulls leave them empty.
- **events** — Feature install steps say which feature they install.
  In a BuildKit feature build, `events.BuildLogEvent` and
  `events.BuildLayerEvent` of a step that installs a feature carry
  `Feature`: its ID as written in `devcontainer.json` (e.g.
  `ghcr.io/devcontainers/features/go:1`), or in the `dependsOn` that
  pulled it in. Every other step, and classic builder output, leaves it
  empty.
  `feature.BuildPlan.StepFeature` maps a BuildKit step name of the
  generated Dockerfile to that ID.
- **events** — Dropped events are counted and reported. The engine
  still never blocks on a full events channel, but a consumer can now
  tell what it missed: `events.BuildCompletedEvent.Dropped` is how many
  of the build's events were lost on the way, and events lost anywhere
  else (a failed build's output, a dropped `BuildCompletedEvent`, any
  other event) are reported by an `events.WarnEvent` with Code
  `events.WarnCodeEventsDropped` and the count in its new `Dropped`
  field, sent ahead of the next event that fits or when the operation
  ends. In the runtime, `runtime.BuildEvent.Dropped` carries the events
  a `BuildImage`, `PullImage` or `ComposeUp` call dropped, on its next
  delivered event.
- **events** — Progress meters in build output are folded or flagged.
  A line redrawn with bare carriage returns (`50%\r100%`, as `apt-get`
  and `curl` draw their meters) is emitted once, as its final state,
  instead of once per redraw; `\r\n` is an ordinary line end, and a
  redraw that only wipes the line (spaces or a clear-line escape) does
  not replace the state before it. An unterminated line that keeps
  redrawing holds only its latest state, within the existing 16 KiB
  line cap. Meters drawn with plain newlines are still emitted line by
  line, and lines of wget's dot meter are marked with the new
  `Progress` field on `events.BuildLogEvent` (and
  `runtime.BuildEvent`), so consumers can fold or hide them. This
  applies to BuildKit output and to the stdout that `ComposeUp` streams;
  compose stdout lines are now capped at 16 KiB too. Classic builder
  output is folded within each message the daemon sends.
- **lifecycle** — Lifecycle commands' output is streamed as
  `events.LifecycleOutputEvent`s, line by line, whether the command
  succeeds or fails. Each event carries the phase, the stream and, for
  the object form of a command, the new `Name` of the command that
  wrote it. Lines are split as build output is: partial writes are
  joined, lines are capped at 16 KiB, carriage-return redraws are
  folded and the new `Progress` field flags progress-meter lines.
  `initializeCommand` output is reported when the host command exits.
  `events.LifecycleCompletedEvent.Dropped` counts the output events the
  caller's channel had no room for.
- **lifecycle** — `Engine.RunLifecycleWithOptions` takes
  `RunLifecycleOptions.Events`, so a phase run on its own emits the
  same start, output, skipped and completed events as `Up`.
  `RunLifecycle` is unchanged and still emits none.

### Changed

- **lifecycle** — `LifecycleError.Stdout` and `Stderr` of an in-container
  command keep at most the last 64 KiB of each stream, starting at a
  line start when one is near; they held all of it. The whole output
  reaches an events consumer as `events.LifecycleOutputEvent`s.
  `initializeCommand` errors keep what the `HostExecutor` returned.

### Fixed

- **build** — BuildKit log lines are whole and keep their stream.
  Output that BuildKit sends in chunks ending mid-line is buffered per
  vertex and stream and emitted as one line, instead of one event per
  fragment. The rest of an unterminated line is emitted when its step
  completes or the build ends. A line is capped at 16 KiB (longer ones
  are split), and at most 64 unterminated lines are held at once.
  stderr output is reported with `Stream: "stderr"`; it was always
  `"stdout"`.
- **events** — A build's last events keep their build's `Source`.
  Build events were tagged with a source when they were translated,
  not when they were sent, so events of one build still buffered when
  the next build started were reported with the next build's source.
  Starting a build now queues its source behind the events already
  sent, so each build event keeps its build, and build events stay in
  the order the runtime sent them.

- **feature** — feature install scripts get `_REMOTE_USER` and
  `_CONTAINER_USER`, as the dev container spec requires. Scripts that
  check them (azure-cli's, common-utils') stopped with "Feature script
  must be executed by a tool that implements the dev container
  specification". `_REMOTE_USER_HOME` and `_CONTAINER_USER_HOME` are now
  those users' homes; before, both were root's. `containerUser` defaults
  to root and `remoteUser` to `containerUser`.
- **compose** — a service volume's `bind.propagation` is no longer
  dropped: the native orchestrator passes it to the container, and the
  shell-out backend's run override keeps it on the volumes it rewrites.

## [0.5.6] - 2026-11-19

### Security

- **build** — a `build.dockerfile` outside the build context is read
  from the host only if it resolves, after symlinks, to a regular file
  of at most 1 MiB inside the workspace (`LocalWorkspaceFolder`). Since
  v0.5.5, whose `build.dockerfile` fix below (#156) added
  outside-context Dockerfiles, an untrusted `devcontainer.json` could
  name any file the process can read (by absolute path, `../`
  traversal, `${localEnv:…}` or a symlink) and have it sent to the
  daemon as the Dockerfile, whose parse error (`unknown instruction:
  …`) echoes the file's first line into the build output.
  - Such a path now fails before any daemon call. `Resolve` returns
    `*config.ConfigInvalidError` when the path lies outside both the
    workspace and the context. `BuildImage` returns
    `*runtime.DockerfileRefusedError` when, after symlinks, the path
    lies outside the workspace (or, for one inside the context, outside
    both), or when an outside-context file is not a regular file or is
    too large. Both errors name the configured path, never the file's
    contents.
  - The base-image pre-pull reads the Dockerfile through the same check.
  - A Dockerfile inside the context builds as before, unless it is a
    symlink resolving outside both the context and the workspace; that
    now fails early instead of being left to the daemon.
  - `runtime.BuildSpec` gains `WorkspaceRoot`. When it is empty, no
    Dockerfile outside `ContextPath` is read. Compose service builds
    are bounded the same way.

## [0.5.5] - 2026-11-19

Don't use this release: it reads a `build.dockerfile` outside the build
context from anywhere on the host. Use 0.5.6, which bounds it (see its
Security entry).

### Fixed

- **config** — `build.dockerfile` is resolved against the folder that
  holds `devcontainer.json`, as the spec and the reference CLI do, not
  against `build.context`. `{"dockerfile": "Dockerfile", "context": ".."}`
  now builds `.devcontainer/Dockerfile` with the repo root as context,
  instead of failing with `open Dockerfile: no such file or directory`.
  `BuildSource.Dockerfile` is now an absolute host path. A config that
  relied on the old behaviour (a `Dockerfile` in the context root
  referenced as `"Dockerfile"` with `"context": ".."`) must use
  `"../Dockerfile"`, as it already must for the reference CLI. Both
  paths are now resolved after variable substitution, so
  `"context": "${localWorkspaceFolder}"` is no longer joined onto the
  config folder. `runtime.BuildSpec.Dockerfile` accepts an absolute path; one outside
  the context is sent in the context tar under a reserved
  `.dockerfile.<hash>` name, as `docker build -f` does.

## [0.5.4] - 2026-11-15

### Added

- **features** — `devcontainer-lock.json` support, following the spec's
  feature lockfile and the reference CLI. (#26)
  - By default, `Up` and `Build` pin each OCI and HTTPS feature to its
    lockfile entry and write the lockfile beside `devcontainer.json`
    whenever what resolved differs from it. If the file is missing, it
    is created.
  - OCI features are fetched by the locked manifest digest, so a locked
    workspace builds from the feature cache with no registry call. HTTPS
    downloads are checked against the locked sha256
    (`*feature.FeatureIntegrityError`).
  - `UpOptions.Lockfile` / `BuildOptions.Lockfile` select the mode:
    - `LockfileFrozen` returns `*feature.LockfileMismatchError` when the
      lockfile is missing or out of date, and never writes.
    - `LockfileUpgrade` re-resolves every tag and rewrites the lockfile.
    - `LockfileDisabled` neither reads nor writes it.
  - `devcontainer up` gains `--frozen-lockfile` and `--no-lockfile`
    (mutually exclusive), named as in the reference CLI.
  - The file is byte-compatible with the CLI's, and a `.devcontainer.json`
    gets a `.devcontainer-lock.json`. Local features are not recorded.
  - A feature baked into the base image is used only if the artifact its
    `devcontainer.metadata` label entry records is the locked one (or,
    with no pin, is recorded at all, and is then locked); otherwise it
    is fetched at its pin and installed. `LockfileUpgrade` always
    re-resolves baked features. The label's `resolvedRef` now
    survives parsing and rebuilds on top of the image.
  - Removing the last feature empties the lockfile; frozen mode reports
    the stale entries.
  - Compose reattach does not consult the lockfile.
  - See design/features.md §8.2.

### Changed

- **features** — the first `Up`/`Build` after upgrading now creates a
  `devcontainer-lock.json` in the workspace's `.devcontainer/` for any
  config with OCI or HTTPS features. Embedders that don't want files
  written into user repositories set `Lockfile: LockfileDisabled`.

### Fixed

- **features** — a feature option declared as a string (or untyped) that
  is given a non-string value is converted the way the reference CLI
  converts it, instead of failing with `option "packages" expects
  string, got []interface {}`. Arrays join with `,` (`["jq","tree"]` →
  `jq,tree`), numbers, booleans and `null` take their JavaScript string
  form, and a `config.WarnFeatureOptionCoerced` warning is reported.
  Objects are still rejected. A boolean option given the string
  `"true"` or `"false"` takes that boolean (the reference CLI writes
  both forms identically) with the same warning; any other non-boolean
  still errors. Non-string defaults and undeclared options are
  converted too, so `feature.env` never carries Go formatting such as
  `[jq tree]`.

- **engine** — `Up` and `Build` called without `ConfigPath` now use the
  discovered `devcontainer.json`'s directory for local features and the
  compose working directory. Previously they always assumed
  `.devcontainer/`, which was wrong for a root `.devcontainer.json`.

- **runtime/docker** — a user Dockerfile that names a frontend with
  `# syntax=` (or the `BUILDKIT_SYNTAX` build arg) no longer fails with
  `failed to resolve source metadata for docker.io/docker/dockerfile:1:
  no active sessions` on Docker Engine before 29.6. `BuildImage` builds
  without a BuildKit session, and BuildKit before v0.31 refuses registry
  access without one. The frontend image is now pre-pulled through the
  classic pull API, as `FROM` images already were. The directive is read
  the way BuildKit's parser reads it. (#148)

- **features** — features that another feature's `dependsOn` requires
  are now installed even when `devcontainer.json` does not declare them,
  as the spec requires. (#147)
  - Previously `dependsOn` only ordered features that were declared
    anyway. A feature that relied on an undeclared one installed without
    it.
  - Dependencies are fetched recursively, get their options validated
    and defaults applied, and are locked and pinned in
    `devcontainer-lock.json` under their `dependsOn` key, as the
    reference CLI does.
  - Duplicates are collapsed by spec equality: same content and same
    options once defaults apply. One feature requested with different
    options is installed once per set of options.
  - Declared features that resolve to the same content with the same
    options are now installed once rather than twice.
  - Dependencies are always installed, even when the base image's label
    lists them: the pre-baked match does not compare options yet
    (#154). A pre-baked image whose features have dependencies
    therefore reinstalls those on every build until then.
  - A declared feature the base image carries is not reinstalled, but
    its dependencies are. Image labels now record each feature's
    `dependsOn`; for a label written before that, the baked feature's
    metadata is fetched at its recorded artifact to find them.
  - A dependency dropped as a duplicate of another reference is still
    locked under its own key.
  - A local (path) dependency is followed only from a local feature,
    and only when it is a relative path that resolves, symlinks
    included, inside the directory of `devcontainer.json`; otherwise
    `Up`/`Build` fail. A published feature's metadata cannot make the
    build copy and run a host directory.
  - A local dependency's content is part of the compose inputs hash.
  - See design/features.md §5.1.

- **features** — OCI feature references are lowercased before they are
  parsed, as the reference CLI does. References with uppercase
  characters, such as `ghcr.io/codspace/dependson/A:2`, failed to parse.

## [0.5.3] - 2026-10-28

### Fixed

- **compose** — the compose inputs hash (`LabelComposeInputsHash`) skipped
  symlinks in a local feature's directory, while the feature build context
  copies each symlink as the content it names. Editing the target of a
  symlinked file (say `install.sh` linked to a shared script outside the
  feature) left the hash unchanged, so `Up` reattached to the image built
  from the old content. Symlinks are now hashed as their resolved content;
  a symlink to a directory fails the hash, so that workspace gets no label
  and always takes the full path. Found by the DAP review bot on the
  v0.5.2 bump.

## [0.5.2] - 2026-10-28

### Fixed

- **compose** — `Up` on a compose-source devcontainer whose containers
  already exist no longer fetches every feature from its registry and
  rebuilds the final image. The primary container now carries a
  `dev.containers.compose-inputs-hash` label (`LabelComposeInputsHash`):
  a digest of the container-shaping part of the resolved
  `devcontainer.json` (features as requested, with options; local feature
  content), the loaded compose project, the primary service's base image
  ID and the engine options that reshape the project. When it matches,
  `Up` reattaches as the image path's `attachExisting` does: it reads the
  merged metadata from the existing image's `devcontainer.metadata` label
  (entrypoint wrapper, mounts including the v0.5.1 volume/tmpfs fix, env,
  privileged, capAdd, lifecycle commands) and starts the existing services
  from their existing images — native under the caller's `AdoptExisting`,
  shell-out with `up --no-recreate`. A restart therefore needs no
  registry: before, a docker-in-docker compose workspace whose host had no
  route to ghcr.io failed every start after a stop. Any mismatch (changed
  config or compose file, new base image, a moved image tag, `Recreate`,
  `PullAlways`) takes the full path as before. Upgrade note: containers
  created by an earlier version have no label, so they take the full path.
  The label is part of the primary service's config, so the native backend
  without `AdoptExisting` recreates such a container on its first `Up`
  after upgrading (and labels it); with `AdoptExisting`, or on the
  shell-out backend, the container is kept unlabelled and keeps taking the
  full path until it is recreated.
- **features** — the `devcontainer.metadata` label written into feature
  images kept `$` unescaped, so the Dockerfile parser expanded
  `${devcontainerId}` to nothing: docker-in-docker's
  `dind-var-lib-docker-${devcontainerId}` mount was recorded as
  `dind-var-lib-docker-`. Any later read of the label (reattach, or the
  image used as a base) lost the per-workspace volume name. The label is
  now written literally, so a feature image whose metadata contains `$` gets
  a new digest when it is next built.
- **features** — OCI feature lookups are local-first where the answer
  cannot change: a digest reference, or an exact `X.Y.Z` version tag
  resolved before, is served from the disk cache without contacting the
  registry. Floating tags (`2`, `2.17`, `latest`) are still resolved
  online; when the registry is unreachable (no HTTP response), the last
  recorded resolution is used if cached. A registry that answers with an
  error is authoritative. Extraction is now atomic (temporary directory,
  then rename). Policy: `design/features.md` §8.1.

### Added

- `LabelComposeInputsHash` (`dev.containers.compose-inputs-hash`), stamped
  on the primary container of a compose-source devcontainer.
- `runtime.ContainerDetails.ImageRef`: the image reference a container was
  created from (docker's `Config.Image`).
- `feature.DiskStoreOptions.OCITransport`: the HTTP transport for OCI
  registry calls.

## [0.5.1] - 2026-10-27

### Fixed

- **compose** — volume and tmpfs mounts from `devcontainer.json` and from Dev
  Container Feature / image metadata (`ResolvedConfig.Mounts`) now reach the
  primary compose service on both backends. Only bind mounts did before:
  `composeBindMounts` dropped every other type, so **docker-in-docker failed on
  compose-source devcontainers** — its
  `dind-var-lib-docker-${devcontainerId}` → `/var/lib/docker` volume never
  mounted, the inner dockerd's data root stayed on the container's overlay root,
  and `docker run` failed with `EINVAL` (overlay on overlay). The image path
  already passed every type through. Named volumes are also declared as
  top-level project volumes, so they are created as `<project>_<name>` with the
  project labels — `ensureNamedVolumes` on the native backend, the generated
  override's `volumes:` on the shell-out backend — the same project-scoped name
  the reference `devcontainers/cli` gives them. Where the user's compose service
  already mounts something at the same target, the user's entry is kept and the
  metadata mount is skipped (the reference CLI's override would replace it);
  this matches how the workspace bind was already deduplicated. A top-level
  volume the user already declares under the same name is left as declared.
  Adds `compose.Mount` and `compose.Override.ExtraMounts`; `ExtraBindMounts` is
  unchanged. Recreate note: on the first `Up` after upgrading, a compose
  workspace whose features declare such a mount has a new entry in its
  service volumes, so its config hash drifts and the primary container is
  recreated unless `UpOptions.AdoptExisting` is set — the same drift the
  per-boot feature image rebuild already causes.

## [0.5.0] - 2026-09-16

### Added

- **`EngineOptions.DisableHostPortPublishing`** — drops the host side of compose
  `ports:` entries. Services still start and nothing else about them changes; each
  dropped entry raises an `engine.warn` event (`compose_host_port_publish_skipped`)
  naming the service and where it is reachable instead. Set it when the daemon's "host"
  is a namespace shared with other workloads — the engine running inside a Kubernetes
  pod next to sidecars — where a service publishing a common port (`8080`) loses the
  race against a sidecar already listening there and the boot fails on a raw
  `bind: address already in use`. Nothing in that shape consumes the publish anyway:
  service-to-service traffic goes over the compose network by service name, and an
  embedder forwarding a port out of the namespace dials the container on that network,
  which is why dropping it changes no connectivity. It is an `EngineOptions` field
  rather than a `devcontainer.json` one because it describes where the engine is
  deployed, not the project. Entries are dropped from the in-memory project, so
  `ConfigHash` sees them go and a container created before the option was turned on is
  recreated rather than reused with its publishes intact. `ComposeBackendNative` only —
  under `ComposeBackendShellout`, `docker compose` owns the publish, so a compose-source
  `Up` is refused rather than run with the option silently ignored. `network_mode: host`
  has the same collision and is not covered here; it needs a refusal rather than a drop
  ([#136](https://github.com/crunchloop/devcontainer/issues/136)).

### Removed

- **BREAKING — `runtime.Capabilities` is cut from six fields to three.** The struct
  described where a backend diverged from Docker; every field's only `false` case was
  the Apple backend and `runtime/docker` reported all of them `true`, so most of what
  it gated was unreachable. What survives is the three behaviours whose absence the
  orchestrator cannot fully detect at the point of use: `Healthchecks` (a service may
  inherit its healthcheck from the image, which the compose file cannot see),
  `ExitCodes` (a backend that reports no exit code reports zero, which is
  indistinguishable from a clean exit) and `ServiceNameDNS` (broken name resolution
  surfaces inside the container, never at `Up` time). Removed fields:
  `NamespaceSharing` and `SharedVolumes`, where a backend that cannot
  honour the request fails loudly from the primitive itself, so the plan-time refusal
  was UX rather than correctness; and `RestartPolicies`, which gated a
  `WarnRestartPolicyIgnoredOnBackend` event that was never implemented.
- **BREAKING — `compose.Plan.Validate(caps runtime.Capabilities)`** drops its
  `backendName` parameter, and `Orchestrator.BackendName` and the `NewOrchestrator`
  parameter that set it are gone: the Engine passed `""` at all three call sites and
  the field's only reader was an error message, so it never carried information.
  `Validate` refuses the two backend-gated `depends_on` conditions —
  `service_healthy` without `Healthchecks` and `service_completed_successfully`
  without `ExitCodes`. `compose.UnsupportedFeatureOnBackendError` loses its `Backend` field
  and `compose.VolumeSharedAcrossServicesError` is removed with the refusal that
  produced it. The `/etc/hosts` post-start patch behind `ServiceNameDNS` is unchanged
  and still runs on a backend that reports no service-name DNS.
- **BREAKING — three `runtime` error types with no remaining producer are removed:**
  `runtime.BuilderUnavailableError` and `runtime.UnsupportedOptionError` (constructed
  only by the Apple backend) and `runtime.ExecFailedError`, which has had no producer
  since well before the backend removals.
- **BREAKING — the Apple Containers backend is removed.** `runtime/applecontainer`
  and the `applecontainer-bridge` Swift package (reached through a cgo shim) are
  deleted, along with the `--runtime applecontainer` CLI value: `--runtime` now
  accepts `docker` only, and any other value is refused with
  `unknown runtime %q (want docker)`. The backend was darwin/arm64-only, could not
  be built or exercised on Linux CI. Its CI jobs were already removed earlier in
  this same unreleased line, which is also when Docker became the only documented
  backend. Also gone:
  the `bridge` / `bridge-clean` Makefile targets (and the `test` /
  `test-integration` dependency on them, so neither target shells out to `swift`
  any more) and the eight `test/integration/applecontainer_*_test.go` suites.
- The design record `design/runtime-applecontainer.md` is deleted with the code it
  described, and its row removed from the `design/` index. It remains readable in
  git history at tag `v0.4.3`. `design/compose-native.md` keeps its Apple sections:
  per `design/README.md` those records document the state of the world when
  written, and the probe results and rejected alternatives in them are still the
  reasoning behind the compose orchestrator's shape.
- **BREAKING — checkpoint/restore is gone.** The feature only ever
  worked on Podman (docker's restore is broken upstream on
  containerd-integrated engines), and the Podman backend existed to
  carry it. Neither of the remaining backends can checkpoint — docker
  for the reason above, applecontainer because it has no CRIU — so with
  Podman gone the feature has no implementation and both go. Removed
  from the public API: `runtime.CheckpointRuntime`,
  `runtime.CheckpointSpec`, `runtime.RestoreSpec`,
  `runtime.CheckpointRef`, `runtime.ErrCheckpointUnsupported`,
  `runtime.CheckpointFailedError`, `runtime.RestoreFailedError`,
  `runtime.Capabilities.Checkpoint`, `Engine.Checkpoint`,
  `Engine.Restore`, `Engine.CheckpointProject`,
  `Engine.RestoreProject`, and their option/result types
  (`ProjectCheckpointOptions`, `ProjectRestoreOptions`,
  `ProjectCheckpointRef`, `ServiceCheckpoint`).
- **BREAKING — the `runtime/podman` backend is removed.** It reached
  Podman through the docker-compatible socket purely so it could add
  CRIU checkpoint/restore via libpod; nothing else depended on it.
- **compose (native)** — the orchestrator-driven health-probing path is
  removed with it. The `selfHealthProber` opt-in
  (`PreferSelfProbedHealth()`) existed solely because Podman runs a
  container's HEALTHCHECK eagerly as root, which races
  privilege-dropping images; Docker and Apple never opted in, so the
  path was unreachable. Health gating now always reads the backend's
  native health status, which is what Docker and Apple already did.
- The design records for the removed subsystems —
  `design/checkpoint-restore.md`, `design/podman-backend.md` and
  `design/compose-native-health.md` — are deleted with the code they
  described. The 0.4.0 entry below names
  `design/compose-native-health.md`; all three remain readable in git
  history at tag `v0.4.3`.

### Changed

- **compose (native)** — the compose lifecycle hooks `pre_start`, `post_start` and
  `pre_stop` are now refused with `*compose.UnsupportedFieldError` instead of being
  parsed and dropped. The native orchestrator creates the service container directly
  and has no ephemeral init-container step to run a hook in, so accepting one lost
  the hook's work — and the hooks are part of the `ServiceConfig` that
  `compose.ConfigHash` is computed over, so editing a hook that never ran read as a
  config change and stopped and removed the running container, destroying its
  writable layer. `Plan.Validate` refuses before any infrastructure side effect, and
  `stripForHash` also drops the three fields so unexecuted hook metadata cannot drive
  a recreation even if a caller reaches `ConfigHash` directly — the one place the hash
  deliberately strips more than docker/compose does. The shell-out compose backend is
  unaffected: it delegates to `docker compose`, which implements the hooks itself.
  `pre_start` only became reachable with the `compose-go` 2.14 bump in this release
  (2.11 rejected it at schema validation); `post_start` and `pre_stop` parsed cleanly
  before it and had the same defect.
- **compose (native)** — §2.2 unsupported-field refusals now land immediately after
  the project loads, via `Engine.refuseUnsupportedComposeProject`, instead of only
  inside `Orchestrator.Up`. `Plan.Validate` was already documented as
  side-effect-free and safe to call before any backend interaction, but the only
  caller ran after primary-image preparation, feature layering and
  `buildComposeSidecarImages`, so a project the engine was never going to start
  still paid for those builds and left the tagged images behind. The orchestrator's
  own validation stays as the authoritative call. Native backend only — the
  shell-out path hands the project to `docker compose`, which implements fields the
  native orchestrator refuses.
- **compose (native)** — the `service_healthy` gate no longer passes when the backend
  reports no health status for a service that declares an explicit healthcheck test.
  `runtime.HealthStatus` documents `HealthNone` as ambiguous — the image declared no
  `HEALTHCHECK`, or the backend does not surface health at all — and the gate reads it
  as "no healthcheck" so healthcheck-less projects still come up. That reading is
  wrong when the service names a real test command itself. `Orchestrator.waitFor`
  keeps polling and fails with an explicit error rather than starting dependents
  before the check ever succeeded. This is a second line of defence, not a
  replacement for `Capabilities.Healthchecks`: the capability refuses a backend that
  honestly reports it cannot do healthchecks, while the gate also catches one that
  claims the capability and then reports nothing. Docker is unaffected — it reports
  `starting` / `healthy` / `unhealthy` for any container with a healthcheck.
  Only an explicit, non-`NONE` test command counts as declaring one: `disable: true`,
  compose's inline `test: ["NONE"]`, and an empty test (where the image's own
  `HEALTHCHECK` applies) all keep the permissive fallback, so no valid project blocks
  on its own gate.
- **deps** — bump `github.com/compose-spec/compose-go/v2` 2.11.0 → 2.14.0;
  `github.com/google/go-containerregistry` 0.21.7 → 0.22.0;
  `github.com/moby/moby/api` 1.54.2 → 1.55.0 and `github.com/moby/moby/client`
  0.4.1 → 0.5.1; `golang.org/x/term` 0.43.0 → 0.45.0;
  `google.golang.org/protobuf` 1.36.11 → 1.36.12. (#129)
- **ci** — bump `actions/checkout` 4/6 → 7, `actions/setup-go` 6 → 7,
  `docker/login-action` 3 → 4, `docker/setup-buildx-action` 3 → 4. (#129)

## [0.4.3] - 2026-08-24

### Added

- **`UpOptions.AdoptExisting`** — on resume, reattach a compose project's existing
  containers exactly as they were left: start them if stopped, attach if running,
  never recreate. The primary service's feature-layered image is rebuilt on every
  boot with a fresh digest, so the config-hash always drifted and `ensureService`
  recreated the container — abandoning its writable upperdir and binding a new empty
  anonymous volume, which is where the in-container `$HOME` and a database service's
  data live. The flag is threaded to `compose.Plan` and gated to non-recreating Ups;
  the default path (hash-based reuse or recreate) is unchanged. (#120)

## [0.4.2] - 2026-08-23

### Fixed

- **compose (native)** — a plan restricted to a service subset
  (devcontainer `runServices`) now starts and builds the transitive
  dependency closure of the selection, matching `docker compose up
  <names...>`. Previously a dependency outside the list was neither
  built nor started, so the primary came up with its `depends_on`
  absent.
- **compose (native)** — `network_mode:`, `pid:` and `ipc:` are now
  carried through to the backend instead of being silently replaced by
  the project network. `service:<x>` references resolve to the
  dependency's container (ordering already guaranteed by the
  dependency graph); a service with a network mode is not attached to
  the project network, matching Docker's API constraints. In
  particular `network_mode: none` — an explicit isolation request —
  previously received full project-network connectivity.

## [0.4.1] - 2026-08-22

### Fixed

- **compose (native)** — non-primary services that declare `build:` are
  now built before the orchestrator runs, matching the shellout backend
  (where `docker compose up` builds them implicitly). Previously a
  `build:` sidecar reached `ContainerCreate` with an empty image and the
  Up failed. Compose semantics are preserved: `image:` + `build:` tags
  the built image with `image:`, a build-only service gets compose v2's
  default `<project>-<service>` name.
- **compose (native)** — containers the native orchestrator did not
  create (shellout backend, plain `docker compose up`) are now adopted
  on a non-recreate Up instead of being stopped and removed. Without the
  `dev.containers.config-hash` / `image-digest` labels there is no drift
  to detect, and removal destroyed the writable layer (in-container
  `$HOME` and friends) that the shellout path's `NoRecreate` contract
  preserved across restarts — a data-loss hazard for every workspace
  migrating from the shellout backend. Recreate-mode Ups still tear the
  whole project down first, so forced refreshes behave as before.

## [0.4.0] - 2026-06-24

### Added

- **runtime/engine** — checkpoint/restore via an optional
  `CheckpointRuntime` sub-interface plus a new **Podman backend** that
  implements it. Docker's checkpoint/restore is broken on current
  engines (the netns bind-mount on restore — upstream containerd#12141 /
  moby#37344), so Podman does the full round trip (`checkpoint --export`
  / `restore --import`: process + memory + writable rootfs in a portable,
  node-independent archive). Adds `runtime.CheckpointRuntime`,
  `CheckpointSpec`/`RestoreSpec`/`CheckpointRef`, `Capabilities.Checkpoint`,
  typed errors (`ErrCheckpointUnsupported`, `CheckpointFailedError`,
  `RestoreFailedError`), `Engine.Checkpoint`/`Engine.Restore` (Restore
  returns a fully reattached `*Workspace`), and
  `Engine.CheckpointProject`/`RestoreProject` for multi-service compose
  projects (enumerated by the `com.docker.compose.project` label). (#98)

### Fixed

- **compose** — Dev Container Feature security metadata (`privileged`,
  `init`, `capAdd`, `securityOpt`) and `entrypoint` scripts are now
  applied to docker-compose services, matching the reference
  `devcontainers/cli`. Previously the metadata was merged into
  `ResolvedConfig` but never carried onto the service, so features like
  **docker-in-docker** silently failed on compose-source devcontainers:
  the daemon came up unprivileged and its `docker-init.sh` entrypoint
  never ran. Feature entrypoints are now chained ahead of the service
  command via a generated wrapper (native and shellout paths), and
  `ContainerDetails` surfaces `Privileged`/`CapAdd`/`SecurityOpt` from
  inspect. A failed image inspect in the entrypoint-preservation fallback
  now emits a `WarnEvent` instead of silently dropping the image
  `ENTRYPOINT`. Image-source (non-compose) entrypoint chaining and
  `overrideCommand` gating remain follow-ups (#104). (#103)
- **compose/podman** — orchestrator-driven health probing on Podman.
  Podman runs a container's `HEALTHCHECK` as root and fires the first
  probe immediately at start (ignoring `start_period`), which breaks
  privilege-dropping images — e.g. RabbitMQ's `rabbitmq-diagnostics`
  probe creates a root-owned `.erlang.cookie` the gosu-dropped uid-999
  server can't read. The compose orchestrator now probes health itself on
  backends that opt in (Podman returns true; Docker and Apple unchanged),
  deferring the first probe until after the service initializes, matching
  Docker. Also fixes multi-service checkpoint/restore. See
  `design/compose-native-health.md`. (#102)

### Changed

- **deps** — bump `github.com/google/go-containerregistry` 0.21.6 →
  0.21.7. (#101)
- **dev environment / CI** — prebuild-based dev environment + CI (#88);
  pin prebuild base to bookworm (#89); use Compose v2 in
  docker-in-docker (#90); skip legacy `docker-compose` in
  docker-in-docker (#91); pin docker-in-docker to 2.x (#92); add `:sha`
  image tag and prune stale build intermediates (#93).

## [0.3.0] - 2026-06-01

### Added

- **cli** — new `cmd/devcontainer` binary, a cobra-based CLI on top
  of the engine. Commands: `up`, `exec`, `down` / `stop`,
  `read-configuration`, `run-user-commands`. Global flags:
  `--workspace-folder`, `--config`, `--runtime`
  (`docker` | `applecontainer`, default `docker`), `--log-level`.
  Logs to stderr, results to stdout, non-zero exit on failure. Tools
  wanting programmatic access keep importing the library directly;
  no outcome-envelope JSON shim. The CLI surface is new and may
  evolve before v1.0.0. (#79)
- **engine** — `Engine.Build(ctx, BuildOptions) (*BuildResult, error)`
  resolves a workspace's `devcontainer.json` and produces the final
  image (base + feature pipeline) without creating or running a
  container. Skips `updateRemoteUserUID` so build output is portable
  across hosts; refuses compose sources with a typed
  `ErrComposeSourceUnsupported`; image-source-with-no-features
  short-circuits to a pull. Single `ImageName` tag for now;
  multi-tag, `--push`, and `--cache-to` need `BuildSpec` extensions
  on both backends and are tracked as follow-ups. (#82)
- **runtime** — `ExecOptions.InitialTtySize` and `ExecOptions.ResizeCh`
  plumb host pty geometry into `ExecContainer`. Docker backend
  passes `ConsoleSize` to `ExecCreate` so the pty starts at the right
  size, and a small goroutine coalesces resize bursts onto
  `ExecResize` (keeps only the latest size when updates arrive
  faster than the daemon round-trip) so a fast drag doesn't back up.
  Mirrored on `devcontainer.ExecOptions`. Apple-container backend
  retains its prior no-resize behavior; resize support there is a
  follow-up. (#83)
- **cli/exec** — `-e` / `--env KEY=VALUE` (repeatable; split on the
  first `=` so values containing `=` survive — URLs, base64, etc.);
  `--recreate` as an alias for `--remove-existing-container` to
  match upstream `@devcontainers/cli` muscle memory. (#74, #75)
- **cli/exec** — interactive TTY exec now forwards `SIGWINCH` into
  the resize channel. Curses apps (`htop`, editors, etc.) render at
  the host terminal size and reflow when the window is resized,
  instead of being pinned at 80x24 until first redraw. (#83)

### Changed

- **cli/exec** — when `--working-dir` is unset, default `WorkingDir`
  to `cfg.ContainerWorkspaceFolder` instead of falling through to
  the image's `WORKDIR`. Stock devcontainer base images happened to
  coincide, but a custom Dockerfile with a different `WORKDIR` was
  landing `devcontainer exec` outside the project. Explicit
  `--working-dir` still overrides. (#80)
- **cli** — `--log-level` is now applied (it was previously parsed
  but never enforced). The two chatty event types —
  `events.BuildLogEvent` (raw docker build output) and
  `events.LifecycleOutputEvent` (raw script stdout/stderr) — are
  filtered out below `debug`; progress, warnings, and state changes
  still render at `info`. Unknown values are rejected at command
  entry. `trace` is reserved (currently equivalent to `debug`) so
  the flag's contract doesn't break once more granular event types
  are added. (#76)

### Fixed

- **runtime/docker** — normalize tar headers in build-context
  streaming so BuildKit's COPY vertex digest is reproducible across
  invocations and machines. `tarDirectory` previously stamped
  wall-clock mtimes (from `os.WriteFile` in synthesized contexts
  like `useruid`'s `uid-fix.sh` + `Dockerfile`) and the host
  uid/gid into every entry, so byte-identical content produced
  different digests on consecutive runs. Downstream pipelines that
  snapshot a workspace after one `Up` and restore it for a later
  `Up` were hitting full BuildKit cache misses on the second `Up`,
  re-extracting GBs of image-layer data into new snapshotter dirs
  and pushing 30Gi PVCs toward ENOSPC. `tarDirectory` now stamps
  `ModTime` to the unix epoch, zeroes `AccessTime` / `ChangeTime`,
  and clears `uid` / `gid` / `uname` / `gname` on every entry;
  `useruid` additionally `os.Chtimes`-pins its synthesized files to
  the epoch so the context's reproducibility is a local property
  of the synthesizer too. (#86)

### Build

- **deps** — bump `github.com/compose-spec/compose-go/v2` 2.10.2 →
  2.11.0 (#85); `github.com/google/go-containerregistry` 0.21.5 →
  0.21.6 (#84); `google.golang.org/protobuf` 1.34.2 → 1.36.11 (#70).
- **ci** — bump `actions/cache` 4 → 5 (#69).

## [0.2.0] - 2026-05-18

### Added

- **applecontainer** — new runtime backend targeting Apple's native
  `container` runtime on darwin/arm64. Containers are launched
  directly via a Swift bridge (`ACBridge`, exposed over a C ABI) and
  the bridge dylib is embedded into the Go binary and `dlopen`-ed at
  runtime, so callers get an Apple-native path without shelling out
  to `docker`. Includes `Inspect` and `FindContainerByLabel` parity
  with the docker backend. (#58, #59, #60, #62)
- **compose** — runtime-agnostic compose orchestrator, opt-in via
  `EngineOptions.ComposeBackend = ComposeBackendNative`. Drives
  compose entirely through `runtime.Runtime` primitives, with no
  dependency on the `docker compose` v2 plugin, and works against
  backends that lack a Docker-API equivalent — notably the
  applecontainer runtime, which the orchestrator now drives
  end-to-end. The shell-out path remains the default; existing
  callers see no behavior change. (#64)
- **runtime** — `RunSpec.MemoryBytes` and `RunSpec.NanoCPUs` let
  callers size each container's resources. Maps to
  `HostConfig.Memory`/`HostConfig.NanoCPUs` on docker, and to
  `ContainerConfiguration.resources.memoryInBytes`/`.cpus` on
  applecontainer (sizing the per-container VM at boot — Apple takes
  whole CPUs, so fractional nano-cpus round up). The native compose
  orchestrator translates `deploy.resources.limits.{memory,cpus}`
  with the legacy top-level `mem_limit` / `cpus` as fallback,
  matching docker compose's own precedence. (#68)

### Fixed

- **compose** — preserve container state across docker daemon
  restarts. The shell-out path now passes `--no-recreate` to
  `docker compose up -d` when a container is already known for the
  workspace (mirroring the upstream `devcontainers/cli` gate); the
  native orchestrator now `StartContainer`s a config-matched stopped
  container instead of stop+remove+recreating it. Both code paths
  were treating spurious config-hash drift (or a temporarily-stopped
  container left behind by a daemon restart) as a recreate signal,
  which destroyed the container's writable layer — taking
  `~/.claude/projects/`, `~/.bash_history`, install caches, and
  anything else in `$HOME` with it. (#71, #72)
- **applecontainer** — named volume mounts now resolve to the volume's
  backing image path. The Swift bridge was treating `MountType=volume`
  as a virtiofs bind, and Apple's apiserver was resolving the source
  via `URL(fileURLWithPath:)` against the launching process's CWD —
  yielding non-existent paths like
  `/private/tmp/runner/<project>_<vol>` and `errno 2` at VM
  bootstrap. The bridge now calls `ClientVolume.inspect(name)` to
  fetch the backing image path and constructs a proper
  `Filesystem.volume(...)`, matching apple/container's own CLI. (#67)

## [0.1.4] - 2026-05-13

### Fixed

- **runtime** — probe the user's interactive shell environment
  *before* running lifecycle hooks instead of only after. `Engine.Up`
  used to leave `ws.probedEnv` empty for the entire lifecycle chain,
  so `postCreateCommand` (and earlier phases) ran with only the
  container's default env plus `remoteEnv`. PATH entries published
  via `.bashrc` / `/etc/profile.d` snippets — nvm- or asdf-managed
  binaries, or pnpm installed by the official
  `ghcr.io/devcontainers-extra/features/pnpm` feature — were
  invisible to hooks, causing `command not found` failures that
  diverged from `@devcontainers/cli`. Probing happens both before
  and after lifecycle now: the pre-pass gives hooks rc-derived env,
  the post-pass picks up any rc edits the hooks themselves made for
  subsequent `Exec` calls. (#55)

### Changed

- **runtime** — `Engine.Up` now returns `(ws, err)` instead of
  `(nil, err)` when a lifecycle hook exits non-zero. The container
  is created and still running; consumers building VS Code /
  Codespaces-style UX want to surface a warning and keep the
  container reattachable rather than treat every `postCreateCommand`
  bug as a fatal Up failure. Matches `@devcontainers/cli`, which
  exits 1 on lifecycle failure but leaves the container intact.
  `*LifecycleError` is the discriminator — non-lifecycle errors
  (marker I/O, ctx cancellation, image build, feature install)
  still return `(nil, err)` unchanged. Strict callers keep current
  behavior with the usual `if err != nil { return nil, err }`. (#56)

## [0.1.3] - 2026-05-13

### Fixed

- **config** — substitute `${devcontainerId}`,
  `${localWorkspaceFolder}`, `${localEnv:*}` and friends in feature-
  and base-image-contributed metadata (mount sources, env values,
  lifecycle commands). Previously only the user's `devcontainer.json`
  was resolved by `ResolveBytes`; fields folded in afterwards by
  `MergeMetadata` kept their literal `${...}` tokens and flowed into
  `ContainerCreate`, causing Docker to reject mounts like
  `dind-var-lib-docker-${devcontainerId}` with "includes invalid
  characters for a local volume name". `MergeMetadata` now takes a
  `SubstitutionContext` and resolves layer-contributed strings before
  folding them in. (#53)

## [0.1.2] - 2026-05-12

### Fixed

- **runtime/docker** — switch image builds to BuildKit
  (`Version: build.BuilderBuildKit`). The classic builder synthesizes
  one intermediate container per Dockerfile step and routes every
  container API through dockerd's authorization pipeline; behind an
  authz plugin (e.g. DAP's `dap-authz`) this turned a sub-second
  build into a multi-minute one (~140× slowdown observed on a 7-step
  Dockerfile against a 7.7 GB base). BuildKit uses a single
  streaming session and is unaffected. BuildKit is now a hard
  requirement — Docker Engine has shipped with it enabled by default
  since 23.0 (Feb 2023). (#47)
- **runtime/docker** — pre-pull `FROM` images via the classic
  `ImagePull` API before invoking `ImageBuild`. BuildKit refuses
  remote metadata resolution without an active session ("no active
  sessions"), even for fully anonymous public-image pulls; seeding
  the local image store side-steps the session requirement without
  pulling `github.com/moby/buildkit` in as a direct dep. (#47)
- **runtime/docker** — preserve symlinks in the build-context tar.
  `tarDirectory` was emitting `TypeSymlink` entries with an empty
  `Linkname` (passing `""` to `tar.FileInfoHeader` instead of
  `os.Readlink(path)`); some tar readers reject those as malformed
  and abort the build mid-stream, which broke compose-primary
  contexts containing `node_modules/.bin/*` or similar bin-symlinks.
  (#47)
- **useruid / feature** — drop the
  `# syntax=docker/dockerfile:1.4` directive from generated
  Dockerfiles. The instructions in use (`ARG`, `FROM $ARG`, `USER`,
  `COPY`, `RUN`) are all handled by buildkit's built-in frontend;
  declaring an external frontend forces buildkit to pull
  `docker/dockerfile:*` before parsing, which needs a session for
  credential forwarding (we don't open one) and hangs indefinitely
  behind broken registry mirrors. Test guards added so the directive
  can't be reintroduced. (#47, #48)
- **events** — populate `BuildCompletedEvent.DurationMs`. The field
  was declared but never set in the event-bus translator, so every
  completion shipped with `DurationMs == 0` regardless of actual
  wall-clock duration. Duration is now measured in the bus (start
  stamped in `BuildChan`, reset on every call so each build is timed
  independently). (#46)

### Build

- **ci** — bump `actions/setup-go` to v6, `actions/checkout` to v6,
  `golangci/golangci-lint-action` to v9. (#40, #41, #42)

## [0.1.1] - 2026-05-11

### Fixed

- **LICENSE** — restore canonical Apache 2.0 text. The previous file had
  wording deviations (§4(c) trademarks clause, §9 heading and body) that
  caused pkg.go.dev's license detector to classify the module as UNKNOWN
  and hide all generated documentation. (#43)

### Changed

- **engine** — emit `ConfigWarningEvent` for warnings appended after
  `Resolve` (feature option validation, DAG depth, post-fetch re-Order)
  so the event stream matches `Workspace.Config.Warnings`. (#39)

### Build

- **Makefile** — add `make tools` target installing `golangci-lint`
  pinned to `GOLANGCI_LINT_VERSION` (kept in sync with CI). (#39)
- **ci** — pin `golangci-lint` to `v2.5.0` and set
  `FORCE_JAVASCRIPT_ACTIONS_TO_NODE24=true` to silence the Node 20
  deprecation banner ahead of the 2026-06-02 default flip. (#39)
- **dependabot** — weekly `gomod` + `github-actions` updates, grouped
  for `moby/*` and `go.opentelemetry.io/*` lockstep packages. (#39)

### Docs

- **workspace** — document the `Config` asymmetry between `Up` (full)
  and `Attach` (minimal: substituter-driving fields only). (#39)

## [0.1.0] - 2026-05-11

Initial public release. A programmatic Go runtime for [Dev Containers](https://containers.dev/)
— resolve, build, up, exec, lifecycle, down — embeddable into Go applications without
shelling out to `@devcontainers/cli`.

### Added

- **Config** — JSONC parsing of `devcontainer.json` (comments, trailing commas);
  full host- and container-context variable substitution
  (`${localWorkspaceFolder[Basename]}`, `${containerWorkspaceFolder[Basename]}`,
  `${localEnv:VAR[:default]}`, `${containerEnv:VAR[:default]}`, `${devcontainerId}`);
  warnings for unknown / deprecated fields (top-level and nested).
- **Sources** — `image`, `build` (Dockerfile + `args` + `target` + `cacheFrom`),
  `dockerComposeFile` (+ `service`, `runServices`) via compose-spec/compose-go and
  a `docker compose` shell-out.
- **Features** — OCI, HTTPS, and local resolvers with content-addressed disk cache;
  DAG ordering (`dependsOn`, `installsAfter`, `overrideFeatureInstallOrder`); options
  merge with enum/type validation; pre-baked-image hot path via the
  `devcontainer.metadata` label.
- **Container config** — `mounts`, `workspaceFolder`, `workspaceMount`, `runArgs`,
  `containerEnv`, `remoteEnv`, `containerUser`, `remoteUser`, `updateRemoteUserUID`
  (portable: Debian + Alpine/BusyBox), `userEnvProbe` (all four modes), `init`,
  `privileged`, `capAdd`, `securityOpt`, `overrideCommand`, `shutdownAction`,
  `hostRequirements` (surfaced).
- **Lifecycle** — all six phases (`initializeCommand`, `onCreateCommand`,
  `updateContentCommand`, `postCreateCommand`, `postStartCommand`,
  `postAttachCommand`) with `waitFor`, parallel command form, and versioned
  idempotency markers; `initializeCommand` and `secretsCommand` run via an opt-in
  `HostExecutor`.
- **Exec** — structured `ExecOptions` (stdin/stdout/stderr, env, user, working dir,
  tty); `Engine.Exec(*Workspace, …)` and `Engine.ExecByID(id, …)`.
- **Image metadata** — `devcontainer.metadata` label written on build and merged
  (last-write-wins scalars, union+dedup slices, per-phase append for lifecycle
  hooks) into the resolved config on subsequent `Up` / `Attach`.
- **Events** — experimental `events` package with an `Event` marker interface,
  monotonic `Seq()` + `Time()` on every event, and 21 concrete types across
  config / feature / build / container / lifecycle / exec / engine groups; opt-in
  per-`Exec` emission via `ExecOptions.EmitEvents`.
- **Customizations** — `customizations.<tool>` passed through as
  `map[string]json.RawMessage` for callers.
- **Test surface** — unit tests (no Docker) + an integration suite (`//go:build
  integration`) against a real Docker daemon, covering image/build/compose,
  features, lifecycle, exec, substitution, and pre-baked-image hot-path.

### Known limitations

- `forwardPorts`, `portsAttributes` are parsed and surfaced on `ResolvedConfig`
  but not actuated (image/build) or enforced (compose users declare ports in
  their compose file).
- `devcontainer-lock.json` feature lockfile is not produced or honored.
- SSH/GPG agent socket forwarding is not provided by default.
- `events` is doc-tagged **experimental** until v1.0.0 — type shapes may evolve
  without a SemVer-major bump.

[Unreleased]: https://github.com/crunchloop/devcontainer/compare/v0.5.6...HEAD
[0.5.6]: https://github.com/crunchloop/devcontainer/compare/v0.5.5...v0.5.6
[0.5.5]: https://github.com/crunchloop/devcontainer/compare/v0.5.4...v0.5.5
[0.5.4]: https://github.com/crunchloop/devcontainer/compare/v0.5.3...v0.5.4
[0.5.3]: https://github.com/crunchloop/devcontainer/compare/v0.5.2...v0.5.3
[0.5.2]: https://github.com/crunchloop/devcontainer/compare/v0.5.1...v0.5.2
[0.5.1]: https://github.com/crunchloop/devcontainer/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/crunchloop/devcontainer/compare/v0.4.3...v0.5.0
[0.4.3]: https://github.com/crunchloop/devcontainer/compare/v0.4.2...v0.4.3
[0.4.2]: https://github.com/crunchloop/devcontainer/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/crunchloop/devcontainer/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/crunchloop/devcontainer/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/crunchloop/devcontainer/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/crunchloop/devcontainer/compare/v0.1.4...v0.2.0
[0.1.4]: https://github.com/crunchloop/devcontainer/compare/v0.1.3...v0.1.4
[0.1.3]: https://github.com/crunchloop/devcontainer/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/crunchloop/devcontainer/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/crunchloop/devcontainer/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/crunchloop/devcontainer/releases/tag/v0.1.0
