# Builds on the runner: a kitchen in another building

Step two of four towards the two-machine Sprout. Until now, a deployment's build ran on the same machine as the API, the database and the secrets. Now the API can hand each build to a `sprout-runner` on another machine and wait for the finished release.

The finished app still *runs* beside the API. That moves in step three.

Commits:
- `refactor: separate building a release from deploying it`
- `feat: hand builds to a runner on another machine`
- these docs

## The mental model

Head office takes orders. The kitchen is in another building, and head office never calls the kitchen: the kitchen phones in.

```
kitchen (sprout-runner)                 head office (API)
  "any work?"               ─────────►  (holds the line up to 25 s)
                            ◄─────────  "yes, order b1. It's yours for 60 s."
  fetch the ingredients     ─────────►  the uploaded source
  "still cooking"  every 10 s ───────►  "yours for another 60 s"
  "it's a Node app"         ─────────►  source ✓, build started
  here's the dish           ─────────►  build ✓, then package, provision, release, health check
```

If the kitchen goes quiet for 60 seconds, head office stops waiting. If the customer cancels, the next "still cooking" is answered with "that order is gone", and the kitchen bins it.

## Compared with NestJS and Django

This is the job of BullMQ in NestJS, or Celery in Django: a producer, a queue, and workers elsewhere. Those workers connect to a shared Redis or RabbitMQ. Ours may not: a runner that can reach the queue's database can read everyone's jobs. So the queue stays inside head office, and the runner sees it only through six small HTTP routes.

## Story 1: Asking without nagging

**Problem.** The runner has to ask, because nothing may call *it*. Asking once a minute makes every deployment wait up to a minute. Asking ten times a second is a lot of pointless requests.

**History.** Early web chat had the same problem and settled on **long polling**: the server keeps the request open until it has something to say. Amazon SQS and GitHub's own Actions runners fetch work this way.

**Decision.** `POST /runner/v1/builds/claim` is held for up to 25 seconds and answered the moment a build arrives. In Go this is almost free: a waiting request is one goroutine blocked on a channel. The queue *is* an unbuffered channel (`offers` in `internal/buildqueue/queue.go`), where a build waiting for a runner meets a runner waiting for a build.

**Trade-off.** A held request outlives the server's normal 30-second write limit, so this route sets its own.

## Story 2: A lease, not a gift

**Problem.** A runner takes a build and its machine loses power. Nobody will ever say "it failed".

**History.** This is an old problem in distributed systems: silence from a crashed machine looks exactly like silence from a slow one. The usual answer is the **lease**, described by Gray and Cheriton in 1989: ownership that expires unless it is renewed.

**Decision.** A build is leased for 60 seconds, and every message about it renews the lease. When it runs out there are two cases:

| The runner… | What Sprout does |
|---|---|
| never said a word about the build | offers it again: the answer was probably lost, and nothing had started |
| had started | fails it as `runner_lost`: nobody can say how far it got |

A runner that is only *busy* counts as alive, so builds waiting behind it are fine. If no runner at all is heard from for a minute, the deployment fails with `runner_unavailable`, not an endless spinner.

**Trade-off.** We could retry a lost build automatically. But a build that crashes its machine would then crash the next one too. One clear failure and a "Deploy again" is simpler and safer.

## Story 3: Why the leases are not in the database

**Problem.** Queues usually live somewhere durable, so the obvious design is lease columns in PostgreSQL.

**Decision.** They live in memory. Sprout's API is one process on purpose, and holds a database lock to prove it. When it restarts, unfinished deployments are already marked failed. A lease that survived the restart would protect a deployment that is already over. What *is* stored is `deployments.runner_id`: which runner got the build. If a runner turns out to be bad, you can find everything it made.

**Trade-off.** Restarting the API fails the builds in progress, as before. Several API processes, or restarts that spare builds, would need leases in the database.

## Story 4: Saying it twice must be harmless

**Problem.** The runner uploads a release and the connection drops before the answer. Did it arrive? The runner cannot know, so it must send again.

**Decision.** Every message can be repeated:
- "It's a Node app" twice: the second is accepted and ignored.
- The release twice: the build has already ended, so the answer is `410 build_gone`.

`410` always means one thing: *stop working on this*. It doesn't matter if the build finished, was cancelled, expired, or never belonged to this runner. That keeps the runner simple, and tells a nosy runner nothing about other runners' builds.

The runner sorts every failure in the same way: a 4xx is final, anything else is worth repeating with growing pauses.

## Story 5: One goroutine owns the build

**Problem.** Heartbeats, reports and uploads arrive on many request goroutines, while a cancel or timeout can happen at any moment. Shared state plus locks invites the bug where a late report changes a build that has already ended.

**Decision.** The goroutine inside `Queue.Build` owns the build. Requests don't touch its state: they send it a message and wait for the reply. It handles one message at a time, and once it returns, there is nobody left to change anything. This is Go's "share memory by communicating".

To the deployment worker nothing changed. `Queue.Build` looks exactly like building locally: a call that takes source and returns a release. Queueing, cancelling and time limits all kept working without a new line.

## Story 6: Splitting the kitchen from the office

**Problem.** The build code lived in `buildjob`, next to deployments and the database. The runner is not allowed to contain the database driver (a test checks).

**Decision.** `internal/build` now holds only "source in, release out". The API uses it when `SPROUT_BUILDER=local`, and the runner always uses it. It's the same code either way, so an app can't build in one place and not in the other.

## What a broken-in runner can do

Assume the runner's machine falls. The attacker can read the source of builds it is given, and hand back a poisoned release for *those* apps. They can't list other builds, touch other runners' builds, see users, or reach the database.

So head office treats the release as untrusted. It caps the size, unpacks server apps only inside a locked-down container, and checks a static site file by file. The failure code must look like a code, so it can't carry a message.

## Safe defaults

- `sprout-runner` uses gVisor unless told otherwise, and refuses to start without it. Forgetting a setting must not remove a wall.
- At startup it removes build containers left by an earlier run that was killed. Without this, a build that never ends would run forever.
- On a normal stop it reports `runner_stopped` at once, so nobody waits for a lease to run out.

## Try it

Start the API as usual with one extra setting, `SPROUT_BUILDER=runner`. Then from `backend/`, with `DATABASE_URL` set:

```bash
(umask 077; go run ./cmd/sprout-admin runner add my-mac > runner-token)
```

```bash
SPROUT_API_URL=http://127.0.0.1:8080 SPROUT_RUNNER_TOKEN_FILE=runner-token SPROUT_PACKAGE_CACHE_DIR="$HOME/.sprout-local/packages" SPROUT_CONTAINER_RUNTIME=runc go run ./cmd/sprout-runner work
```

`runc` is for practice on a Mac without gVisor. Deploy something, and watch the runner's log. Then stop the runner with Ctrl-C in the middle of a build.

## Verification

- Lease timing is tested on a fake clock (`testing/synctest`), so "60 seconds of silence" takes no time and is exact.
- The runner's loop is tested against the real routes and queue over HTTP: success, failures, a bad connection, cancelling, stopping, and being revoked.
- With real programs, three apps (Node, Python, Vite) built at once and went live. Then: no runner, a runner killed with `kill -9`, one stopped politely, one revoked mid-build, and an API restarted mid-build. Each ended with the right message, left no build container behind, and the previous version kept serving.
- With the API on the Mac and the runner's Docker in the practice VPS under gVisor, all builds ran in the VM and none on the Mac.
- No token appeared in either log.

**A correction along the way.** I assumed Go's `ReadTimeout` would cut off a held request, and wrote code and a comment saying so. Removing the code broke no test, and Go's source showed why: the limit is lifted once the request has been read. It matters for slow *uploads*, and that is what the test now covers. A safeguard you can delete without a test noticing is only a guess.

## Known gaps

- Finished apps still run beside the API, so the API's machine still needs Docker. Step three moves them.
- The runner program itself has only run on the Mac. Step four puts it on its own machine, over HTTPS.
- Releases must be built for the kind of processor that runs them. That can't go wrong while both are the same machine type, and won't matter once the runner does both.
- Source and releases pass through the API's memory: at most two releases of 64 MiB at a time. Object storage can take over later.
- Cancelling reaches the runner at its next heartbeat, within about 10 seconds.
- Any runner can be given any build. There is no choosing by region or workspace.

## Explain-back checkpoint

1. Why does the runner ask for work, instead of head office sending it?
2. What is the difference between giving a runner a build and leasing it one?
3. A runner takes a build and is never heard from. When does Sprout try again, and when does it give up?
4. Why is it fine that leases disappear when the API restarts?
5. The runner sends its release twice. What happens the second time, and why is that answer useful?
6. If the runner's machine is broken into, what can the attacker change, and what can't they reach?
