# Sprout

Sprout is a deployment platform for small, purpose-built applications, including the many now written by coding agents.

It explores a simple product question:

> What should the cloud look like when software is small, temporary, highly customized, and increasingly written by coding agents?

The goal is to make putting a small application online feel as simple as sharing a link. A developer or coding agent provides the application; Sprout handles the path from source code to a healthy public URL, along with configuration, logs, data, and the team that looks after it. See the [deployment strategy](./deployment-strategy.md) for the decisions behind this.

This repository contains the dashboard, the PostgreSQL schema and local setup, and a Go API. Clerk handles sign-in; Go verifies sessions, maps users to local identities, and enforces workspace membership. With local builds enabled, an uploaded static site, Node.js server, or website built with npm is built in a sealed, offline Docker container and served at a public local URL.

## Product direction

Sprout begins where code generation ends:

```text
Application code
      ↓
Build and isolate
      ↓
Health check
      ↓
Managed URL
      ↓
Database · Secrets · Storage · Logs
      ↓
Public URL · your team operates it
```

Deployment is the core scope. Sprout does not generate code and is not a prompt-to-app builder: coding agents, the CLI, and the dashboard are all clients of the same deploy API. The interesting product and engineering work is turning untrusted code into a safe, calm, running application anyone can open, while a team keeps control of it.

## Current frontend

The prototype includes:

- A scroll-driven landing page that explains the application lifecycle inside one persistent visual environment
- A simplified semantic mobile landing experience
- Clerk sign-in and a personal workspace created on first use
- Responsive workspace shell and navigation
- Deploy entry flow: create an application, upload a `.tar` to build it (when local builds are on), or run a simulation
- Searchable application library
- Application overview with lifecycle state and the latest deployment
- Build and simulation history with live progress and plain-language failures
- Team and per-application roles that control who can deploy and manage an app
- Application settings: name, description, pause, resume, archive, restore
- Loading, empty, failure, and responsive states

The dashboard keeps only **Deploy**, **Apps**, and **Team** in its navigation. Deployments and management stay inside the selected application. Logs, environment variables, and attached resources are not part of the current scope (see the [deployment strategy](./deployment-strategy.md)).

## Technology

- [Next.js](https://nextjs.org/) App Router
- React and TypeScript
- Tailwind CSS
- [TanStack Query](https://tanstack.com/query/latest) for server-state-shaped data
- [Clerk](https://clerk.com/docs) for user sessions
- Lucide icons
- A typed HTTP adapter for application data, with focused mocks for unfinished capabilities

The frontend uses an explicit API boundary. Components consume typed TanStack Query hooks rather than importing fixtures directly. Application views, access controls, workspace teams, and deployment simulations now use the Go API. Simulation detail pages receive live SSE progress and support cancellation; they do not execute application code or produce a live URL. Logs and environment provisioning remain mock previews.

## Getting started

Repository layout:

```text
frontend/     The Next.js app: landing page and dashboard
backend/      The Go API and runtime
  database/   PostgreSQL schema and migrations (Drizzle is the only schema owner)
docs/         Design records and per-milestone learning notes
compose.yaml  Local PostgreSQL
.env          One ignored configuration file at the root, shared by frontend and backend
```

Requirements:

- Node.js 20 or newer
- npm
- Go 1.27.x for backend development
- `sqlc` 1.31.x for generating typed Go queries
- Docker, for PostgreSQL and the local application runtime

Install dependencies:

```bash
(cd frontend && npm install)
(cd backend/database && npm install)
```

Create a Clerk development application and place its publishable key and secret key in the ignored `.env` file at the repository root, using `.env.example` as a guide. Keep the secret out of `NEXT_PUBLIC_` variables and commits.

Start and migrate PostgreSQL. The optional seed adds an `acme` example workspace for local database experiments; new Clerk users receive their own personal workspace automatically.

```bash
cd backend/database
npm run up
npm run migrate
# Optional: npm run seed
```

From the repository root, load the ignored local configuration into the shell that starts Go:

```bash
set -a
source .env
source .env.local
set +a
```

Only source an environment file you trust. Then generate, verify, and run the backend:

```bash
cd backend
sqlc generate
sqlc vet
go test ./...
go vet ./...
go run ./cmd/api
```

The API listens on `http://127.0.0.1:8080`. In another terminal, run `npm run dev` from `frontend/` and open [http://localhost:3000](http://localhost:3000). Verify the API liveness endpoint with:

```bash
curl http://127.0.0.1:8080/health/live
```

Set `SPROUT_API_ADDRESS` to override the default address. `/health/live` reports that the process is alive, while `/health/ready` now checks the PostgreSQL pool before reporting that the API is ready for traffic.

The API supports `/api/v1/me`, a membership-scoped workspace lookup, and listing, creating, viewing, and updating applications under `/api/v1/workspaces/{workspaceSlug}/applications`. Protected routes require `Authorization: Bearer <Clerk session token>`. The Go service verifies the token, then maps the Clerk subject to a local user ID before querying PostgreSQL. The reviewed contract is in [`backend/openapi/openapi.yaml`](./backend/openapi/openapi.yaml).

Press `Ctrl+C` in the server terminal to perform a graceful shutdown.

To deploy from a terminal, install the CLI from `backend/` with `go install ./cmd/sprout`, create a token on the dashboard's Access tokens page, then run `sprout login` and `sprout deploy <folder>`. The API must run with `SPROUT_ENABLE_LOCAL_BUILDS=1`. See [the CLI notes](docs/cli-learning.md).

To let a coding agent deploy, register `sprout mcp` as an MCP server in the agent (for Claude Code: `claude mcp add sprout -- ~/go/bin/sprout mcp`, run inside the project). Its `deploy` tool takes a folder of that project or a public GitHub repository at a commit. See [the MCP notes](docs/mcp-learning.md).

For database work, follow the [local PostgreSQL setup](docs/local-postgres.md) to start the localhost-only Docker service and apply the Drizzle migration.

Useful demo routes:

```text
/                                      Landing experience
/sign-in                               Clerk sign-in
/sign-up                               Clerk sign-up
/start                                 Open or create your personal workspace
/workspace/{workspace-slug}/deploy     Deploy an application
/workspace/{workspace-slug}/apps       Application library
/workspace/{workspace-slug}/apps/{id}  Application overview
```

## Project commands

From `frontend/`:

```bash
npm run dev        # Start the development server
npm run build      # Create a production build
npm run start      # Run the production build
npm run lint       # Run ESLint
npm run typecheck  # Run TypeScript without emitting files
npm test           # Run the browser-side unit tests
```

From `backend/database/`:

```bash
npm run up         # Start the local PostgreSQL container
npm run status     # Check PostgreSQL container health
npm run generate   # Generate a migration after editing schema.ts
npm run migrate    # Apply pending Drizzle migrations
npm run check      # Verify the migration history
npm run seed       # Add idempotent local demo records
npm run down       # Stop PostgreSQL without deleting its data
```

The production build currently uses Next.js with webpack because the restricted development environment used for this prototype does not permit one of Turbopack's internal CSS worker operations.

## Source structure

```text
frontend/src/
├── app/                  Next.js routes and layouts
├── components/
│   ├── access/           Sharing and roles
│   ├── apps/             App library, shell, and overview
│   ├── dashboard/        Workspace navigation
│   ├── deploy/           Deploy entry flow
│   ├── deployments/      Deployment history and details
│   ├── marketing/        Scroll-driven landing experience
│   └── settings/         Application configuration
├── lib/
│   ├── api/              HTTP adapter and remaining focused mocks
│   └── query/            Query keys and typed hooks
└── types/                Frontend domain types
```

The Go backend lives in `backend/`. Its `cmd/api` package is the executable entrypoint. Drizzle (`backend/database`) remains the only schema and migration owner; reviewed SQL in `backend/queries` is converted by `sqlc` into typed query methods used through the bounded `pgx` connection pool.

## Design principles

- Use one visual language across marketing and product surfaces.
- Keep the landing page expressive and the dashboard quiet.
- Show application health and required actions before infrastructure details.
- Introduce complexity through progressive disclosure.
- Use motion to explain state, not as decoration.
- Preserve semantic HTML, keyboard access, and reduced-motion behavior.
- Avoid premature infrastructure and speculative abstractions.

## Current boundary

The following capabilities are mocked and are not connected to production infrastructure:

- Private GitHub repositories (public repositories deploy through the MCP tool)
- Dashboard-triggered application builds and runtime containers (local Node build and artifact tooling exists)
- DNS and TLS provisioning
- Live log streaming
- Database and object-storage provisioning
- Secret encryption
- Rollbacks and destructive operations

The UI should be treated as a product and interaction prototype, not a hosting service.

## Roadmap

The next implementation phases are intentionally incremental:

1. ~~Local runtime~~ (done): built apps run in locked-down containers, are health-checked, and are served at `{app}.{workspace}.localhost` with real pause, resume, archive and idle sleep.
2. ~~Static sites~~ (done): a plain folder with `index.html`, served straight from the stored artifact.
3. ~~CLI `sprout deploy` and the MCP `deploy` tool~~ (done): log in with an access token, then deploy a folder from the terminal, or let a coding agent deploy a folder of its project or a public GitHub repository at a commit.
4. ~~`npm` installs~~ (done): apps may use packages from the public npm registry, fetched and checked by Sprout and installed in the offline build. A Node project without a `start` script, such as a Vite site, is built and served as a website.
5. ~~Python apps~~ (done): a hashed `requirements.txt` and a `Procfile`; Sprout fetches and checks the wheels from PyPI and installs them in the same offline build. Flask, FastAPI and similar apps work.
6. Production on a rented VPS: gVisor for every container (done), web-only network rules (done), a phone-home runner that builds and runs the apps (done), and then separate boxes for Sprout and for apps.
7. Later: private apps, private repositories, Postgres, encrypted secrets, artifact retention.

The full reasoning is in the [deployment strategy](./deployment-strategy.md).

Sprout should remain deployable on a deliberately small initial architecture—one server, PostgreSQL, Docker, a reverse proxy, and only the supporting services justified by real product needs.

## Project documentation

- [Deployment strategy: scope, inputs, and hosting](./deployment-strategy.md)
- [Frontend implementation plan](./frontend-implementation.md)
- [Go backend development and learning plan](./backend-development-learning-plan.md)
- [Backend systems story: why it is built this way](docs/backend-systems-story.md)
- [Authorization policy](docs/authorization-policy.md)
- [Workspace invitations: learning and verification](docs/workspace-invitations-learning.md)
- [Bounded deployment simulations: learning and verification](docs/deployment-worker-learning.md)
- [Live simulation progress: streaming and learning](docs/deployment-streaming-learning.md)
- [Source preparation: filesystem safety and learning](docs/source-preparation-learning.md)
- [The `sprout` CLI: deploying from the terminal](docs/cli-learning.md)
- [The MCP deploy tool: deploying from a coding agent](docs/mcp-learning.md)
- [npm installs: real Node apps and built websites](docs/npm-installs-learning.md)
- [Python apps: hashed wheels in the sealed build](docs/python-apps-learning.md)
- [gVisor: a second wall around untrusted code](docs/gvisor-learning.md)
- [Network house rules: apps may only talk to the web](docs/network-rules-learning.md)
- [Runner identity: a second door with its own key](docs/runner-identity-learning.md)
- [Builds on the runner: a kitchen in another building](docs/runner-builds-learning.md)
- [Apps on the runner: a wish list on the kitchen wall](docs/runner-apps-learning.md)
- [Node.js application build contract](docs/node-build-contract.md)
- [Database design](docs/database-design.md)
- [Local PostgreSQL setup](docs/local-postgres.md)
- [Repository implementation guidance](./AGENTS.md)
