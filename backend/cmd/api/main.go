package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/clerk/clerk-sdk-go/v2"
	"github.com/go-chi/chi/v5"
	"github.com/priyanshjhaa/Sprout/backend/internal/apitoken"
	"github.com/priyanshjhaa/Sprout/backend/internal/application"
	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	"github.com/priyanshjhaa/Sprout/backend/internal/buildjob"
	"github.com/priyanshjhaa/Sprout/backend/internal/config"
	"github.com/priyanshjhaa/Sprout/backend/internal/database"
	"github.com/priyanshjhaa/Sprout/backend/internal/database/dbgen"
	"github.com/priyanshjhaa/Sprout/backend/internal/deployment"
	"github.com/priyanshjhaa/Sprout/backend/internal/httpapi"
	"github.com/priyanshjhaa/Sprout/backend/internal/identity"
	"github.com/priyanshjhaa/Sprout/backend/internal/nodeapp"
	"github.com/priyanshjhaa/Sprout/backend/internal/npmfetch"
	"github.com/priyanshjhaa/Sprout/backend/internal/pypifetch"
	"github.com/priyanshjhaa/Sprout/backend/internal/pythonapp"
	runnerpkg "github.com/priyanshjhaa/Sprout/backend/internal/runner"
	apprt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
	"github.com/priyanshjhaa/Sprout/backend/internal/sandbox"
	"github.com/priyanshjhaa/Sprout/backend/internal/sharing"
	"github.com/priyanshjhaa/Sprout/backend/internal/team"
)

const serviceName = "sprout-api"

func main() {
	os.Exit(realMain())
}

func realMain() int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	appConfig, err := config.Load(os.LookupEnv)
	if err != nil {
		logger.Error("configuration invalid", "error", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := database.Open(ctx, appConfig.DatabaseURL)
	if err != nil {
		logger.Error("database connection failed")
		return 1
	}
	defer pool.Close()

	deploymentRepository := deployment.NewSQLRepository(pool)
	startupCtx, startupCancel := context.WithTimeout(ctx, 10*time.Second)
	releaseWorkerLock, err := deploymentRepository.AcquireProcessLock(startupCtx)
	startupCancel()
	if err != nil {
		logger.Error("deployment worker ownership or recovery failed; only one API process is supported")
		return 1
	}
	defer releaseWorkerLock()

	// Simulations always run. Real builds run untrusted code in Docker, so they
	// exist only when explicitly enabled for local development.
	var runner deployment.Runner = deployment.Staged(deployment.Simulate)
	jobTimeout := 15 * time.Second
	var sources, artifacts *artifact.Store
	var appsServer *http.Server
	var appURL func(workspaceSlug, applicationSlug string) string
	var kickRuntime func()
	if builds := appConfig.LocalBuilds; builds.Enabled {
		if sources, err = artifact.Open(builds.SourceDirectory); err != nil {
			logger.Error("SPROUT_SOURCE_DIR must be an existing private (0700) directory")
			return 1
		}
		defer sources.Close()
		if artifacts, err = artifact.Open(builds.ArtifactDirectory); err != nil {
			logger.Error("SPROUT_ARTIFACT_DIR must be an existing private (0700) directory")
			return 1
		}
		defer artifacts.Close()
		packages, err := npmfetch.New(builds.PackageCacheDirectory, npmfetch.BuildPlatform())
		if err != nil {
			logger.Error("SPROUT_PACKAGE_CACHE_DIR must be an absolute directory private to this user (0700)")
			return 1
		}
		// Every build and app container runs under one named runtime. Check
		// the Docker host has it now, so a missing gVisor stops startup
		// instead of failing each build, and never falls back to runc.
		if err := sandbox.Require(ctx, builds.ContainerRuntime); err != nil {
			logger.Error("SPROUT_CONTAINER_RUNTIME is not installed on the Docker host", "runtime", builds.ContainerRuntime)
			return 1
		}
		logger.Info("container runtime", "runtime", builds.ContainerRuntime)
		builder, err := nodeapp.NewRunner(nodeapp.DefaultImage, 3*time.Minute, packages)
		if err != nil {
			logger.Error("node build runner configuration invalid")
			return 1
		}
		builder.WithSandbox(builds.ContainerRuntime)
		// Both registries share the cache: npm tarballs and Python wheels are
		// named by different digests and cannot collide.
		wheels, err := pypifetch.New(builds.PackageCacheDirectory, pypifetch.BuildPlatform())
		if err != nil {
			logger.Error("SPROUT_PACKAGE_CACHE_DIR must be an absolute directory private to this user (0700)")
			return 1
		}
		pythonBuilder, err := pythonapp.NewRunner(pythonapp.DefaultImage, 3*time.Minute, wheels)
		if err != nil {
			logger.Error("python build runner configuration invalid")
			return 1
		}
		pythonBuilder.WithSandbox(builds.ContainerRuntime)
		// The worker lock is held and interrupted jobs are recovered, so nothing
		// in flight can own a stored file: reclaim what a crash left behind.
		sweepCtx, sweepCancel := context.WithTimeout(ctx, 30*time.Second)
		referenced, err := deploymentRepository.ReferencedArtifacts(sweepCtx)
		if err == nil {
			var removed int
			removed, err = buildjob.Sweep(sweepCtx, sources, artifacts, referenced)
			logger.Info("build storage swept", "removed", removed)
		}
		sweepCancel()
		if err != nil {
			logger.Error("build storage sweep failed")
			return 1
		}
		driver, err := apprt.NewDocker(nodeapp.DefaultImage, pythonapp.DefaultImage)
		if err != nil {
			logger.Error("runtime driver configuration invalid")
			return 1
		}
		driver.WithSandbox(builds.ContainerRuntime).WithEgress(builds.AppNetwork)
		// In web-only mode the host's firewall must already be in force:
		// prove it from inside the app network before any app can start.
		if err := driver.CheckEgress(ctx); err != nil {
			logger.Error("SPROUT_APP_NETWORK=web-only but the host's network rules are not in force; run deploy/runner/sprout-egress apply", "detail", err.Error())
			return 1
		}
		logger.Info("app network", "policy", builds.AppNetwork)
		// Applications do not survive a restart: remove their containers and any
		// release files that no live deployment owns. Live ones start on demand.
		cleanCtx, cleanCancel := context.WithTimeout(ctx, 30*time.Second)
		live, err := deploymentRepository.LiveDeployments(cleanCtx)
		if err == nil {
			var removed int
			removed, err = apprt.CleanupStale(cleanCtx, driver, live)
			logger.Info("runtime cleaned", "removed", removed)
		}
		cleanCancel()
		if err != nil {
			logger.Error("runtime cleanup failed; is Docker running?")
			return 1
		}
		defer func() {
			stopCtx, stop := context.WithTimeout(context.Background(), 20*time.Second)
			defer stop()
			if err := apprt.StopAll(stopCtx, driver); err != nil {
				logger.Error("running applications could not all be stopped; startup cleanup will remove them")
			}
		}()
		supervisor, err := apprt.NewSupervisor(driver, artifacts, logger, apprt.MaxRunning)
		if err != nil {
			logger.Error("runtime supervisor configuration invalid")
			return 1
		}
		defer supervisor.Close() // joins in-flight starts before the containers are stopped
		proxy, err := apprt.NewProxy(appConfig.Apps.Domain, deploymentRepository.LiveRoute, supervisor, artifacts, logger)
		if err != nil {
			logger.Error("application proxy configuration invalid")
			return 1
		}
		supervisor.StartReconciler(deploymentRepository.RuntimeDesired, apprt.DefaultReconcileInterval, apprt.DefaultIdleTimeout)
		kickRuntime = supervisor.Kick
		appsServer = proxy.NewServer(appConfig.Apps.Address)
		appURL = appConfig.Apps.URL
		runner = buildjob.NewRunner(sources, artifacts, builder, pythonBuilder, driver, buildjob.DefaultHealthCheck, runner, logger)
		// Downloading packages, installing, building and starting can all take
		// a while on a first build; later builds reuse the package cache.
		jobTimeout = 6 * time.Minute
		logger.Warn("local builds enabled: uploaded code runs in Docker on this machine")
	}
	worker, err := deployment.NewManager(deploymentRepository, runner, logger, 2, 8, jobTimeout)
	if err != nil {
		logger.Error("deployment worker configuration invalid")
		return 1
	}
	defer func() {
		if err := worker.Close(); err != nil {
			logger.Error("deployment worker shutdown incomplete; persisted jobs will be recovered on restart")
		}
	}()

	readiness := func(ctx context.Context) error {
		if err := deploymentRepository.CheckOwnership(ctx); err != nil {
			return err
		}
		if err := worker.Ready(); err != nil {
			return err
		}
		return database.Ping(ctx, pool)
	}

	queries := dbgen.New(pool)
	repository := application.NewSQLRepository(queries)
	service := application.NewService(repository)
	if kickRuntime != nil {
		service.OnLifecycleChange(kickRuntime)
	}
	sharingService := sharing.NewService(queries)
	teamService := team.NewService(pool, identity.ClerkProfileProvider{})
	clerk.SetKey(appConfig.ClerkSecretKey)
	tokenService := apitoken.NewService(apitoken.NewSQLRepository(queries))
	identityService := identity.NewService(identity.ClerkProfileProvider{}, identity.NewSQLRepository(pool))
	router := httpapi.NewRouter(logger, readiness, appConfig.WebOrigins...)
	router.Route("/api/v1", func(api chi.Router) {
		api.Use(httpapi.AuthenticationMiddleware(identityService, tokenService, logger, appConfig.WebOrigins...))
		httpapi.RegisterIdentityRoutes(api, identityService, logger)
		httpapi.RegisterCapabilityRoutes(api, httpapi.Capabilities{LocalBuilds: appConfig.LocalBuilds.Enabled})
		httpapi.RegisterApplicationRoutes(api, service, logger, appURL)
		httpapi.RegisterSharingRoutes(api, sharingService, logger)
		httpapi.RegisterTeamRoutes(api, teamService, logger)
		httpapi.RegisterTokenRoutes(api, tokenService, logger)
		httpapi.RegisterDeploymentSimulationRoutes(api, worker, logger)
		httpapi.RegisterDeploymentStreamRoutes(api, worker, logger, ctx)
		if appConfig.LocalBuilds.Enabled {
			httpapi.RegisterDeploymentRoutes(api, worker, buildjob.NewIntake(sources, worker), logger)
			httpapi.RegisterBuildStreamRoutes(api, worker, logger, ctx)
		}
	})

	httpapi.RegisterRunnerRoutes(router, runnerpkg.NewService(runnerpkg.NewSQLRepository(queries)), logger)

	return run(ctx, appConfig, logger, router, appsServer)
}

func run(
	ctx context.Context,
	appConfig config.Config,
	logger *slog.Logger,
	handler http.Handler,
	appsServer *http.Server,
) int {
	listener, err := net.Listen("tcp", appConfig.APIAddress)
	if err != nil {
		logger.Error("listen failed", "error", err)
		return 1
	}

	// The public application listener lives and dies with the API: if either
	// stops, both do. It exists only when local builds are enabled.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	appsDone := make(chan error, 1)
	if appsServer != nil {
		appsListener, err := net.Listen("tcp", appsServer.Addr)
		if err != nil {
			_ = listener.Close()
			logger.Error("applications listen failed", "error", err)
			return 1
		}
		logger.Info("applications listening", "address", appsListener.Addr().String(), "domain", appConfig.Apps.Domain)
		go func() {
			err := httpapi.Serve(ctx, appsListener, appsServer)
			cancel()
			appsDone <- err
		}()
	} else {
		appsDone <- nil
	}

	server := httpapi.NewServer(listener.Addr().String(), handler)
	logger.Info("server listening", "service", serviceName, "address", listener.Addr().String())

	code := 0
	if err := httpapi.Serve(ctx, listener, server); err != nil {
		logger.Error("server stopped unexpectedly", "error", err)
		code = 1
	}
	cancel()
	if err := <-appsDone; err != nil {
		logger.Error("applications server stopped unexpectedly", "error", err)
		code = 1
	}
	if code == 0 {
		logger.Info("server stopped", "service", serviceName)
	}

	return code
}
