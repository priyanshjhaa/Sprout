# Deployment strategy

This records the product decisions that shape how Sprout turns code into a running application. Implementation detail lives in each milestone's learning note. Revisit a decision here, with the reason, when evidence changes it.

## 1. What Sprout hosts (v1)

Sprout hosts **small applications, publicly**.

- One web process listening on `PORT` and answering `/health`, or a static site.
- Low traffic: internal tools, demos, prototypes, agent-built apps.
- **Public URL by default.** Anyone with the link can open a live app.
- Apps sleep when idle and wake on the first request, so many small apps stay cheap.
- Workspace roles (owner, editor, viewer) and per-app grants control who can **deploy, change, pause or delete** an app inside Sprout. They do not control who can visit its URL.

Not in v1: multi-service apps, background queues, persistent disks, GPUs. **Private apps** (a login gate in front of an app's URL) are a planned option after v1, not the default.

## 2. What users bring

Every deployment starts from one universal input: **a source archive** sent to one deploy API (`POST /api/v1/workspaces/{workspace}/applications/{app}/deployments`).

Front doors, in order:

1. **CLI: `sprout deploy`** packs the current folder and uploads it.
2. **MCP `deploy` tool:** coding agents deploy through the same API. One tool accepts either
   - a **local folder**, packed and uploaded like the CLI, or
   - a **GitHub repository and commit**. Sprout downloads that commit's tarball. Public repositories come first; private repositories need a GitHub App later.
3. **Dashboard:** drop or choose a folder and Sprout packs it in the browser (a ready-made `.tar` also works), so nobody needs to know what an archive is. See `docs/folder-deploy-learning.md`.

A coding agent is a *client* of the deploy API. Sprout does not generate code and does not accept chat transcripts as input.

## 3. Which apps can build (v1), in order

1. **Static sites:** a plain folder with `index.html` at the root and no `package.json` or `requirements.txt`. Served directly from the stored artifact, with no running process. A Node project without a `start` script (Vite, React and so on) is built, and its `dist/` is served the same way.
2. **Node.js web apps:** the contract in `docs/node-build-contract.md`, with packages from the public npm registry. Sprout downloads the locked tarballs, checks each against the lockfile's SHA-512 and hands them to the build, which stays offline and never runs install scripts (see `docs/npm-installs-learning.md`).
3. **Python web apps:** a `requirements.txt` that pins every package with its hashes, and a `Procfile` with one `web:` command. Sprout finds a matching Linux wheel for each package on PyPI, checks its SHA-256 and hands it to the build, which installs with `pip --no-index --only-binary :all: --require-hashes` and stays offline (see `docs/python-apps-learning.md`). Buildpacks were considered and rejected: they download packages and Python itself during the build, and run their own build scripts, so the build could no longer be sealed.

Sprout, not the application, always chooses the build image and the runtime settings. User-supplied Dockerfiles are not accepted.

## 4. Where applications run

Sprout is the **control plane**: API, permissions, lifecycle, routing. Applications run behind a `runtime.Driver` boundary (deploy, start, stop, status, destroy), so the hosting choice can change without changing the product.

- **First driver: local Docker**, for development and learning on one machine.
- **First production host: a rented VPS that runs apps under gVisor** (chosen over a Fly vs Cloud Run trial, 2026-11-30). It reuses the Docker driver, costs a fixed amount for many sleeping apps, and teaches the most. The shape:
  - **Two boxes.** One holds the API, Postgres and secrets. The other, the *runner*, builds and runs untrusted code. A break-in on the runner reaches apps, not users' data.
  - **gVisor on every container** (`SPROUT_CONTAINER_RUNTIME=runsc`), so apps never share the host kernel directly. Done and measured: see `docs/gvisor-learning.md`.
  - **The runner phones home.** A small `sprout-runner` asks the API for work over HTTPS with a narrow token. Nothing on the runner listens for commands, and Docker's API is never exposed. Runners are created only with `sprout-admin` at head office, never over HTTP. Identity is done (`docs/runner-identity-learning.md`), and with `SPROUT_RUN_ON=runner` it does the builds (`docs/runner-builds-learning.md`) and runs the apps (`docs/runner-apps-learning.md`). Visitors reach apps on the runner directly, so apps stay up while head office is down.
  - **Network house rules on the runner:** apps may reach only web ports (80, 443) and two DNS resolvers. Email ports, SSH, private and metadata addresses, and the host itself are rejected. Done, and checked at startup with `SPROUT_APP_NETWORK=web-only`: see `docs/network-rules-learning.md` and `deploy/runner/`. Rate limits and a takedown switch are still to come.
  - **Fly Machines stay the fallback** if abuse handling or server upkeep outgrow one person. The runtime driver boundary makes that a driver swap.

| | Own servers | Fly Machines | Cloud Run |
|---|---|---|---|
| Isolation of untrusted code | Our job (gVisor helps) | Microvm per app | gVisor or microVM |
| Sleep when idle | We build it | Built in | Built in |
| Cost of idle apps | Lowest | Low; stopped disks still bill | Free tier, then low |
| Operations work | Highest | Lowest | Medium |

**Fixed rule, whatever the host:** untrusted code (builds and applications) never runs on the machine that holds Sprout's database and secrets.

## 5. Roadmap

1. Align docs (this document).
2. **Local runtime:** run a built app in a locked-down container, health-check it, serve it publicly at `{app}.{workspace}.localhost`, and make pause, resume, archive and idle sleep real. *Done: driver, release, health check, live status, public routing, wake on request, idle sleep, and real pause and archive. See `docs/local-runtime-learning.md`.*
3. Static sites. *Done: a plain folder with `index.html`, served from the stored artifact (see `docs/static-sites-learning.md`). Sites that need a build wait for step 5.*
4. CLI `sprout deploy`, then the MCP `deploy` tool (folder and public GitHub modes). *Done. CLI: login with a personal access token, then pack, check against the server's own rules, upload, poll and print the URL (see `docs/cli-learning.md`). MCP: `sprout mcp` offers one `deploy` tool for a folder inside the agent's project or a public GitHub repository at a commit; the commit is downloaded on the client, so the server still receives only a source archive (see `docs/mcp-learning.md`).*
5. `npm` installs. *Done, without a proxy: Sprout fetches and verifies the locked packages, and the build installs them with no network. A project without a `start` script builds a website. See `docs/npm-installs-learning.md`.*
6. Python apps. *Done, without buildpacks: the same sealed build as npm, with hashed wheels from PyPI. See `docs/python-apps-learning.md`.*
7. Production on a VPS: gVisor for every container (*done: see `docs/gvisor-learning.md`*), network house rules (*done: see `docs/network-rules-learning.md`*), the phone-home runner (*done: see `docs/runner-apps-learning.md`*), then the two-box deployment.
8. Later: private apps, private GitHub repositories, Postgres, encrypted secrets, artifact retention, permanent delete.

## Before anything leaves localhost

Artifact retention (and a package cache sweep), a review of the package download policy (one registry host, lockfile-listed tarballs, checksums), CLI token security (browser login flow, per-workspace token scopes, rate limiting), abuse limits for public URLs (rate limits, size caps, takedown), and a review of the build and runtime isolation boundary.
