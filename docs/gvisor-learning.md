# gVisor: a second wall around untrusted code

Sprout ran every build and every app in a locked-down Docker container. That is a good wall for your own code, but a thin one for strangers' code. This step lets Sprout run every container under **gVisor** instead, measures the cost, and fixes the one thing gVisor broke. It is the first step towards the production plan: a rented VPS that runs apps, separate from the box that holds Sprout's database.

Commits:
- `feat: run builds and apps under a named container runtime such as gVisor`
- these docs

## The mental model

The VPS is an apartment building and every app is a tenant you've never met. The **kernel** is the building manager: every program asks it for everything ("open this file", "send this packet").

- **Docker alone (runc):** each tenant gets a key to their own door, but all of them talk to the *same* manager. Trick the manager (a kernel bug) and you get the master keys to every apartment.
- **gVisor (runsc):** each tenant gets a private receptionist. The tenant only ever talks to the receptionist, a small kernel written in Go that runs in user space. The receptionist answers most requests itself and passes a short, fixed list of simple ones to the real manager.

```
runc:    app ──► host kernel (≈350 system calls, shared by every container)

runsc:   app ──► gVisor "Sentry" (its own kernel, one per container)
                    └──► host kernel (a small allow-list of system calls)
```

You can see the receptionist answering: inside a gVisor container `uname -r` prints `4.19.0-gvisor`, not the host's kernel version.

## Compared with NestJS and Django

A NestJS or Django app never chooses its own sandbox: whoever deploys it does, through the platform (Heroku dynos, Cloud Run, Kubernetes runtime classes). Sprout is that platform here, so it has to make the choice for everyone's apps. It's a setting in Sprout, not in the app, and nothing an app sends can change it.

## Story 1: Why one shared kernel is the weak point

**Problem.** A container isn't a separate machine. Docker uses kernel features (namespaces, cgroups, seccomp) to make one kernel *pretend* to be many. All of those defences live inside the kernel they're protecting. Container escapes, like the Dirty Pipe bug in 2022, are kernel bugs, and a few serious ones turn up every year.

**History.** Unix had `chroot` (1979), then FreeBSD jails (2000), then Linux namespaces (2002–2013), which Docker made popular in 2013. Each made sharing one kernel tidier, but none stopped it being shared. When cloud providers started running strangers' code, they added a second wall. Amazon built **Firecracker** (a tiny virtual machine per function, used by Lambda and Fly). Google built **gVisor** (a kernel in user space, used by Cloud Run and App Engine).

**Decision.** Use gVisor on the VPS. Firecracker needs hardware virtualisation (KVM), which most cheap VPSs don't offer to their customers. gVisor runs on an ordinary VPS, and Docker can use it with one setting: `--runtime runsc`.

**Trade-off.** Each request through the receptionist costs a little time and memory (measured below). Rare programs that use unusual system calls may not work.

## Story 2: Name the wall on every container

**Problem.** Docker can make gVisor the default for everything (`"default-runtime": "runsc"` in `daemon.json`). That's one line, but it fails silently. Reinstall Docker or reset that file, and every app keeps working *without* gVisor. Nobody notices.

**Decision.** Sprout names the runtime on every container it starts:
- the build box
- the release unpacker
- the app itself

The new `SPROUT_CONTAINER_RUNTIME` setting is `runc` by default, or `runsc`. At startup, `sandbox.Require` asks Docker which runtimes it has, and the API **refuses to start** if the one it was told to use is missing. It never falls back to runc. The code is in `internal/sandbox`. `buildbox.Box.Sandbox`, `nodeapp`/`pythonapp` `Runner.WithSandbox` and `runtime.Docker.WithSandbox` carry the choice.

**Trade-off.** One more setting to get right, but getting it wrong is loud: the API won't start.

## Story 3: The process limit that gVisor quietly spent

**Problem.** Under gVisor, every Docker test passed except one. Python releases failed while being unpacked, with `find: 'chmod': Cannot allocate memory`. It wasn't memory: removing the memory limit didn't help, but raising the process limit did. The unpacker allows 32 processes.

**What was happening.** A container's process limit (`--pids-limit`) counts the *host* threads inside its control group. Under runc that's just the app. Under gVisor, the receptionist's own threads count too:

| Under gVisor | Counted against the limit |
|---|---|
| app doing nothing | ~31 |
| app with 10 extra processes | 54 |
| app with 40 extra processes | 114 |
| app with 8 busy threads | 30 |
| (under runc, an idle app) | 1 |

So gVisor costs about **30, plus about 2 per app process**. The 32-process unpacker had about 2 left, and the app limit of 64 really meant about 16 processes.

**Decision.** Callers still say what *the code* needs: 32 for unpacking, 64 for an app, 256 for a build. `sandbox.Pids(runtime, n)` turns that into Docker's number: `n` for runc, `32 + 2n` for gVisor. The limit keeps one meaning whichever wall is in use, and runc's numbers are unchanged.

**A difference worth knowing.** At the limit, runc gives the app an error ("Resource temporarily unavailable") and the app carries on. Under gVisor, the whole sandbox stops, or the memory limit kills it. Either way the damage stays inside that one app.

## Measurements

These are single runs inside a 4-CPU, 4 GB Ubuntu VM on a Mac (Colima), using the same Sprout code, the same apps and the same VM, with only the runtime changed. Treat them as rough guides.

| | runc | gVisor |
|---|---|---|
| Deploy: Flask / Django / Express / Vite | 4 / 6 / 3 / 2 s | 4 / 10 / 5 / 6 s |
| Wake from sleep: Flask / Django / Express | 1.8 / 3.2 / 0.7 s | 3.8 / 3.8 / 1.2 s |
| Warm request (average of 100) | 2.0–2.5 ms | 2.4–3.0 ms |
| Memory while running: Flask / Django / Express | 64 / 79 / 35 MiB | 91 / 107 / 48 MiB |

What it means for a VPS: gVisor adds about 15–30 MiB per awake app. With about 7 GB free for apps on an 8 GB VPS, that's still around 60–70 apps awake at once. Sleeping apps use no memory.

## Request trace: `sprout deploy` with `SPROUT_CONTAINER_RUNTIME=runsc`

```
API start ── sandbox.Require: `docker info` lists runsc? no → exit 1
                                                       yes → continue
upload ──► build job ──► buildbox: docker run --runtime runsc --pids-limit 544 --network none …
                          (pip / npm install, offline, inside gVisor)
         ──► release ──► unpacker: docker run --runtime runsc --pids-limit 96 --network none …
         ──► app      ──► docker run --runtime runsc --pids-limit 160 --read-only --cap-drop ALL …
visitor ──► Sprout router ──► 127.0.0.1:<port> ──► app inside gVisor
```

## How to try it on a Mac

Docker Desktop's own VM has no gVisor, so the test used a separate Ubuntu VM that behaves like the future VPS:

```bash
brew install colima
colima start --profile vps --vm-type vz --cpu 4 --memory 4 --disk 20
docker context use desktop-linux   # colima switches the default; switch it back
colima ssh --profile vps           # then install runsc from gvisor.dev's apt repository
```

Register it in `~/.colima/vps/colima.yaml`, so it survives VM restarts (Colima writes Docker's config from this file):

```yaml
docker:
  runtimes:
    runsc:
      path: /usr/bin/runsc
```

Run the whole suite under gVisor:

```bash
DOCKER_CONTEXT=colima-vps SPROUT_DOCKER_TEST=1 SPROUT_CONTAINER_RUNTIME=runsc go test -count=1 -p 1 ./...
```

The `api-gvisor` entry in `.claude/launch.json` runs the API the same way.

## Verification

- The whole Go suite passes under gVisor in the VM, with the VM's default runtime left on runc, so gVisor was only on because Sprout asked for it.
- The whole Go suite also passes on Docker Desktop (runc).
- The API refuses to start when told to use runsc on a Docker host without it.
- Flask, Django, Express, a Vite site and a plain website all went live through `sprout deploy` under gVisor. Each app container reported runtime `runsc` and kernel `4.19.0-gvisor`, and all of them woke after an API restart.

## Known gaps

- Only the wall is done. The network house rules (block email ports, private addresses and the cloud metadata address), the phone-home runner and the two-box split are the next steps.
- gVisor's memory and wake costs grow with the number of awake apps. The numbers above come from a laptop VM, not a real VPS.

## Explain-back checkpoint

1. What does `uname -r` show inside a gVisor container, and why is that proof the app isn't talking to the host kernel?
2. Why does Sprout name the runtime on every container instead of setting Docker's default runtime?
3. Why did a limit of 32 processes break unpacking under gVisor but not under runc?
4. What happens at the process limit under runc, and what happens under gVisor?
5. Why gVisor rather than Firecracker for a rented VPS?
