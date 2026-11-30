# Network house rules: apps may only talk to the web

gVisor stops a bad app from breaking *out* through the kernel. This step stops a bad app from doing harm *over the network* from your server: sending spam, reading the cloud provider's metadata, logging in to the server, or probing private networks. Normal apps can still call web APIs such as Stripe, OpenAI or a weather service.

Commits:
- `feat: check the runner's web-only network rules before any app starts`
- these docs

## The mental model

The VPS is an apartment building. gVisor gave each tenant a private receptionist. The network rules are the **front-door policy**:

- Tenants may go out to **shops** (any public website, on the web ports 80 and 443).
- They may use **two public phone books** (DNS resolvers 1.1.1.1 and 8.8.8.8) to find shop addresses.
- They may **not** use the post room (email ports), the building's staff corridors (this host, SSH), the landlord's office (the cloud metadata address), or other private buildings (private networks).

```
app ──► sprout0 bridge ──► iptables on the runner host
                             DOCKER-USER ─► SPROUT-EGRESS   (traffic leaving the host)
                               replies to visitors            → allowed
                               DNS to 1.1.1.1 / 8.8.8.8       → allowed
                               private, metadata, loopback    → rejected
                               TCP 80, 443 to the internet    → allowed
                               anything else                  → rejected
                             INPUT ─► SPROUT-HOST           (traffic to the host itself)
                               replies                        → allowed
                               anything else                  → rejected
```

## Compared with NestJS and Django

In a NestJS or Django deployment, outbound rules belong to the platform: Kubernetes NetworkPolicies, AWS security groups, a corporate egress proxy. The app code never sees them; it just finds that some connections fail. It's the same here. Sprout's apps aren't changed at all, and the rules live on the host.

## Story 1: Who gets banned when an app misbehaves

**Problem.** Before the rules, an app on the practice VPS could connect to the server's own SSH login (`172.18.0.1:22 → connected`) and to the machine's private network. On a real VPS it could also send email and query the provider's metadata service. That service, at `169.254.169.254`, describes the server and, on some providers, hands out credentials.

**History.** Cloud providers learned this the hard way. In the 2019 Capital One breach, a request forced through a misconfigured server reached the AWS metadata service and took credentials. Since then, platforms that run strangers' code block metadata addresses by default. Email is the other classic: most VPS providers block or rate-limit port 25 themselves, because spam from one customer gets the provider's whole address range blacklisted. A provider that sees spam from your server will suspend *your* account.

**Decision.** Allow only what small web apps need, and reject everything else:

- TCP 80 and 443 to public addresses
- DNS to two named resolvers

The rules live in `deploy/runner/sprout-egress` (an iptables script), and `sprout-egress.service` reapplies them whenever Docker starts.

**Trade-off.** Apps can't send email directly; they must use an email service's web API, which goes over HTTPS anyway. They can't connect to databases on other ports either, such as Postgres on 5432, so a hosted database needs an HTTPS API until Sprout offers its own.

## Story 2: Why the rules live on the host, not in Sprout

**Problem.** Firewall rules need root. Sprout's API should never run as root: if it did, a bug in Sprout would be a bug with the keys to the whole machine.

**Decision.** The rules are a small shell script installed once by whoever sets up the runner, the same way you'd install Docker. Sprout only names its bridge `sprout0` (in `ensureNetwork`), so the script knows which traffic is app traffic. It uses Docker's documented hook, the `DOCKER-USER` chain, which Docker creates and never overwrites.

**Trade-off.** Two things must agree: the script's bridge name and resolvers, and Sprout's. The startup check in Story 4 is what keeps them honest.

## Story 3: The name lookups gVisor broke

**Problem.** Testing showed that apps under gVisor couldn't look up any name: `pypi.org → Temporary failure in name resolution`. Docker gives containers on a custom network its own resolver at `127.0.0.11`, which relies on firewall tricks *inside* the container's network namespace. gVisor brings its own network stack, so those tricks never run and nothing answers. `--dns 1.1.1.1` doesn't help, because Docker still writes `127.0.0.11` into the container.

**Decision.** `sprout-egress` writes `/etc/sprout/resolv.conf`, which lists 1.1.1.1 and 8.8.8.8. In `web-only` mode, Sprout mounts that file read-only as each app's `/etc/resolv.conf`. The firewall allows DNS to exactly those two resolvers. Name lookups work under both runtimes, and an app can't use its own DNS server to sneak data out.

**Trade-off.** This is the first host file an app can see. The lockdown test still bans every bind mount except this one, by its exact path.

## Story 4: Check the rules from the app's side

**Problem.** Firewall rules disappear quietly: a reinstall, someone running `iptables -F`, Docker renamed the bridge, the service not enabled. Everything keeps working, and apps can send spam again.

**Decision.** With `SPROUT_APP_NETWORK=web-only`, Sprout runs a throwaway container at startup, on the app network, under the same runtime and restrictions as an app. It tries five connections:

| Target | Must be |
|---|---|
| this host (`gateway:9`) | rejected |
| `169.254.169.254:80` | rejected |
| `10.255.255.1:443` | rejected |
| `192.0.2.1:25` (an email port) | rejected |
| `192.0.2.1:443` (a web port) | not rejected |

The script rejects with ICMP "administratively prohibited", which apps see *instantly* as errno 113, "No route to host". Without the rules, the same attempts time out or are refused (errno 111). `192.0.2.1` is a documentation address that is never routed, so the check needs no internet and touches no one else's server. If any answer is wrong, the API won't start and says which rule is missing, for example `apps can reach this host (111)`.

This is the same idea as the gVisor check: **trust the setting only after seeing it work.**

**Trade-off.** Startup takes about two seconds longer, because the web-port probe has to time out. A local development machine stays on `open` and skips the check.

## Request trace: a web-only app calls Stripe, then tries to send email

```
app: getaddrinfo("api.stripe.com") ─► /etc/resolv.conf (Sprout's) ─► 1.1.1.1:53 udp
       SPROUT-EGRESS: DNS to an allowed resolver → RETURN → Docker forwards → answer
app: connect(api.stripe.com:443)  ─► SPROUT-EGRESS: public address, TCP 443 → RETURN → connected
app: connect(smtp.gmail.com:587)  ─► SPROUT-EGRESS: last rule → REJECT icmp-admin-prohibited
       app sees "No route to host" at once
```

## Verification

- Before the rules, in the practice VPS: an app reached the host's SSH and the VM's network.
- With the rules, under both runc and gVisor:
  - name lookups and HTTPS to `pypi.org` worked
  - port 25, port 587, SSH, `169.254.169.254`, private networks and this host were all rejected with errno 113
  - DNS to any resolver other than the two allowed timed out
- A deployed test app (`sprout-test-folders/egress-demo`, under gVisor and `web-only`) reported that HTTPS worked and that email, metadata, SSH to the server and private networks were blocked.
- The existing Flask, Django, Express and Vite apps still worked under the rules.
- With the rules removed, the API refused to start with `apps can reach this host (111)`. `TestDockerEgressRulesAreInForce` passed with the rules and failed without them.
- After a VM reboot, `sprout-egress.service` was active and the rules were back.
- The full Go suite passes on Docker Desktop (runc) and in the VM (gVisor with the real firewall).

## Known gaps

- IPv4 only. Sprout's app network keeps IPv6 off, Docker's default.
- No rate limits yet, on visitors or on outbound calls, and no takedown button. Those come with the runner and the dashboard.
- DNS can still carry small amounts of data out through the allowed resolvers. That's acceptable for small apps; a filtering resolver could come later.
- The rules trust that only Sprout creates containers on `sprout0`.

## Explain-back checkpoint

1. Why is it *your* VPS account that suffers when an app sends spam?
2. Why do the rules live in a root shell script on the host instead of in Sprout's Go code?
3. Why did name lookups fail under gVisor, and how does Sprout's resolver file fix that without opening DNS to every server?
4. How does the startup check tell "blocked by the firewall" apart from "nothing listening", without using the internet?
5. Which kinds of real apps would these rules break, and what would they do instead?
