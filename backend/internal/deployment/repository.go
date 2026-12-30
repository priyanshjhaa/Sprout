package deployment

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	"github.com/priyanshjhaa/Sprout/backend/internal/authorization"
	"github.com/priyanshjhaa/Sprout/backend/internal/database/dbgen"
	"github.com/priyanshjhaa/Sprout/backend/internal/runtime"
	"github.com/priyanshjhaa/Sprout/backend/internal/wishlist"
)

type SQLRepository struct {
	pool          *pgxpool.Pool
	guardMu       sync.Mutex
	guard         *pgxpool.Conn
	guardRequired bool
}

func NewSQLRepository(pool *pgxpool.Pool) *SQLRepository { return &SQLRepository{pool: pool} }
func parseID(value string) (pgtype.UUID, error) {
	var id pgtype.UUID
	if err := id.Scan(value); err != nil || !id.Valid {
		return id, ErrInvalid
	}
	return id, nil
}
func scopeIDs(scope Scope) (pgtype.UUID, pgtype.UUID, error) {
	app, err := parseID(scope.ApplicationID)
	if err != nil {
		return app, pgtype.UUID{}, err
	}
	user, err := parseID(scope.UserID)
	return app, user, err
}
func permission(ctx context.Context, q *dbgen.Queries, scope Scope, edit bool) error {
	app, user, err := scopeIDs(scope)
	if err != nil {
		return err
	}
	row, err := q.GetApplicationAuthorization(ctx, dbgen.GetApplicationAuthorizationParams{WorkspaceSlug: scope.WorkspaceSlug, ApplicationID: app, UserID: user})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	access := authorization.ApplicationAccess{WorkspaceRole: authorization.WorkspaceRole(row.WorkspaceRole), Mode: authorization.AccessMode(row.AccessMode), IsCreator: row.IsCreator}
	if row.GrantRole.Valid {
		access.Grant = authorization.ApplicationRole(row.GrantRole.ApplicationRole)
	}
	if !access.CanView() {
		return ErrNotFound
	}
	if edit && !access.CanEdit() {
		return ErrForbidden
	}
	return nil
}
func (r *SQLRepository) Authorize(ctx context.Context, scope Scope, edit bool) error {
	return permission(ctx, dbgen.New(r.pool), scope, edit)
}
func rollback(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}
func (r *SQLRepository) Create(ctx context.Context, scope Scope) (Job, error) {
	if err := r.CheckOwnership(ctx); err != nil {
		return Job{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Job{}, err
	}
	defer rollback(tx)
	q := dbgen.New(tx)
	if err = permission(ctx, q, scope, true); err != nil {
		return Job{}, err
	}
	app, user, err := scopeIDs(scope)
	if err != nil {
		return Job{}, err
	}
	row, err := q.CreateDeployment(ctx, dbgen.CreateDeploymentParams{ApplicationID: app, UserID: user, WorkspaceSlug: scope.WorkspaceSlug, Simulated: scope.Simulated})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return Job{}, ErrConflict
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, err
	}
	if err = q.InitializeDeploymentStages(ctx, row.ID); err != nil {
		return Job{}, err
	}
	if !scope.Simulated {
		if err = q.InitializeRuntimeStages(ctx, row.ID); err != nil {
			return Job{}, err
		}
	}
	job, err := mapJob(ctx, q, row)
	if err != nil {
		return Job{}, err
	}
	return job, tx.Commit(ctx)
}
func (r *SQLRepository) List(ctx context.Context, scope Scope) ([]Job, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	q := dbgen.New(tx)
	if err = permission(ctx, q, scope, false); err != nil {
		return nil, err
	}
	app, user, _ := scopeIDs(scope)
	rows, err := q.ListDeployments(ctx, dbgen.ListDeploymentsParams{ApplicationID: app, UserID: user, WorkspaceSlug: scope.WorkspaceSlug, Simulated: scope.Simulated})
	if err != nil {
		return nil, err
	}
	jobs := make([]Job, 0, len(rows))
	for _, row := range rows {
		job, err := mapJob(ctx, q, row)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, tx.Commit(ctx)
}
func get(ctx context.Context, q *dbgen.Queries, scope Scope, id string) (dbgen.Deployment, error) {
	app, user, err := scopeIDs(scope)
	if err != nil {
		return dbgen.Deployment{}, err
	}
	jobID, err := parseID(id)
	if err != nil {
		return dbgen.Deployment{}, err
	}
	row, err := q.GetDeployment(ctx, dbgen.GetDeploymentParams{ApplicationID: app, UserID: user, WorkspaceSlug: scope.WorkspaceSlug, DeploymentID: jobID, Simulated: scope.Simulated})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, ErrNotFound
	}
	return row, err
}
func (r *SQLRepository) Get(ctx context.Context, scope Scope, id string) (Job, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Job{}, err
	}
	defer rollback(tx)
	q := dbgen.New(tx)
	row, err := get(ctx, q, scope, id)
	if err != nil {
		return Job{}, err
	}
	job, err := mapJob(ctx, q, row)
	if err != nil {
		return Job{}, err
	}
	return job, tx.Commit(ctx)
}
func (r *SQLRepository) Cancel(ctx context.Context, scope Scope, id string) (Job, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Job{}, err
	}
	defer rollback(tx)
	q := dbgen.New(tx)
	row, err := get(ctx, q, scope, id)
	if err != nil {
		return Job{}, err
	}
	if _, err = q.LockDeployment(ctx, row.ID); err != nil {
		return Job{}, err
	}
	if err = permission(ctx, q, scope, true); err != nil {
		return Job{}, err
	}
	count, err := finish(ctx, q, row.ID, "cancelled", "job_cancelled", nil)
	if err != nil {
		return Job{}, err
	}
	if count == 0 {
		return Job{}, ErrConflict
	}
	row, err = get(ctx, q, scope, id)
	if err != nil {
		return Job{}, err
	}
	job, err := mapJob(ctx, q, row)
	if err != nil {
		return Job{}, err
	}
	return job, tx.Commit(ctx)
}
func (r *SQLRepository) Start(ctx context.Context, scope Scope, id string) error {
	if err := r.CheckOwnership(ctx); err != nil {
		return err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	q := dbgen.New(tx)
	jobID, err := parseID(id)
	if err != nil {
		return err
	}
	row, err := q.LockDeployment(ctx, jobID)
	if err != nil {
		return err
	}
	if row.ApplicationID.String() != scope.ApplicationID || row.TriggeredBy.String() != scope.UserID {
		return ErrNotFound
	}
	if err = permission(ctx, q, scope, true); err != nil {
		return err
	}
	app, user, _ := scopeIDs(scope)
	application, err := q.GetApplicationForMember(ctx, dbgen.GetApplicationForMemberParams{ApplicationID: app, UserID: user, WorkspaceSlug: scope.WorkspaceSlug})
	if err != nil {
		return err
	}
	if application.Lifecycle != "active" {
		return ErrConflict
	}
	count, err := q.StartDeployment(ctx, jobID)
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrConflict
	}
	return tx.Commit(ctx)
}
func (r *SQLRepository) Advance(ctx context.Context, id, stage, status string) error {
	if err := r.CheckOwnership(ctx); err != nil {
		return err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	q := dbgen.New(tx)
	jobID, err := parseID(id)
	if err != nil {
		return err
	}
	row, err := q.LockDeployment(ctx, jobID)
	if err != nil {
		return err
	}
	if row.Status != "building" {
		return ErrConflict
	}
	// Protect ordering in persistence, not just in the worker's loop.
	events, err := q.ListDeploymentStages(ctx, jobID)
	if err != nil {
		return err
	}
	found := false
	for _, event := range events {
		if string(event.Stage) == stage {
			found = true
			break
		}
		if event.Status != "succeeded" {
			return ErrConflict
		}
	}
	if !found {
		return ErrInvalid
	}
	count, err := q.AdvanceDeploymentStage(ctx, dbgen.AdvanceDeploymentStageParams{DeploymentID: jobID, Stage: dbgen.DeploymentStage(stage), Status: dbgen.OperationStatus(status)})
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrConflict
	}
	return tx.Commit(ctx)
}
func (r *SQLRepository) Finish(ctx context.Context, id, status, code string, output *artifact.Descriptor) (bool, error) {
	if err := r.CheckOwnership(ctx); err != nil {
		return false, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	q := dbgen.New(tx)
	jobID, err := parseID(id)
	if err != nil {
		return false, err
	}
	row, err := q.LockDeployment(ctx, jobID)
	if err != nil {
		return false, err
	}
	if row.Status != "queued" && row.Status != "building" {
		return false, nil
	} // cancellation wins over late completion
	// Only a succeeded or live real build may reference an artifact, and a live
	// one must; the schema enforces this too, but rejecting here keeps the
	// error a stable domain error.
	if output != nil && ((status != "succeeded" && status != "live") || row.Simulated) {
		return false, ErrInvalid
	}
	if status == "live" && (output == nil || row.Simulated) {
		return false, ErrInvalid
	}
	if status == "succeeded" || status == "live" {
		events, err := q.ListDeploymentStages(ctx, jobID)
		if err != nil {
			return false, err
		}
		if len(events) != stageCount(row.Simulated) {
			return false, ErrConflict
		}
		for _, event := range events {
			if event.Status != "succeeded" {
				return false, ErrConflict
			}
		}
	}
	if status == "live" {
		// The unique live index requires the old release to be demoted first;
		// doing both in one transaction means routing never sees two or none.
		if _, err = q.DemoteLiveDeployments(ctx, dbgen.DemoteLiveDeploymentsParams{ApplicationID: row.ApplicationID, ID: jobID}); err != nil {
			return false, err
		}
	}
	if _, err = finish(ctx, q, jobID, status, code, output); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}
func finish(ctx context.Context, q *dbgen.Queries, id pgtype.UUID, status, code string, output *artifact.Descriptor) (int64, error) {
	if status != "succeeded" && status != "live" && status != "failed" && status != "cancelled" {
		return 0, ErrInvalid
	}
	params := dbgen.FinishDeploymentParams{ID: id, Status: dbgen.DeploymentStatus(status), FailureCode: pgtype.Text{String: code, Valid: code != ""}}
	if output != nil {
		params.ArtifactID = pgtype.Text{String: output.ID, Valid: true}
		params.ArtifactSha256 = pgtype.Text{String: output.SHA256, Valid: true}
		params.ArtifactBytes = pgtype.Int4{Int32: int32(output.Size), Valid: true}
	}
	count, err := q.FinishDeployment(ctx, params)
	if err != nil || count == 0 {
		return count, err
	}
	if status != "succeeded" && status != "live" {
		err = q.FinishDeploymentStages(ctx, dbgen.FinishDeploymentStagesParams{DeploymentID: id, FailureCode: params.FailureCode})
	}
	return count, err
}
func mapJob(ctx context.Context, q *dbgen.Queries, row dbgen.Deployment) (Job, error) {
	job := Job{ID: row.ID.String(), ApplicationID: row.ApplicationID.String(), Simulated: row.Simulated, Status: string(row.Status), CreatedAt: row.CreatedAt.Time, Stages: []Stage{}}
	if row.FailureCode.Valid {
		job.FailureCode = &row.FailureCode.String
	}
	if row.StartedAt.Valid {
		job.StartedAt = &row.StartedAt.Time
	}
	if row.FinishedAt.Valid {
		job.FinishedAt = &row.FinishedAt.Time
	}
	events, err := q.ListDeploymentStages(ctx, row.ID)
	if err != nil {
		return Job{}, err
	}
	for _, event := range events {
		stage := Stage{Name: string(event.Stage), Status: string(event.Status)}
		if event.FailureCode.Valid {
			stage.FailureCode = &event.FailureCode.String
		}
		job.Stages = append(job.Stages, stage)
	}
	return job, nil
}

// ReferencedArtifacts lists artifact IDs that deployments still point at. Any
// other file in the artifact store is an orphan from an interrupted build.
func (r *SQLRepository) ReferencedArtifacts(ctx context.Context) (map[string]bool, error) {
	ids, err := dbgen.New(r.pool).ListReferencedArtifacts(ctx)
	if err != nil {
		return nil, err
	}
	referenced := make(map[string]bool, len(ids))
	for _, id := range ids {
		referenced[id] = true
	}
	return referenced, nil
}

// AcquireProcessLock deliberately supports one worker-owning API process.
// A dedicated DB connection holds a session lock; startup fails if already held.
// Recovery happens only after ownership is acquired, never across live replicas.
func (r *SQLRepository) AcquireProcessLock(ctx context.Context) (func(), error) {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	var acquired bool
	if err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock(hashtext(current_schema()), 1936749167)").Scan(&acquired); err != nil || !acquired {
		conn.Release()
		if err != nil {
			return nil, err
		}
		return nil, ErrUnavailable
	}
	released := false
	release := func() {
		r.guardMu.Lock()
		defer r.guardMu.Unlock()
		if released {
			return
		}
		released = true
		if r.guard == conn {
			r.guard = nil
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		// Close instead of returning a possibly still-locked connection to the pool.
		_ = conn.Conn().Close(cleanup)
		conn.Release()
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		release()
		return nil, err
	}
	q := dbgen.New(tx)
	ids, err := q.RecoverInterruptedDeployments(ctx)
	if err == nil {
		for _, id := range ids {
			err = q.FinishDeploymentStages(ctx, dbgen.FinishDeploymentStagesParams{DeploymentID: id, FailureCode: pgtype.Text{String: "process_interrupted", Valid: true}})
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		rollback(tx)
		release()
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		release()
		return nil, err
	}
	r.guardMu.Lock()
	r.guard = conn
	r.guardRequired = true
	r.guardMu.Unlock()
	return release, nil
}

// A dead ownership connection must not be silently replaced by a pooled one.
// This is a single-process development worker, not a distributed lease system.
func (r *SQLRepository) CheckOwnership(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	r.guardMu.Lock()
	defer r.guardMu.Unlock()
	if r.guard == nil {
		if r.guardRequired {
			return ErrUnavailable
		}
		return nil
	} // Repository-only tests do not run a process worker.
	if r.guard.Conn() == nil || r.guard.Conn().IsClosed() {
		return ErrUnavailable
	}
	if err := r.guard.Ping(ctx); err != nil {
		return ErrUnavailable
	}
	return nil
}

// LiveRoute finds an application by its public slugs for the routing proxy.
// Live applications are public, so there is deliberately no user or permission
// here; only what a visitor to the URL may learn is returned.
func (r *SQLRepository) LiveRoute(ctx context.Context, workspaceSlug, applicationSlug string) (runtime.Route, error) {
	row, err := dbgen.New(r.pool).GetLiveRelease(ctx, dbgen.GetLiveReleaseParams{WorkspaceSlug: workspaceSlug, ApplicationSlug: applicationSlug})
	if errors.Is(err, pgx.ErrNoRows) {
		return runtime.Route{}, runtime.ErrNoApp
	}
	if err != nil {
		return runtime.Route{}, err
	}
	route := runtime.Route{Release: runtime.Release{ApplicationID: row.ApplicationID.String()}, Lifecycle: string(row.Lifecycle)}
	if row.DeploymentID.Valid && row.ArtifactID.Valid && row.ArtifactSha256.Valid && row.ArtifactBytes.Valid {
		route.Live = true
		route.Release.Runtime = runtime.RuntimeNode
		if row.Runtime.Valid {
			route.Release.Runtime = row.Runtime.String
		}
		route.Release.DeploymentID = row.DeploymentID.String()
		route.Artifact = artifact.Descriptor{ID: row.ArtifactID.String, SHA256: row.ArtifactSha256.String, Size: int64(row.ArtifactBytes.Int32)}
	}
	return route, nil
}

// RuntimeDesired reports what the runtime should be holding: every live
// release with its application's lifecycle, and the real deployments still in
// progress, whose resources must survive the reconciler.
func (r *SQLRepository) RuntimeDesired(ctx context.Context) (runtime.Desired, error) {
	q := dbgen.New(r.pool)
	rows, err := q.ListLiveReleases(ctx)
	if err != nil {
		return runtime.Desired{}, err
	}
	var desired runtime.Desired
	for _, row := range rows {
		desired.Live = append(desired.Live, runtime.Route{
			Release:   runtime.Release{ApplicationID: row.ApplicationID.String(), DeploymentID: row.DeploymentID.String(), Runtime: row.Runtime},
			Lifecycle: string(row.Lifecycle),
			Live:      true,
		})
	}
	ids, err := q.ListInProgressDeployments(ctx)
	if err != nil {
		return runtime.Desired{}, err
	}
	for _, id := range ids {
		desired.InProgress = append(desired.InProgress, id.String())
	}
	return desired, nil
}

// SetRuntime records how a building deployment will be served. The database
// also restricts the value, but rejecting here keeps the error a domain error.
func (r *SQLRepository) SetRuntime(ctx context.Context, id, kind string) error {
	if kind != runtime.RuntimeNode && kind != runtime.RuntimePython && kind != runtime.RuntimeStatic {
		return ErrInvalid
	}
	if err := r.CheckOwnership(ctx); err != nil {
		return err
	}
	jobID, err := parseID(id)
	if err != nil {
		return err
	}
	count, err := dbgen.New(r.pool).SetDeploymentRuntime(ctx, dbgen.SetDeploymentRuntimeParams{ID: jobID, Runtime: kind})
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrConflict
	}
	return nil
}

// AssignRunner records which runner was given a building deployment.
func (r *SQLRepository) AssignRunner(ctx context.Context, id, runnerID string) error {
	if err := r.CheckOwnership(ctx); err != nil {
		return err
	}
	jobID, err := parseID(id)
	if err != nil {
		return err
	}
	runner, err := parseID(runnerID)
	if err != nil {
		return err
	}
	count, err := dbgen.New(r.pool).AssignDeploymentRunner(ctx, dbgen.AssignDeploymentRunnerParams{ID: jobID, RunnerID: runner})
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrConflict
	}
	return nil
}

// Wishes lists every application runners should be serving.
func (r *SQLRepository) Wishes(ctx context.Context) ([]wishlist.App, error) {
	rows, err := dbgen.New(r.pool).ListWishes(ctx)
	if err != nil {
		return nil, err
	}
	apps := make([]wishlist.App, 0, len(rows))
	for _, row := range rows {
		apps = append(apps, wishlist.App{
			Workspace: row.WorkspaceSlug, Application: row.ApplicationSlug,
			ApplicationID: row.ApplicationID.String(), DeploymentID: row.DeploymentID.String(),
			Runtime: row.Runtime, Lifecycle: string(row.Lifecycle),
			Artifact: artifact.Descriptor{ID: row.ArtifactID.String, SHA256: row.ArtifactSha256.String, Size: int64(row.ArtifactBytes.Int32)},
		})
	}
	return apps, nil
}

// LiveArtifact finds a stored release by its artifact ID, but only while that
// release is live; anything else is ErrNotFound.
func (r *SQLRepository) LiveArtifact(ctx context.Context, id string) (artifact.Descriptor, error) {
	row, err := dbgen.New(r.pool).GetLiveArtifact(ctx, pgtype.Text{String: id, Valid: true})
	if errors.Is(err, pgx.ErrNoRows) {
		return artifact.Descriptor{}, ErrNotFound
	}
	if err != nil {
		return artifact.Descriptor{}, err
	}
	return artifact.Descriptor{ID: row.ArtifactID.String, SHA256: row.ArtifactSha256.String, Size: int64(row.ArtifactBytes.Int32)}, nil
}
