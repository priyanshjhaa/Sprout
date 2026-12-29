# Runner identity: a second door with its own key

Production splits Sprout across two machines. Head office holds the API, the database and secrets. The **runner** builds and runs strangers' code, and phones head office for work. This is the first of four steps towards that split: before a runner can ask for work, Sprout has to know *which* runner is asking, and be able to shut one out.

Nothing about building or running apps changes yet. A runner can prove who it is, and that is all it can do.

Commits:
- `refactor: share how bearer secrets are made and checked`
- `feat: give runners an identity and an API of their own`
- these docs

## The mental model

Head office has a front door for people (`/api/v1`) and now a staff entrance for branch kitchens (`/runner/v1`). Each door has its own lock:

```
person   ── sprout_pat_… or a browser session ──► /api/v1     apps, workspaces, team
runner   ── sprout_run_… ───────────────────────► /runner/v1  "who am I?" (work comes next)

operator ── sits at head office with the database ──► sprout-admin runner add | list | revoke
```

A person's key does not turn in the staff entrance, and a runner's key does not turn in the front door. And there is no door at all for *making* runner keys: that happens inside the building.

## Compared with NestJS and Django

In NestJS the two doors would be two controllers with two guards. In Django REST Framework, two URL prefixes with different authentication classes. `sprout-admin` is what a Django management command (`manage.py add_runner`) is: code that runs next to the database, not behind a URL.

## Story 1: Who may add a runner?

**Problem.** Every other object in Sprout is created over HTTP by a signed-in person, so an "Add runner" button is the obvious design. But a runner builds *everybody's* code. Sprout's most powerful role is workspace owner, and anyone who signs up owns a workspace. A web route for adding runners would need a role that doesn't exist, and a mistake in checking it would let one tenant collect every other tenant's source code.

**History.** Self-hosted CI met this early. GitLab lets instance administrators register shared runners, while project owners can only add runners for their own projects. The two kinds are kept apart because of who would see whose code.

**Decision.** No route creates runners. `sprout-admin` connects straight to PostgreSQL, so being able to use it means already holding the database credentials, and someone with those has nothing left to steal. The `runners` table has no workspace or owner column for the same reason.

**Trade-off.** Adding a runner means logging in to the head-office machine. That's fine for a handful of runners. A hosted admin screen would need operator accounts first.

## Story 2: Two trees instead of one longer allowlist

**Problem.** Personal access tokens already share `/api/v1` with browser sessions, with an allowlist of what a token may call. Runners could have been a third kind of credential there.

**Decision.** Runner routes live in their own tree with their own middleware (`internal/httpapi/runners.go`). With one shared tree, every new user route would raise the question "can a runner call this?", and forgetting to ask is a hole. With two trees the answer is always no: a route is open to runners only by being written inside `RegisterRunnerRoutes`.

`TestEachCredentialOpensOnlyItsOwnDoor` puts both APIs on one router and tries every key in every lock.

**Trade-off.** A little repetition, since there are two middlewares that both read a bearer header.

## Story 3: A key with no expiry date

**Problem.** Personal access tokens always expire, within a year at most. The same rule for runners looks safer. But when a person's token expires, one person logs in again. When a runner's token expires, every app on it stops being managed, at a moment nobody chose.

**History.** Expired credentials and certificates that nobody was watching are a classic cause of large outages. Teams answer in one of two ways: rotate automatically, or don't expire and make revoking easy.

**Decision.** No expiry. In exchange:
- **Revoking is instant.** Every request looks the token up, so the next one fails.
- **`last seen` is recorded**, so a runner that went quiet is visible in `sprout-admin runner list`.
- **Revoked rows stay.** When jobs record which runner did them, a bad runner's work can still be traced. The name can be used again by a new machine with a new token.

**Trade-off.** A stolen token works until someone notices. Automatic rotation can come later; replacing one today is revoke, then add.

## Story 4: "No" and "ask me later" are different answers

**Problem.** A runner will soon run unattended and has to react to failures by itself. If the database is down for a minute and the API says "unauthenticated", a sensible runner gives up for good. If a revoked runner is told "try again", it hammers the API forever.

**Decision.** The two never look alike:

| What happened | API | `sprout-runner` exit code |
|---|---|---|
| token wrong or revoked | `401 runner_unauthenticated` | 2: stop, a person must act |
| database unavailable | `503 runner_lookup_unavailable` | 1: worth retrying |
| API unreachable | (no answer) | 1: worth retrying |

## Story 5: The program that knows nothing

**Problem.** The runner's machine is the one we *assume* gets broken into. Whatever its program contains, an attacker has.

**Decision.** `sprout-runner` holds one token and an address. It doesn't link the database driver or the user login library, and `TestRunnerDoesNotLinkTheDatabase` checks its dependency list. It refuses a token file that other users on the machine could read, and refuses plain `http://` to any other machine, so the token can't cross a network unencrypted.

**Trade-off.** The token prefix is written down twice, once per side, with a test keeping them equal. Importing the server's package would have pulled the database driver in.

## The refactor

Runner tokens are made exactly like access tokens: a prefix, then 256 random bits, stored only as a SHA-256 hash. Now that there are two users of that code, it lives in `internal/secret`. What the two kinds *don't* share stays apart: expiry, ownership and limits.

## Request trace: `sprout-runner check`

```
read the token file (refuse if others can read it) → shape check
GET /runner/v1/self, Authorization: Bearer sprout_run_…
  → runner middleware → shape check (garbage never reaches the database)
  → SHA-256 → row with that hash and no revoked_at?  no → 401
  → stamp last_seen_at (at most once a minute; failing to is ignored)
  → {"id": "…", "name": "vps-1"}
```

## Try it

With the API running and `DATABASE_URL` set, from `backend/`:

```bash
(umask 077; go run ./cmd/sprout-admin runner add vps-1 > runner-token)
```

```bash
SPROUT_API_URL=http://127.0.0.1:8080 SPROUT_RUNNER_TOKEN_FILE=runner-token go run ./cmd/sprout-runner check
```

```bash
go run ./cmd/sprout-admin runner revoke vps-1
```

Run the check again after revoking: the same token is refused. Delete `runner-token` when you are done.

## Verification

- The service tests cover token shape, name rules, and telling a bad token from an outage. The lifecycle test runs against PostgreSQL in a rolled-back transaction: add, authenticate, duplicate name, revoke, reuse the name, and the old token staying dead.
- With real binaries, a running API and the local database: add printed the token to stdout only; the check named the runner; the runner token got `401` on `/api/v1`; a real personal access token got `401` on `/runner/v1`; revoking took effect on the next request; a token file with mode 644 was refused.
- The API's log contained no runner token.

## Known gaps

- At this step the runner can't do anything yet. Builds came next: see [Builds on the runner](runner-builds-learning.md).
- So far both programs have only run on one machine. The two-machine test comes in step four.
- No automatic token rotation, and no rate limiting on failed attempts.

## Explain-back checkpoint

1. Why is there no web route for adding a runner, even for workspace owners?
2. What would go wrong if runner routes lived under `/api/v1` with an allowlist?
3. Access tokens expire and runner tokens don't. Why is that the safer choice for each?
4. The database goes down for a minute. What must the API *not* tell the runner, and why?
5. Why does a test check which libraries `sprout-runner` contains?
