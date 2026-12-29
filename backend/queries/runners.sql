-- Runners: the machines that build and run applications. Only the SHA-256 hash
-- of a runner's token is ever stored.

-- name: InsertRunner :one
INSERT INTO runners (name, token_hash, hint)
VALUES (sqlc.arg(name), sqlc.arg(token_hash), sqlc.arg(hint))
RETURNING id, name, hint, created_at, last_seen_at, revoked_at;

-- Every runner, working ones first. Revoked ones stay listed as history.
-- name: ListRunners :many
SELECT id, name, hint, created_at, last_seen_at, revoked_at
FROM runners
ORDER BY revoked_at IS NOT NULL, name, created_at DESC;

-- name: RevokeRunner :execrows
UPDATE runners SET revoked_at = now()
WHERE name = $1 AND revoked_at IS NULL;

-- The authentication lookup: a runner that was not revoked, by token hash.
-- name: GetRunnerByTokenHash :one
SELECT id, name FROM runners
WHERE token_hash = $1 AND revoked_at IS NULL;

-- Best-effort "last seen" stamp, written at most once a minute per runner.
-- name: TouchRunner :exec
UPDATE runners SET last_seen_at = now()
WHERE id = $1 AND (last_seen_at IS NULL OR last_seen_at < now() - interval '1 minute');
