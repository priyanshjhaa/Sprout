import { sql } from "drizzle-orm";
import {
  boolean,
  check,
  index,
  integer,
  pgEnum,
  pgTable,
  primaryKey,
  text,
  timestamp,
  uniqueIndex,
  uuid,
  varchar,
} from "drizzle-orm/pg-core";

export const workspaceRole = pgEnum("workspace_role", ["owner", "editor", "viewer"]);
export const applicationRole = pgEnum("application_role", ["editor", "viewer"]);
export const applicationAccessMode = pgEnum("application_access_mode", ["workspace", "restricted"]);
export const applicationLifecycle = pgEnum("application_lifecycle", ["active", "paused", "archived"]);
export const sourceProvider = pgEnum("source_provider", ["github", "gitlab", "manual", "agent"]);
export const deploymentStatus = pgEnum("deployment_status", ["queued", "building", "live", "failed", "cancelled", "succeeded"]);
export const deploymentStage = pgEnum("deployment_stage", [
  "source",
  "build",
  "package",
  "provision",
  "release",
  "health_check",
]);
export const operationStatus = pgEnum("operation_status", ["pending", "running", "succeeded", "failed", "skipped"]);
export const resourceType = pgEnum("resource_type", ["postgres", "object_storage"]);
export const resourceStatus = pgEnum("resource_status", ["provisioning", "healthy", "degraded", "disconnected"]);
export const variableClassification = pgEnum("variable_classification", ["plain", "secret", "managed"]);
export const agentRunStatus = pgEnum("agent_run_status", ["queued", "running", "completed", "failed", "cancelled"]);
export const agentEventType = pgEnum("agent_event_type", [
  "application_created",
  "source_connected",
  "resource_requested",
  "deployment_created",
  "deployment_live",
]);

const timestamps = () => ({
  createdAt: timestamp("created_at", { withTimezone: true }).defaultNow().notNull(),
  updatedAt: timestamp("updated_at", { withTimezone: true }).defaultNow().notNull(),
});

export const users = pgTable(
  "users",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    authProvider: varchar("auth_provider", { length: 32 }).notNull(),
    authSubject: varchar("auth_subject", { length: 255 }).notNull(),
    email: varchar("email", { length: 320 }).notNull(),
    displayName: varchar("display_name", { length: 120 }).notNull(),
    avatarUrl: text("avatar_url"),
    ...timestamps(),
  },
  (table) => [
    uniqueIndex("users_auth_identity_unique").on(table.authProvider, table.authSubject),
    uniqueIndex("users_email_lower_unique").on(sql`lower(${table.email})`),
  ],
);

// Personal access tokens let the CLI, CI and coding agents call the deploy API
// as a user. Only a SHA-256 hash of the token is stored: the token itself carries
// 256 random bits, so a fast hash is enough, and it is shown once at creation.
export const apiTokens = pgTable(
  "api_tokens",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    userId: uuid("user_id").notNull().references(() => users.id, { onDelete: "cascade" }),
    name: varchar("name", { length: 80 }).notNull(),
    tokenHash: varchar("token_hash", { length: 64 }).notNull(),
    // The last characters of the token, so a person can recognise which one it is.
    hint: varchar("hint", { length: 4 }).notNull(),
    createdAt: timestamp("created_at", { withTimezone: true }).defaultNow().notNull(),
    expiresAt: timestamp("expires_at", { withTimezone: true }).notNull(),
    lastUsedAt: timestamp("last_used_at", { withTimezone: true }),
    revokedAt: timestamp("revoked_at", { withTimezone: true }),
  },
  (table) => [
    uniqueIndex("api_tokens_hash_unique").on(table.tokenHash),
    index("api_tokens_user_idx").on(table.userId, table.createdAt),
    check("api_tokens_hash_format", sql`${table.tokenHash} ~ '^[0-9a-f]{64}$'`),
    check("api_tokens_name_present", sql`length(trim(${table.name})) > 0`),
    check("api_tokens_expiry_after_creation", sql`${table.expiresAt} > ${table.createdAt}`),
  ],
);

// Runners are the machines that build and run untrusted applications. They belong
// to whoever operates Sprout, not to a workspace, so no user owns one and only
// the sprout-admin command creates them. Like an access token, a runner's token
// is stored only as a hash. It has no expiry, because an unnoticed one would take
// every application down; it works until the runner is revoked. Revoked rows stay,
// so past work can still be traced to the machine that did it.
export const runners = pgTable(
  "runners",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    name: varchar("name", { length: 63 }).notNull(),
    tokenHash: varchar("token_hash", { length: 64 }).notNull(),
    hint: varchar("hint", { length: 4 }).notNull(),
    createdAt: timestamp("created_at", { withTimezone: true }).defaultNow().notNull(),
    lastSeenAt: timestamp("last_seen_at", { withTimezone: true }),
    revokedAt: timestamp("revoked_at", { withTimezone: true }),
  },
  (table) => [
    uniqueIndex("runners_token_hash_unique").on(table.tokenHash),
    uniqueIndex("runners_active_name_unique").on(table.name).where(sql`${table.revokedAt} is null`),
    check("runners_token_hash_format", sql`${table.tokenHash} ~ '^[0-9a-f]{64}$'`),
    check("runners_name_format", sql`${table.name} ~ '^[a-z0-9]+(-[a-z0-9]+)*$'`),
  ],
);

export const workspaces = pgTable(
  "workspaces",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    slug: varchar("slug", { length: 63 }).notNull(),
    name: varchar("name", { length: 120 }).notNull(),
    createdBy: uuid("created_by").notNull().references(() => users.id, { onDelete: "restrict" }),
    ...timestamps(),
  },
  (table) => [
    uniqueIndex("workspaces_slug_unique").on(table.slug),
    check("workspaces_slug_format", sql`${table.slug} ~ '^[a-z0-9]+(?:-[a-z0-9]+)*$'`),
  ],
);

export const workspaceMemberships = pgTable(
  "workspace_memberships",
  {
    workspaceId: uuid("workspace_id").notNull().references(() => workspaces.id, { onDelete: "cascade" }),
    userId: uuid("user_id").notNull().references(() => users.id, { onDelete: "cascade" }),
    role: workspaceRole("role").notNull(),
    createdAt: timestamp("created_at", { withTimezone: true }).defaultNow().notNull(),
  },
  (table) => [
    primaryKey({ columns: [table.workspaceId, table.userId] }),
    index("workspace_memberships_user_idx").on(table.userId),
  ],
);

// Only a SHA-256 digest is persisted; the random invitation token is returned once.
export const workspaceInvitations = pgTable("workspace_invitations", {
  id: uuid("id").defaultRandom().primaryKey(),
  workspaceId: uuid("workspace_id").notNull().references(() => workspaces.id, { onDelete: "cascade" }),
  email: varchar("email", { length: 320 }).notNull(),
  role: workspaceRole("role").notNull(),
  tokenHash: varchar("token_hash", { length: 64 }).notNull(),
  createdBy: uuid("created_by").notNull().references(() => users.id, { onDelete: "restrict" }),
  createdAt: timestamp("created_at", { withTimezone: true }).defaultNow().notNull(),
  expiresAt: timestamp("expires_at", { withTimezone: true }).notNull(),
  acceptedAt: timestamp("accepted_at", { withTimezone: true }),
  revokedAt: timestamp("revoked_at", { withTimezone: true }),
}, (table) => [
  uniqueIndex("workspace_invitations_token_unique").on(table.tokenHash),
  uniqueIndex("workspace_invitations_pending_email_unique").on(table.workspaceId, table.email)
    .where(sql`${table.acceptedAt} is null and ${table.revokedAt} is null`),
  check("workspace_invitations_role", sql`${table.role} in ('editor', 'viewer')`),
  check("workspace_invitations_email", sql`${table.email} = lower(trim(${table.email}))`),
]);

export const applications = pgTable(
  "applications",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    workspaceId: uuid("workspace_id").notNull().references(() => workspaces.id, { onDelete: "cascade" }),
    name: varchar("name", { length: 120 }).notNull(),
    slug: varchar("slug", { length: 63 }).notNull(),
    description: text("description").notNull().default(""),
    accessMode: applicationAccessMode("access_mode").default("workspace").notNull(),
    lifecycle: applicationLifecycle("lifecycle").default("active").notNull(),
    defaultHostname: varchar("default_hostname", { length: 253 }).notNull(),
    createdBy: uuid("created_by").notNull().references(() => users.id, { onDelete: "restrict" }),
    ...timestamps(),
  },
  (table) => [
    uniqueIndex("applications_workspace_slug_unique").on(table.workspaceId, table.slug),
    uniqueIndex("applications_default_hostname_unique").on(table.defaultHostname),
    index("applications_workspace_updated_idx").on(table.workspaceId, table.updatedAt),
    check("applications_slug_format", sql`${table.slug} ~ '^[a-z0-9]+(?:-[a-z0-9]+)*$'`),
  ],
);

export const sourceConnections = pgTable(
  "source_connections",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    applicationId: uuid("application_id").notNull().references(() => applications.id, { onDelete: "cascade" }),
    provider: sourceProvider("provider").notNull(),
    repositoryOwner: varchar("repository_owner", { length: 120 }),
    repositoryName: varchar("repository_name", { length: 180 }),
    defaultBranch: varchar("default_branch", { length: 255 }).default("main").notNull(),
    ...timestamps(),
  },
  (table) => [
    uniqueIndex("source_connections_application_unique").on(table.applicationId),
    check(
      "source_connections_repository_identity",
      sql`${table.provider} in ('manual', 'agent') or (${table.repositoryOwner} is not null and ${table.repositoryName} is not null)`,
    ),
  ],
);

export const deployments = pgTable(
  "deployments",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    applicationId: uuid("application_id").notNull().references(() => applications.id, { onDelete: "cascade" }),
    sourceConnectionId: uuid("source_connection_id").references(() => sourceConnections.id, { onDelete: "set null" }),
    triggeredBy: uuid("triggered_by").references(() => users.id, { onDelete: "set null" }),
    // The runner this build was handed to; null when the API built it itself.
    runnerId: uuid("runner_id").references(() => runners.id, { onDelete: "set null" }),
    status: deploymentStatus("status").default("queued").notNull(),
    simulated: boolean("simulated").default(false).notNull(),
    branch: varchar("branch", { length: 255 }),
    commitSha: varchar("commit_sha", { length: 64 }),
    failureCode: varchar("failure_code", { length: 80 }),
    durationMs: integer("duration_ms"),
    // Reference to a real build's output in the local artifact store. The bytes
    // never enter PostgreSQL; the digest lets a later step verify what it loads.
    artifactId: varchar("artifact_id", { length: 32 }),
    artifactSha256: varchar("artifact_sha256", { length: 64 }),
    artifactBytes: integer("artifact_bytes"),
    // How the release is served: a Node process in a container, or static files
    // read straight from the artifact. Set by the runner once it has inspected the source.
    runtime: varchar("runtime", { length: 16 }).default("node").notNull(),
    createdAt: timestamp("created_at", { withTimezone: true }).defaultNow().notNull(),
    startedAt: timestamp("started_at", { withTimezone: true }),
    finishedAt: timestamp("finished_at", { withTimezone: true }),
  },
  (table) => [
    index("deployments_application_created_idx").on(table.applicationId, table.createdAt),
    index("deployments_status_idx").on(table.status),
    // Real and simulated jobs share the worker, so at most one may be active per application.
    uniqueIndex("deployments_one_active_per_app").on(table.applicationId)
      .where(sql`${table.status} in ('queued', 'building')`),
    // The release currently serving traffic. Promoting a new one demotes the old in the same transaction.
    uniqueIndex("deployments_one_live_per_app").on(table.applicationId)
      .where(sql`${table.status} = 'live'`),
    check("deployments_simulation_not_live", sql`not ${table.simulated} or ${table.status} <> 'live'`),
    check("deployments_runtime_known", sql`${table.runtime} in ('node', 'python', 'static')`),
    check("deployments_duration_nonnegative", sql`${table.durationMs} is null or ${table.durationMs} >= 0`),
    // NULL satisfies a CHECK, so each artifact column is tested for presence explicitly.
    check(
      "deployments_artifact_reference",
      sql`(${table.artifactId} is null and ${table.artifactSha256} is null and ${table.artifactBytes} is null)
        or (not ${table.simulated} and ${table.status} in ('succeeded', 'live')
          and ${table.artifactId} is not null and ${table.artifactId} ~ '^[0-9a-f]{32}$'
          and ${table.artifactSha256} is not null and ${table.artifactSha256} ~ '^[0-9a-f]{64}$'
          and ${table.artifactBytes} is not null and ${table.artifactBytes} between 1 and 67108864)`,
    ),
  ],
);

export const deploymentStageEvents = pgTable(
  "deployment_stage_events",
  {
    deploymentId: uuid("deployment_id").notNull().references(() => deployments.id, { onDelete: "cascade" }),
    stage: deploymentStage("stage").notNull(),
    status: operationStatus("status").default("pending").notNull(),
    failureCode: varchar("failure_code", { length: 80 }),
    startedAt: timestamp("started_at", { withTimezone: true }),
    finishedAt: timestamp("finished_at", { withTimezone: true }),
  },
  (table) => [
    primaryKey({ columns: [table.deploymentId, table.stage] }),
    index("deployment_stage_events_status_idx").on(table.status),
  ],
);

export const applicationResources = pgTable(
  "application_resources",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    applicationId: uuid("application_id").notNull().references(() => applications.id, { onDelete: "cascade" }),
    type: resourceType("type").notNull(),
    status: resourceStatus("status").default("provisioning").notNull(),
    plan: varchar("plan", { length: 80 }).notNull(),
    ...timestamps(),
  },
  (table) => [index("application_resources_application_idx").on(table.applicationId)],
);

export const environmentVariableMetadata = pgTable(
  "environment_variable_metadata",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    applicationId: uuid("application_id").notNull().references(() => applications.id, { onDelete: "cascade" }),
    key: varchar("key", { length: 128 }).notNull(),
    classification: variableClassification("classification").default("plain").notNull(),
    required: boolean("required").default(false).notNull(),
    ...timestamps(),
  },
  (table) => [
    uniqueIndex("environment_variable_metadata_app_key_unique").on(table.applicationId, table.key),
    check("environment_variable_metadata_key_format", sql`${table.key} ~ '^[A-Z_][A-Z0-9_]*$'`),
  ],
);

export const applicationAccessGrants = pgTable(
  "application_access_grants",
  {
    applicationId: uuid("application_id").notNull().references(() => applications.id, { onDelete: "cascade" }),
    userId: uuid("user_id").notNull().references(() => users.id, { onDelete: "cascade" }),
    role: applicationRole("role").notNull(),
    grantedBy: uuid("granted_by").references(() => users.id, { onDelete: "set null" }),
    createdAt: timestamp("created_at", { withTimezone: true }).defaultNow().notNull(),
  },
  (table) => [
    primaryKey({ columns: [table.applicationId, table.userId] }),
    index("application_access_grants_user_idx").on(table.userId),
  ],
);

export const agentRuns = pgTable(
  "agent_runs",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    workspaceId: uuid("workspace_id").notNull().references(() => workspaces.id, { onDelete: "cascade" }),
    requestedBy: uuid("requested_by").references(() => users.id, { onDelete: "set null" }),
    applicationId: uuid("application_id").references(() => applications.id, { onDelete: "set null" }),
    status: agentRunStatus("status").default("queued").notNull(),
    createdAt: timestamp("created_at", { withTimezone: true }).defaultNow().notNull(),
    startedAt: timestamp("started_at", { withTimezone: true }),
    finishedAt: timestamp("finished_at", { withTimezone: true }),
  },
  (table) => [
    index("agent_runs_workspace_created_idx").on(table.workspaceId, table.createdAt),
    index("agent_runs_status_idx").on(table.status),
  ],
);

export const agentRunEvents = pgTable(
  "agent_run_events",
  {
    agentRunId: uuid("agent_run_id").notNull().references(() => agentRuns.id, { onDelete: "cascade" }),
    sequence: integer("sequence").notNull(),
    type: agentEventType("type").notNull(),
    status: operationStatus("status").default("pending").notNull(),
    applicationId: uuid("application_id").references(() => applications.id, { onDelete: "set null" }),
    deploymentId: uuid("deployment_id").references(() => deployments.id, { onDelete: "set null" }),
    createdAt: timestamp("created_at", { withTimezone: true }).defaultNow().notNull(),
    finishedAt: timestamp("finished_at", { withTimezone: true }),
  },
  (table) => [
    primaryKey({ columns: [table.agentRunId, table.sequence] }),
    check("agent_run_events_sequence_positive", sql`${table.sequence} > 0`),
  ],
);

export type User = typeof users.$inferSelect;
export type Workspace = typeof workspaces.$inferSelect;
export type Application = typeof applications.$inferSelect;
export type Deployment = typeof deployments.$inferSelect;
export type AgentRun = typeof agentRuns.$inferSelect;
