# Apps on the runner: a wish list on the kitchen wall

Step three of four towards the two-machine Sprout. Step two moved the *cooking* (builds) to the runner. Now the *dining room* moves too: apps run on the runner, and visitors go straight there.

With `SPROUT_RUN_ON=runner`, head office no longer needs Docker at all. It holds accounts, the database and the secrets, and never touches a stranger's program.

Commit: `feat: run applications on the runner`, then these docs.

## The mental model

Head office pins one list on the kitchen wall: **"these are the apps that should exist right now."** It doesn't shout "start this!" or "stop that!". The kitchen looks at the list, looks around the room, and fixes the difference.

```
visitor ──────────────► runner ──► app container
                          │
                          │  its own copy of the wish list (memory + apps.json)
                          ▼
                        "has the list changed since version 7f3a…?"
                          │
                          ▼
                     head office (API, database, secrets)
```

The arrow from the visitor never passes through head office. If head office burns down, the kitchen keeps cooking from the list on its wall.

## Compared with NestJS and Django

In a usual NestJS or Django setup you might publish an event, "app 12 was paused", to Redis, and workers react. If a worker is offline at that moment, it misses the event and is wrong forever, unless you add replays. Here there are no events to miss, only the current answer.

## Story 1: A list, not orders

**Problem.** Apps go live, pause, resume and get archived. The runner must know. Its connection may drop, and it may restart.

**History.** Early server automation sent commands: "start X on machine 4". One lost command left a machine quietly wrong. Google's Borg, and later Kubernetes, made the opposite idea famous: store the **desired state**, and let a loop on each machine keep comparing it with reality. It's called reconciliation. Sprout already had such a loop (`internal/runtime/reconcile.go`), reading the database. Only the place it reads from changed.

**Decision.** `GET /runner/v1/apps?have=<version>` returns the whole list. The version is a fingerprint of its content. If the runner's version is still right, the request is held open for up to 25 seconds, the same long polling as in step two. A pause reaches the runner almost at once.

**Trade-off.** We send the whole list even when one app changed. For hundreds of small apps that's a few hundred kilobytes at most. Sending only differences would bring back the "what if I missed one" problem.

## Story 2: Head office may be away

**Problem.** Every visit needs an answer to "which release is `shop.acme`?" Asking head office each time is simple, but then restarting the API takes every app offline.

**History.** Large systems split the **control plane** (which decides) from the **data plane** (which serves). A good data plane keeps working on the last known answer when the control plane is gone. This is called static stability.

**Decision.** The runner routes visitors from its own copy (`cmd/sprout-runner/wishes.go`). It also saves:

| On the runner's disk | Why |
|---|---|
| `apps.json`, the list | so that even a *restarted* runner can serve while head office is away |
| `releases/<sha256>.tar`, each live release | so that a sleeping app can wake with nobody to download from |

One rule matters more than the rest: **an error is not an empty list**. If "I couldn't read the list" were taken as "there are no apps", one database hiccup would delete everything.

**Trade-off.** The copy can be out of date. If you pause an app while the runner can't reach head office, visitors still see it until the connection returns. For small public apps, "still up" beats "all down".

## Story 3: Going live is an exam, taken on the runner

**Problem.** A new version must prove it is healthy before visitors see it. That used to happen beside the API. Now the app is on another machine, on an address only that machine can reach.

**Decision.** There are two kinds of job, using the same lease as step two:

```
build-<id>    source   → release
launch-<id>   release  → unpack → start → GET /health is 200 → "live"
```

While the exam runs, visitors still get the old version, since the list still names it. Head office changes the list only after hearing "live". The database remains the single place where "live" is decided.

A freshly launched app isn't on the list yet, so the cleanup loop would see it as rubbish. It is protected during the launch, and for two more minutes while the list catches up.

**Trade-off.** If the runner says "live" and the answer gets lost, neither side can be sure. The runner doesn't guess: it waits and reads the list. If the app is there, it stays. If not, it's cleaned up.

## Story 4: Trust the fingerprint, not the file

**Problem.** The runner now keeps releases on disk. Files get cut short by a power failure.

**Decision.** Each file is *named* by its SHA-256, a fingerprint of its content, as Git and Docker do. It is checked on every read, and a damaged file is simply downloaded again. Files are written under a temporary name and renamed when complete, so a crash leaves the old file or the new one, never half of one.

## Story 5: The runner that would not get up

This one is a real bug, found by testing with real programs.

**Problem.** I killed the runner with `kill -9` in the middle of a launch and started it again. It exited at once with `runtime_unavailable`, and every app was offline.

**Why.** At startup the runner removes leftover containers. The killed runner had asked Docker to remove one a moment earlier, and Docker was still busy with it. A second request gets "removal is already in progress", which Docker reports as an *error*. The startup treated one error as fatal.

**Decision.** Three changes in `internal/runtime`:
- "Already in progress" means *wait*, then look again. The goal is "it's gone", whoever did it.
- If a leftover still won't go, the runner logs it and starts anyway. The loop tries again every 15 seconds. One stuck container must not keep every app offline.
- If an app can't start from files that were already there, they may be half-unpacked from a crash. They are thrown away, and the next visit unpacks fresh ones.

**The lesson.** After a crash, a program meets the mess its earlier self left. Startup code should say "make it so", not "assume it's clean".

## Request traces

**`sprout deploy`:** upload → API stores the source → `build` job → runner builds and uploads the release → `launch` job → runner unpacks, starts and checks it → "live" → database updated → list changes → runner gets the new list, sends visitors to the new version and removes the old one.

**A visit to a sleeping app:** runner finds the host in its own list → release files are there → starts the container → `/health` is 200 → passes the visit on. Head office never hears about it.

## What a broken-in runner can do

More than in step two, because it now runs things too. An attacker who owns the runner can change what any app shows and read any app's files. They still can't reach accounts, the database or the API's secrets. The list tells them each app's address and release, but nothing about who owns it.

Revoking the runner (`sprout-admin runner revoke`) shuts it out. An honest runner stops itself within half a minute, taking its apps offline. A runner in enemy hands won't obey, so you'd also switch that machine off.

## Safe defaults

- The runner uses gVisor and the web-only network rules unless told otherwise, and refuses to start without them.
- The old setting `SPROUT_BUILDER` is now an error. If it were ignored, an API that used to hand builds away would quietly run strangers' code beside the database.
- The runner's folder must be readable by its own user only.

## Try it

Start the API as usual with one extra setting, `SPROUT_RUN_ON=runner`. Then from `backend/`, with `DATABASE_URL` set:

```bash
(umask 077; go run ./cmd/sprout-admin runner add my-mac > runner-token)
```

```bash
mkdir -m 700 -p "$HOME/.sprout-local/runner"
```

```bash
SPROUT_API_URL=http://127.0.0.1:8080 SPROUT_RUNNER_TOKEN_FILE=runner-token SPROUT_RUNNER_DIR="$HOME/.sprout-local/runner" SPROUT_CONTAINER_RUNTIME=runc SPROUT_APP_NETWORK=open go run ./cmd/sprout-runner work
```

`runc` and `open` are for practice on a Mac without gVisor and the firewall. Deploy something and open its address. Then stop the *API* and reload the page.

## Verification

With real programs, the API on the Mac with no Docker to talk to, and all containers in the practice VPS under gVisor and the web-only rules:

| What happened | Result |
|---|---|
| Node, Python and Vite deployed at the same time | live in 4 to 8 seconds, no container on the Mac |
| API killed with `kill -9` | running, sleeping and static apps all still answered |
| Runner restarted while the API was down | apps still answered |
| New version fails its health check | clear message, the old version kept serving |
| Runner killed in the middle of a launch, then restarted | leftovers removed, apps answered again, the deployment failed as `runner_lost` |
| App paused, then resumed | 503, then 200 again |
| Runner revoked | it stopped and left no container behind |
| `SPROUT_RUN_ON` not set | everything runs on one machine, as before |

No token appeared in either log. The automated tests cover the list, both kinds of job, damaged files and serving during an outage, with Go's race detector on.

## Known gaps

- The runner program itself has still only run on the Mac. Step four gives it its own machine.
- Nothing handles HTTPS for visitors yet. Both listeners accept local connections only.
- One runner serves every app. With two, both would think every app is theirs, and visitors would need to be sent to the right one.
- Restarting the runner stops all apps. They wake at the next visit.
- An app that isn't deployed yet now gets "no application at this address", since the list contains only live apps.

## Explain-back checkpoint

1. What is the difference between telling the runner "stop app 12" and giving it a new list without app 12? Which one survives a dropped connection, and why?
2. Head office is switched off. A visitor opens an app that is asleep. What happens, step by step?
3. Why must "I could not read the list" never be treated as "the list is empty"?
4. During a launch, which version do visitors see, and what changes that?
5. Why did one container that was *already being removed* keep every app offline, and what does the runner do now?
6. Why is `SPROUT_BUILDER` an error now, instead of being ignored?
