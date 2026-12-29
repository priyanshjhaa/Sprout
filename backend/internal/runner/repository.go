package runner

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/priyanshjhaa/Sprout/backend/internal/database/dbgen"
)

type SQLRepository struct{ queries *dbgen.Queries }

func NewSQLRepository(queries *dbgen.Queries) *SQLRepository { return &SQLRepository{queries: queries} }

func (r *SQLRepository) Insert(ctx context.Context, name, hash, hint string) (Runner, error) {
	row, err := r.queries.InsertRunner(ctx, dbgen.InsertRunnerParams{Name: name, TokenHash: hash, Hint: hint})
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.ConstraintName == "runners_active_name_unique" {
		return Runner{}, ErrNameTaken
	}
	if err != nil {
		return Runner{}, err
	}
	return mapRunner(row.ID, row.Name, row.Hint, row.CreatedAt, row.LastSeenAt, row.RevokedAt), nil
}

func (r *SQLRepository) List(ctx context.Context) ([]Runner, error) {
	rows, err := r.queries.ListRunners(ctx)
	if err != nil {
		return nil, err
	}
	runners := make([]Runner, 0, len(rows))
	for _, row := range rows {
		runners = append(runners, mapRunner(row.ID, row.Name, row.Hint, row.CreatedAt, row.LastSeenAt, row.RevokedAt))
	}
	return runners, nil
}

func (r *SQLRepository) Revoke(ctx context.Context, name string) (bool, error) {
	count, err := r.queries.RevokeRunner(ctx, name)
	return count > 0, err
}

func (r *SQLRepository) FindByHash(ctx context.Context, hash string) (Identity, error) {
	row, err := r.queries.GetRunnerByTokenHash(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return Identity{}, ErrNotFound
	}
	if err != nil {
		return Identity{}, err
	}
	return Identity{ID: row.ID.String(), Name: row.Name}, nil
}

func (r *SQLRepository) Touch(ctx context.Context, id string) error {
	var parsed pgtype.UUID
	if err := parsed.Scan(id); err != nil {
		return err
	}
	return r.queries.TouchRunner(ctx, parsed)
}

func mapRunner(id pgtype.UUID, name, hint string, created, seen, revoked pgtype.Timestamptz) Runner {
	return Runner{ID: id.String(), Name: name, Hint: hint, CreatedAt: created.Time, LastSeenAt: optional(seen), RevokedAt: optional(revoked)}
}

func optional(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	return &value.Time
}
