# Runner host setup

Files for the machine that builds and runs untrusted apps (the "runner"). It must not be the machine that holds Sprout's database and secrets. See `deployment-strategy.md` for why.

## gVisor

Install `runsc` from gVisor's apt repository (https://gvisor.dev/docs/user_guide/install/), then register it with Docker:

```bash
sudo runsc install
sudo systemctl restart docker
```

Run Sprout with `SPROUT_CONTAINER_RUNTIME=runsc`. The API refuses to start if Docker doesn't list `runsc`.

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

Run Sprout with `SPROUT_APP_NETWORK=web-only`. At startup Sprout runs a throwaway container on the app network and refuses to start unless the rules are in force.

The rules police the Docker bridge named `sprout0`. Sprout creates its app network with that name. A `sprout-runtime` network created by an older Sprout has a random bridge name: remove it once (`docker network rm sprout-runtime`, with no apps running) and Sprout recreates it.

The script covers IPv4 only. Sprout's app network has IPv6 turned off, which is Docker's default; keep it that way.
