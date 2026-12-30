# Runner host setup

Files for the machine that builds and runs untrusted apps (the "runner"). It must not be the machine that holds Sprout's database and secrets. See `deployment-strategy.md` for why.

## `sprout-runner`

The program that builds apps, runs them, and answers their visitors. It needs Docker, the two pinned images, and outgoing HTTPS to Sprout. Sprout never connects to it; only visitors do, through a web server on this machine that handles HTTPS and forwards to `127.0.0.1:8081`.

Create its token on the machine that holds the database (`sprout-admin runner add <name>`), and store it here in a file only the runner's user can read (`chmod 600`). Then:

```bash
SPROUT_API_URL=https://sprout.example SPROUT_RUNNER_TOKEN_FILE=/etc/sprout/runner-token SPROUT_RUNNER_DIR=/var/lib/sprout-runner sprout-runner work
```

| Setting | Default | Meaning |
|---|---|---|
| `SPROUT_RUNNER_DIR` | required | An existing directory only the runner's user can open (`chmod 700`). Holds releases, the list of apps and the package cache. |
| `SPROUT_CONTAINER_RUNTIME` | `runsc` | gVisor. `runc` is for practice only. |
| `SPROUT_APP_NETWORK` | `web-only` | The house rules below. `open` is for practice only. |
| `SPROUT_APPS_ADDRESS` | `127.0.0.1:8081` | Where visitors are answered. Loopback only. |
| `SPROUT_APPS_DOMAIN` | `localhost` | The domain apps live under. Give the API the same value, since it prints the links. |

The runner refuses to start if gVisor or the house rules are missing. Exit code 2 means retrying cannot help (bad settings, or a refused token); 1 means try again later. Run one per Docker host: at startup it removes every build and app container left by an earlier run, then wakes apps as visitors come.

It keeps serving when Sprout is down, so restart it only when you need to. Revoking its token stops it, and every app it serves goes offline.

## gVisor

Install `runsc` from gVisor's apt repository (https://gvisor.dev/docs/user_guide/install/), then register it with Docker:

```bash
sudo runsc install
sudo systemctl restart docker
```

`sprout-runner` uses it by default. An API that runs apps on its own machine needs `SPROUT_CONTAINER_RUNTIME=runsc`. Either refuses to start if Docker doesn't list `runsc`.

## Network house rules: `sprout-egress`

Apps may reach the public internet on TCP 80 and 443, and look names up at 1.1.1.1 and 8.8.8.8. Everything else is rejected: email ports, SSH, private and metadata addresses, and this host itself.

```bash
sudo install -m 0755 sprout-egress /usr/local/sbin/sprout-egress
sudo install -m 0644 sprout-egress.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now sprout-egress
sudo sprout-egress status
```

The service reapplies the rules whenever Docker starts, including after a reboot.

`sprout-runner` expects these rules by default; an API that runs apps on its own machine needs `SPROUT_APP_NETWORK=web-only`. At startup it runs a throwaway container on the app network and refuses to start unless the rules are in force.

The rules police the Docker bridge named `sprout0`. Sprout creates its app network with that name. A `sprout-runtime` network created by an older Sprout has a random bridge name: remove it once (`docker network rm sprout-runtime`, with no apps running) and Sprout recreates it.

The script covers IPv4 only. Sprout's app network has IPv6 turned off, which is Docker's default; keep it that way.
