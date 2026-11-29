# Node.js application contract — version 2

Version 2 (the npm installs milestone, see [npm installs](./npm-installs-learning.md)) allows packages from the public npm registry and makes `start` optional: a project without one builds a website from its `dist/`. The sections below describe the sealed build as it stands.

This is the first supported application type for Sprout. A local smoke runner executes the reference app's build command inside an offline, disposable Node container. Its Go API returns a validated `dist/` tar to trusted callers. The local `sourcecheck` command can save that tar in a private artifact directory when explicitly requested. The application runtime is described in [local runtime](./local-runtime-learning.md), and simulation jobs remain simulations.

## Accepted source

- A single npm application at the archive root, with `package.json` and `package-lock.json`.
- `private: true`, a nonempty name/version, and `engines.node: "24.x"`.
- A nonempty `scripts.build`, and optionally `scripts.start` (at most 2,048 bytes each). With `start` the app is a server; without it, the built `dist/` is served as a website.
- npm lockfile version 3, with matching application name/version and root dependency maps.
- Every direct dependency must have a corresponding lock entry. Locked packages must have a public `https://registry.npmjs.org` tarball URL and one SHA-512 integrity digest.
- No Git/file/URL dependency specifiers, linked packages, workspaces, alternative package-manager lockfiles, uploaded `node_modules`, `.next`, or `dist` directories.
- No submitted Dockerfile or `.dockerignore`. Sprout—not source code—will select the image and container settings.
- The build must produce a nonempty `dist/` directory containing regular files. Symlinks, special files, sensitive paths, and output outside that directory are rejected or excluded.
- Existing archive path, size, credential-file, and cleanup restrictions still apply. Manifest limit: 256 KiB; lockfile limit: 1 MiB; maximum 4,096 lock entries.

This policy is intentionally narrower than npm. Packages come only from the public registry; Sprout downloads each locked tarball, checks it against the lockfile's SHA-512, and hands it to the offline build. Native dependencies requiring install hooks, private registries, monorepos, and framework-specific runtimes are not supported yet. Extra npm lifecycle scripts may exist, but the controlled commands below disable automatic pre/post and install hooks.

The Go validator is a preflight check, not a reimplementation of npm's dependency resolver. `npm ci` must still validate the complete dependency graph. Integrity strings are checked for shape here; npm must verify downloaded content against them during installation. A registry URL allowlist is not an egress firewall or a guarantee that package code is safe.

## Why a Node.js app was refused

A refusal names the rule that failed, using a stable code (never source text): `node_contract_engine` (`engines.node` must be `24.x`), `node_contract_private`, `node_contract_scripts` (a `build` script; a `start` script, if present, must not be blank), `node_contract_manifest`, `node_contract_lockfile`, `node_contract_workspaces`, and `node_contract_files`. `node_contract_invalid` is the generic form. The dashboard explains each in plain language, and when a folder is dropped it checks `package.json` in the browser first.

## Platform-owned commands

The sealed build runner executes the dependency and build rows. The runtime row runs in the separate runtime container described in [local runtime](./local-runtime-learning.md):

| Phase | Command | Boundary |
| --- | --- | --- |
| Dependencies | `npm cache add <verified tarballs>` then `npm ci --offline --ignore-scripts --no-audit --no-fund` | Tarballs fetched and checked by Sprout; offline container |
| Build | `npm --ignore-scripts run build`, then `npm prune --omit=dev` for a server | No network; bounded disposable container |
| Runtime | `npm --ignore-scripts start` | Separate non-root, read-only runtime container with a loopback port and no host access |

The smoke runner uses `node@sha256:0e0ff40c39bc087845bfb27465a0df4ea419520094bc35842ff83dd8cbe6f9b6`, the official `node:24.21.0-bookworm-slim` image digest downloaded for this milestone. Docker identified it as Linux/arm64 on this host. The runner does not use a moving `node:24` tag. The application cannot select the image, override container flags, mount host paths, or request a Docker socket.

The application must listen on `0.0.0.0` using `PORT` (initially `3000`), return HTTP 200 from `/health` when ready, and shut down on SIGTERM. These are runtime acceptance conditions; static JSON validation cannot prove them. No real URL is reported until readiness and routing succeed.

## Current local build isolation

The local smoke runner uses a disposable non-root container with a read-only root filesystem, all Linux capabilities dropped, no-new-privileges, Docker's default seccomp profile, no networking, and no host mounts. It does not use privileged mode, host namespaces, the Docker socket, or inherited host environment variables. Docker control access belongs only to trusted Sprout platform code. The command is local developer tooling and assumes the configured Docker context is a trusted local daemon.

The runner applies a three-minute timeout on the worker (two in `sourcecheck`), one CPU, 2 GiB memory with no extra swap, 256 processes, a 1 GiB workspace tmpfs (mounted exec, so package commands can run), and 512 MiB `/tmp`. It discards script logs. Docker stdout is limited to a 64 MiB artifact tar, then validated and normalized with the artifact rules (at most 60 MiB of content, 32 MiB per file, 20,000 entries). These are local smoke-build limits, not shared service capacity controls.

The runner installs with `npm ci --offline` from tarballs Sprout downloaded from `registry.npmjs.org` and verified against the lockfile (see [npm installs](./npm-installs-learning.md)). The build container never has a network. Do not weaken network isolation just to make an install pass.

The container emits only a `dist/` tar after a successful build. Go checks the archive's paths, file types, and byte limits, then repacks it with platform-owned metadata. This does not inspect the application code for malicious behavior. The local artifact store can write these bytes atomically to an explicitly chosen private directory. It never puts build output in PostgreSQL.

## Local artifact storage

`internal/artifact` treats the validated tar as opaque data. It requires an existing absolute directory with mode `0700`, writes each artifact under a random internal ID with file mode `0600`, syncs the file, and publishes it by rename. A descriptor contains the ID, byte size, and SHA-256 digest. Loading checks the size and digest; deletion removes one exact ID. The descriptor is an internal storage reference, not a user permission or a shareable application URL.

The store does not authorize access, map artifacts to deployments, enforce total disk quotas, or remove partial files left by a process crash. Those responsibilities must be defined before public build submission. The sourcecheck option is local developer tooling and requires an explicit `-artifact-dir`; without it, the validated output is discarded.

Cancellation interrupts the Docker client, then removes only this run's specifically named container with a separate bounded cleanup context. A short poll handles the race where the daemon creates the container as cancellation arrives. Normal completion and build failure also remove that container. The runner never prunes unrelated containers, volumes, images, or caches. Crash recovery and storage accounting must be defined before public build submission.

Docker restrictions are defense in depth, not proof of safe hostile multi-tenant execution. Shared-kernel risks remain. Production use needs a dedicated, appropriately isolated build environment and security review; this local development milestone does not certify that boundary.

## Current request/resource trace

`sourcecheck -build-node -artifact-dir <directory>` → bounded archive extraction → root-confined filesystem → Node contract and dependency-free checks → bounded tar input → trusted Docker CLI → pinned, network-disabled build container → bounded tar of `dist/` and `package.json` (the runtime needs the manifest to start the app) → output validation and normalization → named-container cleanup → temporary-tree cleanup → private atomic artifact save → ID, size, and digest in the local command response.

Since the real-build milestone, the same path also runs on the deployment worker when local builds are enabled: see [real build jobs](./real-build-jobs-learning.md). `sourcecheck -runtime node` remains validation-only. `-build-node` executes the submitted build script inside Docker and discards the returned artifact unless `-artifact-dir` is supplied. It does not create a deployment image, start the runtime, or introduce new tables, credentials, HTTP endpoints, or frontend changes.

## Verification

From `backend/`, create an archive of only the explicit example files in a directory you own:

```sh
tar --format=ustar -cf /tmp/sprout-node-example.tar -C dev/node-example package.json package-lock.json build.mjs server.mjs
go run ./cmd/sourcecheck -archive /tmp/sprout-node-example.tar -runtime node
go run ./cmd/sourcecheck -archive /tmp/sprout-node-example.tar -build-node
artifact_dir=$(mktemp -d /private/tmp/sprout-artifacts.XXXXXX)
go run ./cmd/sourcecheck -archive /tmp/sprout-node-example.tar -build-node -artifact-dir "$artifact_dir"
SPROUT_DOCKER_TEST=1 go test ./internal/nodeapp -run '^TestDockerSmokeRunner$' -count=1 -v
SPROUT_DOCKER_TEST=1 go test ./cmd/sourcecheck -run '^TestSourcecheckSavesLocalArtifact$' -count=1 -v
```

The example has no dependencies. Its build copies the server into `dist`; its start command is run by the runtime. Avoid running submitted application scripts directly on your host, even when metadata validation succeeds.

Tests cover required scripts, Node version, npm/workspace policy, root/lock mismatches, dependency URLs and integrity shape, linked packages, source-tree exclusions, malformed/oversized JSON, cancellation, and the committed example. The CLI reports only source counts or safe error codes, never script contents or package/provider error payloads.

The `-build-node` command requires Docker to be running and the pinned Node image to already be present locally; it does not pull images automatically. It reports success/failure without printing submitted build output. The four-file reference app completed the restricted build and reported `4` files and `1,162` source bytes. The opt-in Docker tests cover returned artifact content, build failure, symlink output rejection, oversized output rejection, cancellation, and local save/read-back. Each build path leaves no labeled build container behind. The store tests cover reopen, integrity failure, exact deletion, private-directory policy, and invalid references. Deployment ownership, runtime, and production isolation remain future work.

## Learning checkpoint

The mental model is a trusted supervisor giving untrusted build code a small disposable workbench. The Go process validates and prepares the input, starts Docker with fixed permissions and limits, checks the resulting output archive, and cleans up the one container it created. A separate store can then save the checked bytes under a random ID and verify them later by digest. It does not make the application code trustworthy.

In NestJS or Django, the same product flow would usually be implemented by an API handler handing work to another process or job system. Here, the local Go command directly supervises the Docker CLI with a request context and an explicit cleanup path. That is useful for learning process and cancellation mechanics, but this local command is not yet the eventual asynchronous deployment worker.

1. Why can a valid package manifest still contain a dangerous build script?
2. Why does disabling install hooks not make `npm run build` harmless?
3. Why must cancellation remove the container rather than merely stop the Docker CLI?
4. Which part of this flow is the trusted supervisor, and which part is untrusted code?
5. Why does reading the stored file require both its random ID and a digest check?

Commit boundaries: `feat: add restricted Node build smoke runner`, `feat: capture bounded Node build artifact`, and `feat: persist local Node build artifacts`.

## References

- [Node.js release lines](https://nodejs.org/en/about/previous-releases)
- [npm ci and ignore-scripts behavior](https://docs.npmjs.com/cli/commands/npm-ci/)
- [Docker security boundary](https://docs.docker.com/engine/security/)
- [Docker default seccomp profile](https://docs.docker.com/engine/security/seccomp/)
