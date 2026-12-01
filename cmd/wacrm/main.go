package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/shridarpatil/whatomate/internal/assignment"
	"github.com/shridarpatil/whatomate/internal/automation"
	"github.com/shridarpatil/whatomate/internal/calling"
	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/database"
	"github.com/shridarpatil/whatomate/internal/frontend"
	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/internal/mailer"
	"github.com/shridarpatil/whatomate/internal/middleware"
	"github.com/shridarpatil/whatomate/internal/queue"
	"github.com/shridarpatil/whatomate/internal/safehttp"
	"github.com/shridarpatil/whatomate/internal/scheduler"
	"github.com/shridarpatil/whatomate/internal/storage"
	"github.com/shridarpatil/whatomate/internal/tts"
	"github.com/shridarpatil/whatomate/internal/websocket"
	"github.com/shridarpatil/whatomate/internal/worker"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"github.com/zerodha/logf"
)

// consumerName identifies this process in the automation consumer group.
func consumerName() string {
	host, err := os.Hostname()
	if err != nil {
		host = "server"
	}
	return host + ":" + uuid.NewString()[:8]
}

var (
	Version   = "dev"
	BuildTime = "unknown"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "server":
		runServer(os.Args[2:])
	case "worker":
		runWorker(os.Args[2:])
	case "org":
		runOrg(os.Args[2:])
	case "version":
		fmt.Printf("WA CRM %s (built %s)\n", Version, BuildTime)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Printf("Unknown command: %s\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`WA CRM - WhatsApp Business API Platform

Usage:
  wacrm <command> [options]

Commands:
  server    Start the API server (with optional embedded workers)
  worker    Start background workers only (no API server)
  org       Organization administration (purge)
  version   Show version information
  help      Show this help message

Server Options:
  -config string    Path to config file (default "config.toml")
  -migrate          Run database migrations on startup
  -workers int      Number of embedded workers (0 to disable) (default 1)

Worker Options:
  -config string    Path to config file (default "config.toml")
  -workers int      Number of workers to run (default 1)

Examples:
  wacrm server                     # API + 1 embedded worker
  wacrm server -workers 0          # API only (no workers)
  wacrm server -workers 4          # API + 4 embedded workers
  wacrm server -migrate            # Run migrations and start server
  wacrm worker -workers 4          # 4 workers only (no API)
  wacrm org purge <id> -dry-run    # Show what purging an org would delete

Deployment Scenarios:
  All-in-one:    wacrm server
  Separate:      wacrm server -workers 0  (on API server)
                 wacrm worker -workers 4  (on worker server)`)
}

// ============================================================================
// SERVER COMMAND
// ============================================================================

func runServer(args []string) {
	serverFlags := flag.NewFlagSet("server", flag.ExitOnError)
	configPath := serverFlags.String("config", "config.toml", "Path to config file")
	migrate := serverFlags.Bool("migrate", false, "Run database migrations")
	numWorkers := serverFlags.Int("workers", 1, "Number of workers to run (0 to disable embedded workers)")
	_ = serverFlags.Parse(args)

	// Initialize logger
	lo := logf.New(logf.Opts{
		EnableColor:     true,
		Level:           logf.DebugLevel,
		EnableCaller:    true,
		TimestampFormat: "2006-01-02 15:04:05",
		DefaultFields:   []any{"app", "wacrm"},
	})

	lo.Info("Starting WA CRM server...", "version", Version)

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		lo.Fatal("Failed to load config", "error", err)
	}

	// Validate JWT secret
	if cfg.App.Environment == "production" && len(cfg.JWT.Secret) < 32 {
		lo.Fatal("JWT secret must be at least 32 characters in production")
	}
	if cfg.JWT.Secret == "" {
		lo.Warn("JWT secret is empty, using a random secret (tokens will not persist across restarts)")
	}

	// Warn if debug mode is on in production
	if cfg.App.Environment == "production" && cfg.App.Debug {
		lo.Warn("Debug mode is enabled in production! This may expose sensitive information.")
	}

	// Require explicit CORS origins in production
	if cfg.App.Environment == "production" && cfg.Server.AllowedOrigins == "" {
		lo.Fatal("server.allowed_origins must be set in production (e.g. \"https://app.example.com\")")
	}

	// Secrets at rest need a key (SEC-27).
	if err := cfg.CheckEncryptionKey(); err != nil {
		lo.Fatal(err.Error())
	}
	if cfg.App.EncryptionKey == "" {
		lo.Warn("!!! app.encryption_key is empty: WhatsApp tokens, app secrets and SSO secrets are stored in PLAIN TEXT. " +
			"Set an encryption key before using real credentials; existing values are encrypted on the next start.")
	}

	// Set log level based on environment
	if cfg.App.Environment == "production" {
		lo = logf.New(logf.Opts{
			Level:           logf.InfoLevel,
			TimestampFormat: "2006-01-02 15:04:05",
			DefaultFields:   []any{"app", "wacrm"},
		})
	}

	// Connect to PostgreSQL
	db, err := database.NewPostgres(&cfg.Database, cfg.App.Debug)
	if err != nil {
		lo.Fatal("Failed to connect to database", "error", err)
	}
	lo.Info("Connected to PostgreSQL")

	// Run migrations if requested
	if *migrate {
		if err := database.RunMigrationWithProgress(db, &cfg.DefaultAdmin); err != nil {
			lo.Fatal("Migration failed", "error", err)
		}
		// Backfill v2 graph for any legacy chatbot flow still on Steps[].
		// Idempotent — re-running is a no-op once every row is converted.
		if err := handlers.BackfillChatbotFlowGraph(db, lo); err != nil {
			lo.Fatal("Chatbot flow graph backfill failed", "error", err)
		}
	}

	// Encrypt secrets saved before a key was set (SEC-27), and report phone
	// numbers registered twice, which block their unique index (SEC-18).
	// Both are idempotent; a failure here is logged, not fatal.
	if err := database.EncryptPlaintextSecrets(db, cfg.App.EncryptionKey, lo); err != nil {
		lo.Error("Could not encrypt stored secrets", "error", err)
	}
	database.ReportDuplicatePhoneIDs(db, lo)
	database.ReportBatchJDuplicates(db, lo)

	// Connect to Redis
	rdb, err := database.NewRedis(&cfg.Redis)
	if err != nil {
		lo.Fatal("Failed to connect to Redis", "error", err)
	}
	lo.Info("Connected to Redis")

	// Initialize job queue
	jobQueue := queue.NewRedisQueue(rdb, lo)
	lo.Info("Job queue initialized")

	// Initialize Fastglue
	g := fastglue.NewGlue()

	// Initialize WhatsApp client
	waClient := whatsapp.NewWithBaseURL(lo, cfg.WhatsApp.BaseURL)

	// Initialize WebSocket hub
	wsHub := websocket.NewHub(lo)
	go wsHub.Run()
	lo.Info("WebSocket hub started")

	// Initialize app with dependencies
	// Shared HTTP client with connection pooling for external API calls
	httpClient := safehttp.NewClient(30 * time.Second)

	app := &handlers.App{
		Config:     cfg,
		DB:         db,
		Redis:      rdb,
		Log:        lo,
		WhatsApp:   waClient,
		WSHub:      wsHub,
		Queue:      jobQueue,
		HTTPClient: httpClient,
	}
	// Broadcasts about a contact reach only the users who can see it
	// (review SEC-28), through the single visibility rule.
	wsHub.SetAudience(app.UsersWhoCanSeeContact)

	// Initialize S3 client for call recordings (optional)
	var s3Client *storage.S3Client
	if cfg.Calling.RecordingEnabled && cfg.Storage.S3Bucket != "" {
		var err error
		s3Client, err = storage.NewS3Client(&cfg.Storage)
		if err != nil {
			lo.Warn("Failed to initialize S3 client for recordings, recording disabled", "error", err)
		} else {
			lo.Info("S3 client initialized for call recordings", "bucket", cfg.Storage.S3Bucket)
		}
	}

	// Initialize shared assignment engine (used by both chat and call transfers)
	assigner := assignment.New(db, rdb, lo)
	app.Assigner = assigner

	// Initialize CallManager (per-org calling_enabled DB setting controls access)
	app.CallManager = calling.NewManager(&cfg.Calling, s3Client, db, rdb, waClient, wsHub, assigner, lo)
	// An IVR condition node asks what the CRM knows about the caller. The
	// evaluator lives in handlers because compiling a contact filter needs the
	// organization's fields, stages and segments.
	app.CallManager.SetContactMatcher(app.CallMatcher())
	app.S3Client = s3Client
	// Account mail (password reset and email-change links, SEC-10). Without an
	// [smtp] host, admins are shown the links to hand over instead.
	app.Mailer = mailer.New(cfg.SMTP)
	if cfg.SMTP.Enabled() {
		lo.Info("SMTP configured for account mail", "host", cfg.SMTP.Host, "port", cfg.SMTP.Port)
	}
	lo.Info("Call manager initialized")

	// Initialize TTS if configured (requires piper binary + model)
	if cfg.TTS.PiperBinary != "" && cfg.TTS.PiperModel != "" {
		app.TTS = &tts.PiperTTS{
			BinaryPath:    cfg.TTS.PiperBinary,
			ModelPath:     cfg.TTS.PiperModel,
			OpusencBinary: cfg.TTS.OpusencBinary,
			AudioDir:      cfg.Calling.AudioDir,
		}
		lo.Info("TTS initialized", "piper", cfg.TTS.PiperBinary, "model", cfg.TTS.PiperModel)
	}

	// Parse allowed origins for CORS
	allowedOrigins := middleware.ParseAllowedOrigins(cfg.Server.AllowedOrigins)

	// Setup middleware (CORS is handled by corsWrapper at fasthttp level)
	g.Before(middleware.SecurityHeaders())
	g.Before(middleware.RequestLogger(lo))
	g.Before(middleware.CSRFProtection())

	// Setup routes
	setupRoutes(g, app, lo, cfg.Server.BasePath, rdb, cfg)

	// Every /api route must say how it is protected (plan 10, S1). Refusing to
	// start is deliberate: a route whose protection nobody declared is exactly
	// the shape of the bug this check exists to prevent, and a warning in a log
	// nobody reads would not have caught the handlers that shipped unguarded.
	if err := checkRoutePermissions(g); err != nil {
		lo.Fatal("route permission self-check failed", "error", err)
	}
	lo.Info("route permission self-check passed", "routes", len(routePermissions))

	// Create server with CORS wrapper
	server := &fasthttp.Server{
		// RecoverPanics is outermost so a panic anywhere — a route, a Before
		// hook, the CORS wrapper — answers 500 instead of killing the process.
		Handler:            middleware.RecoverPanics(lo, corsWrapper(g.Handler(), allowedOrigins)),
		ReadTimeout:        time.Duration(cfg.Server.ReadTimeout) * time.Second,
		WriteTimeout:       time.Duration(cfg.Server.WriteTimeout) * time.Second,
		MaxRequestBodySize: 15 * 1024 * 1024,
		Name:               "WACRM",
	}

	// Start server in goroutine
	addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
	go func() {
		lo.Info("Server listening", "address", addr)
		if err := server.ListenAndServe(addr); err != nil {
			lo.Fatal("Server failed", "error", err)
		}
	}()

	// The SLA processor is a scheduler job now (plan 03), so it runs under the
	// leader lock instead of once per replica.

	// Start periodic jobs behind a cluster-wide leader lock (plan 00, F4), so
	// adding a replica does not run every job several times over.
	sched := scheduler.New(rdb, lo)
	app.RegisterJobs(sched)
	schedCtx, schedCancel := context.WithCancel(context.Background())
	sched.Start(schedCtx)

	// Start the CRM event outbox relay and the fan-out subscriber that
	// delivers relayed events to this replica's WebSocket clients. The relay
	// claims rows with FOR UPDATE SKIP LOCKED, so running it on every replica
	// is safe.
	relayCtx, relayCancel := context.WithCancel(context.Background())
	if err := app.StartCRMEventSubscriber(relayCtx); err != nil {
		lo.Error("Failed to start CRM event subscriber", "error", err)
	}
	go app.NewEventRelay().Run(relayCtx)
	lo.Info("CRM event relay started")

	// Start the automation engine's stream consumer (plan 08). Every replica
	// joins the same consumer group, so each event is acted on once however
	// many servers are running.
	automationConsumer := &automation.Consumer{
		Redis:  rdb,
		Engine: app.AutomationEngine(),
		Log:    lo,
		// The name identifies this replica inside the group; two replicas
		// sharing one would steal each other's pending entries.
		Name: consumerName(),
	}
	go func() {
		if err := automationConsumer.Run(relayCtx); err != nil {
			lo.Error("Automation consumer stopped", "error", err)
		}
	}()
	lo.Info("Automation engine started")

	// Start embedded workers
	var workers []*worker.Worker
	var workerCancel context.CancelFunc
	if *numWorkers > 0 {
		var workerCtx context.Context
		workerCtx, workerCancel = context.WithCancel(context.Background())

		for i := 0; i < *numWorkers; i++ {
			w, err := worker.New(cfg, db, rdb, lo)
			if err != nil {
				lo.Fatal("Failed to create worker", "error", err, "worker_num", i+1)
			}
			workers = append(workers, w)

			workerNum := i + 1
			go func() {
				lo.Info("Worker started", "worker_num", workerNum)
				if err := w.Run(workerCtx); err != nil && err != context.Canceled {
					lo.Error("Worker error", "error", err, "worker_num", workerNum)
				}
			}()
		}
		lo.Info("Embedded workers started", "count", *numWorkers)
	} else {
		lo.Info("Embedded workers disabled, run workers separately")
	}

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	lo.Info("Shutting down...")

	// Stop the CRM event relay. Events still unpublished stay in the outbox
	// and are picked up by whichever relay runs next.
	lo.Info("Stopping CRM event relay...")
	relayCancel()
	lo.Info("CRM event relay stopped")

	// Stop periodic jobs. Each job is idempotent and safe to skip a tick, so
	// stopping mid-schedule loses nothing.
	lo.Info("Stopping scheduler...")
	schedCancel()
	lo.Info("Scheduler stopped")

	// Stop workers first
	if workerCancel != nil {
		lo.Info("Stopping workers...", "count", len(workers))
		workerCancel()
		for _, w := range workers {
			_ = w.Close()
		}
		lo.Info("Workers stopped")
	}

	// Then stop server
	lo.Info("Stopping server...")
	if err := server.Shutdown(); err != nil {
		lo.Error("Server shutdown error", "error", err)
	}
	lo.Info("Server stopped")
}

// ============================================================================
// WORKER COMMAND
// ============================================================================

func runWorker(args []string) {
	workerFlags := flag.NewFlagSet("worker", flag.ExitOnError)
	configPath := workerFlags.String("config", "config.toml", "Path to config file")
	workerCount := workerFlags.Int("workers", 1, "Number of workers to run")
	_ = workerFlags.Parse(args)

	// Initialize logger
	lo := logf.New(logf.Opts{
		EnableColor:     true,
		Level:           logf.DebugLevel,
		EnableCaller:    true,
		TimestampFormat: "2006-01-02 15:04:05",
		DefaultFields:   []any{"app", "wacrm-worker"},
	})

	lo.Info("Starting WA CRM worker...", "version", Version)

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		lo.Fatal("Failed to load config", "error", err)
	}

	// Set log level based on environment
	if cfg.App.Environment == "production" {
		lo = logf.New(logf.Opts{
			Level:           logf.InfoLevel,
			TimestampFormat: "2006-01-02 15:04:05",
			DefaultFields:   []any{"app", "wacrm-worker"},
		})
	}

	// Connect to PostgreSQL
	db, err := database.NewPostgres(&cfg.Database, cfg.App.Debug)
	if err != nil {
		lo.Fatal("Failed to connect to database", "error", err)
	}
	lo.Info("Connected to PostgreSQL")

	// Connect to Redis
	rdb, err := database.NewRedis(&cfg.Redis)
	if err != nil {
		lo.Fatal("Failed to connect to Redis", "error", err)
	}
	lo.Info("Connected to Redis")

	// Setup context with cancellation
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle shutdown signals
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	// Create and run workers
	workers := make([]*worker.Worker, *workerCount)
	errCh := make(chan error, *workerCount)

	for i := 0; i < *workerCount; i++ {
		w, err := worker.New(cfg, db, rdb, lo)
		if err != nil {
			lo.Fatal("Failed to create worker", "error", err, "worker_num", i+1)
		}
		workers[i] = w

		go func(workerNum int) {
			lo.Info("Worker started", "worker_num", workerNum)
			errCh <- w.Run(ctx)
		}(i + 1)
	}

	lo.Info("Workers started", "count", *workerCount)

	// Wait for shutdown signal or error
	select {
	case sig := <-quit:
		lo.Info("Received shutdown signal", "signal", sig)
		cancel()
	case err := <-errCh:
		if err != nil && err != context.Canceled {
			lo.Error("Worker error", "error", err)
			cancel()
		}
	}

	// Cleanup
	lo.Info("Shutting down workers...")
	for _, w := range workers {
		if w != nil {
			if err := w.Close(); err != nil {
				lo.Error("Error closing worker", "error", err)
			}
		}
	}
	lo.Info("Workers stopped")
}

// ============================================================================
// ROUTES
// ============================================================================

func setupRoutes(g *fastglue.Fastglue, app *handlers.App, lo logf.Logger, basePath string, rdb *redis.Client, cfg *config.Config) {
	// Health check
	g.GET("/health", app.HealthCheck)
	g.GET("/ready", app.ReadyCheck)

	g.GET("/api/embedded-signup/config", app.GetEmbeddedSignupConfig)

	// Auth routes (public, optionally rate-limited)
	if cfg.RateLimit.Enabled {
		window := time.Duration(cfg.RateLimit.WindowSeconds) * time.Second
		lo.Info("Rate limiting enabled on auth endpoints",
			"login_max", cfg.RateLimit.LoginMaxAttempts,
			"register_max", cfg.RateLimit.RegisterMaxAttempts,
			"refresh_max", cfg.RateLimit.RefreshMaxAttempts,
			"sso_max", cfg.RateLimit.SSOMaxAttempts,
			"window_seconds", cfg.RateLimit.WindowSeconds)

		g.POST("/api/auth/login", withRateLimit(app.Login, middleware.RateLimitOpts{
			Redis: rdb, Log: lo, Max: cfg.RateLimit.LoginMaxAttempts, Window: window, KeyPrefix: "login", TrustProxy: cfg.RateLimit.TrustProxy, TrustedProxyHops: cfg.RateLimit.TrustedProxyHops,
		}))
		g.POST("/api/auth/register", withRateLimit(app.Register, middleware.RateLimitOpts{
			Redis: rdb, Log: lo, Max: cfg.RateLimit.RegisterMaxAttempts, Window: window, KeyPrefix: "register", TrustProxy: cfg.RateLimit.TrustProxy, TrustedProxyHops: cfg.RateLimit.TrustedProxyHops,
		}))
		g.GET("/api/auth/invites/{token}", withRateLimit(app.GetInvitePreview, middleware.RateLimitOpts{
			Redis: rdb, Log: lo, Max: cfg.RateLimit.RegisterMaxAttempts, Window: window, KeyPrefix: "invite_preview", TrustProxy: cfg.RateLimit.TrustProxy, TrustedProxyHops: cfg.RateLimit.TrustedProxyHops,
		}))
		g.POST("/api/auth/refresh", withRateLimit(app.RefreshToken, middleware.RateLimitOpts{
			Redis: rdb, Log: lo, Max: cfg.RateLimit.RefreshMaxAttempts, Window: window, KeyPrefix: "refresh", TrustProxy: cfg.RateLimit.TrustProxy, TrustedProxyHops: cfg.RateLimit.TrustedProxyHops,
		}))
	} else {
		g.POST("/api/auth/login", app.Login)
		g.POST("/api/auth/register", app.Register)
		g.POST("/api/auth/refresh", app.RefreshToken)
		g.GET("/api/auth/invites/{token}", app.GetInvitePreview)
	}
	// One-time account links (SEC-10). These two are rate limited even when
	// rate_limit.enabled is off: each request guesses at a secret token.
	{
		linkMax := cfg.RateLimit.LoginMaxAttempts
		if linkMax <= 0 {
			linkMax = 10
		}
		linkWindow := time.Duration(cfg.RateLimit.WindowSeconds) * time.Second
		if linkWindow <= 0 {
			linkWindow = time.Minute
		}
		g.POST("/api/auth/password-reset", withRateLimit(app.ResetPassword, middleware.RateLimitOpts{
			Redis: rdb, Log: lo, Max: linkMax, Window: linkWindow, KeyPrefix: "password_reset", TrustProxy: cfg.RateLimit.TrustProxy, TrustedProxyHops: cfg.RateLimit.TrustedProxyHops,
		}))
		g.POST("/api/auth/confirm-email", withRateLimit(app.ConfirmEmailChange, middleware.RateLimitOpts{
			Redis: rdb, Log: lo, Max: linkMax, Window: linkWindow, KeyPrefix: "confirm_email", TrustProxy: cfg.RateLimit.TrustProxy, TrustedProxyHops: cfg.RateLimit.TrustedProxyHops,
		}))
	}
	g.POST("/api/auth/logout", app.Logout)
	g.POST("/api/auth/switch-org", app.SwitchOrg)
	g.GET("/api/auth/ws-token", app.GetWSToken)

	// SSO routes (public, optionally rate-limited)
	g.GET("/api/auth/sso/providers", app.GetPublicSSOProviders)
	if cfg.RateLimit.Enabled {
		window := time.Duration(cfg.RateLimit.WindowSeconds) * time.Second
		g.GET("/api/auth/sso/{provider}/init", withRateLimit(app.InitSSO, middleware.RateLimitOpts{
			Redis: rdb, Log: lo, Max: cfg.RateLimit.SSOMaxAttempts, Window: window, KeyPrefix: "sso_init", TrustProxy: cfg.RateLimit.TrustProxy, TrustedProxyHops: cfg.RateLimit.TrustedProxyHops,
		}))
		g.GET("/api/auth/sso/{provider}/callback", withRateLimit(app.CallbackSSO, middleware.RateLimitOpts{
			Redis: rdb, Log: lo, Max: cfg.RateLimit.SSOMaxAttempts, Window: window, KeyPrefix: "sso_callback", TrustProxy: cfg.RateLimit.TrustProxy, TrustedProxyHops: cfg.RateLimit.TrustedProxyHops,
		}))
	} else {
		g.GET("/api/auth/sso/{provider}/init", app.InitSSO)
		g.GET("/api/auth/sso/{provider}/callback", app.CallbackSSO)
	}

	// Webhook routes (public - for Meta)
	g.GET("/api/webhook", app.WebhookVerify)
	g.POST("/api/webhook", app.WebhookHandler)

	// WebSocket route (auth via message-based flow after upgrade)
	g.GET("/ws", app.WebSocketHandler)

	// Authentication. Which routes skip it comes from the route permission
	// table (route_permissions.go), so the table and the middleware cannot
	// drift apart (SEC-32). Everything else under /api needs a valid access
	// token or API key, re-checked against the user's current status.
	auth := middleware.AuthWithOptions(middleware.AuthOptions{
		Secret:  app.Config.JWT.Secret,
		DB:      app.DB,
		Session: app.CheckSession,
	})
	g.Before(func(r *fastglue.Request) *fastglue.Request {
		method := string(r.RequestCtx.Method())
		// Skip auth for OPTIONS preflight requests (handled by CORS middleware)
		if method == "OPTIONS" {
			return r
		}
		path := string(r.RequestCtx.Path())
		if !strings.HasPrefix(path, "/api") || isPublicRoute(method, path) {
			return r
		}
		return auth(r)
	})

	// Global rate limit on all /api/ routes, keyed by user ID (or IP if unauthenticated).
	// Runs after auth so the user identity is available.
	if cfg.RateLimit.Enabled {
		apiMax := cfg.RateLimit.APIMaxRequests
		if apiMax == 0 {
			apiMax = 200
		}
		apiWindow := cfg.RateLimit.APIWindowSeconds
		if apiWindow == 0 {
			apiWindow = 60
		}
		apiRL := middleware.UserAwareRateLimit(middleware.RateLimitOpts{
			Redis:            rdb,
			Log:              lo,
			Max:              apiMax,
			Window:           time.Duration(apiWindow) * time.Second,
			KeyPrefix:        "api_global",
			TrustProxy:       cfg.RateLimit.TrustProxy,
			TrustedProxyHops: cfg.RateLimit.TrustedProxyHops,
		})
		g.Before(func(r *fastglue.Request) *fastglue.Request {
			path := string(r.RequestCtx.Path())
			if len(path) > 4 && path[:4] == "/api" {
				return apiRL(r)
			}
			return r
		})
	}

	// Role-based access control middleware
	g.Before(func(r *fastglue.Request) *fastglue.Request {
		method := string(r.RequestCtx.Method())

		// Skip OPTIONS preflight requests
		if method == "OPTIONS" {
			return r
		}

		// Route-level permission checks are now handled at the handler level
		// using the granular permission system (HasPermission checks)
		return r
	})

	// Module gating (plan 07). Not every organization sells, and one that has
	// switched the pipeline module off should find its endpoints absent, not
	// merely missing from the menu — a hidden nav item is a suggestion.
	g.Before(func(r *fastglue.Request) *fastglue.Request {
		if string(r.RequestCtx.Method()) == "OPTIONS" {
			return r
		}
		path := string(r.RequestCtx.Path())
		if !handlers.IsPipelinePath(path) {
			return r
		}
		orgID, ok := r.RequestCtx.UserValue("organization_id").(uuid.UUID)
		if !ok || app.PipelinesEnabled(orgID) {
			return r
		}
		_ = r.SendErrorEnvelope(fasthttp.StatusNotFound,
			"The pipeline module is not enabled for this organization", nil, "")
		return nil
	})

	// Contact timeline (plan 02)
	g.GET("/api/contacts/{id}/timeline", app.GetContactTimeline)
	g.GET("/api/contacts/{id}/conversations", app.ListContactConversations)

	// Tasks (plan 04)
	g.GET("/api/tasks", app.ListTasks)
	g.POST("/api/tasks", app.CreateTask)
	g.POST("/api/tasks/bulk", app.BulkTasks)
	g.GET("/api/tasks/{id}", app.GetTask)
	g.DELETE("/api/tasks/{id}", app.DeleteTask)
	g.GET("/api/task-types", app.ListTaskTypes)
	g.POST("/api/task-types", app.CreateTaskType)
	g.PUT("/api/task-types/reorder", app.ReorderTaskTypes)
	g.PUT("/api/task-types/{id}", app.UpdateTaskType)
	g.DELETE("/api/task-types/{id}", app.DeleteTaskType)
	g.POST("/api/tasks/{id}/complete", app.CompleteTask)
	g.PUT("/api/tasks/{id}", app.UpdateTask)
	g.POST("/api/tasks/{id}/cancel", app.CancelTask)
	g.POST("/api/tasks/{id}/reopen", app.ReopenTask)
	g.POST("/api/tasks/{id}/reassign", app.ReassignTask)

	// Pipelines and deals (plan 07)
	g.GET("/api/pipelines", app.ListPipelines)
	g.POST("/api/pipelines", app.CreatePipeline)
	g.GET("/api/pipelines/{id}", app.GetPipeline)
	g.PUT("/api/pipelines/{id}", app.UpdatePipeline)
	g.DELETE("/api/pipelines/{id}", app.DeletePipeline)
	g.GET("/api/pipelines/{id}/board", app.Board)
	g.GET("/api/pipelines/{id}/stages/{stageId}/deals", app.StageDeals)
	g.POST("/api/pipelines/{id}/stages", app.CreateStage)
	g.PUT("/api/pipelines/{id}/stages/reorder", app.ReorderStages)
	g.PUT("/api/pipeline-stages/{id}", app.UpdateStage)
	g.DELETE("/api/pipeline-stages/{id}", app.DeleteStage)
	g.GET("/api/deals", app.ListDeals)
	g.POST("/api/deals", app.CreateDeal)
	g.GET("/api/deals/{id}", app.GetDeal)
	g.PUT("/api/deals/{id}", app.UpdateDeal)
	g.DELETE("/api/deals/{id}", app.DeleteDeal)
	g.POST("/api/deals/{id}/move", app.MoveDeal)
	g.GET("/api/deals/{id}/history", app.DealHistory)
	g.GET("/api/contacts/{id}/deals", app.ContactDeals)

	// Duplicate detection and merge (plan 06)
	g.GET("/api/contacts/duplicates", app.ListDuplicates)
	g.POST("/api/contacts/duplicates/scan", app.ScanDuplicates)
	g.POST("/api/contacts/duplicates/{id}/dismiss", app.DismissDuplicate)
	g.POST("/api/contacts/merge", app.MergeContacts)
	g.GET("/api/contacts/{id}/merges", app.ContactMergeHistory)

	// Segments (plan 05)
	g.GET("/api/segments", app.ListSegments)
	g.POST("/api/segments", app.CreateSegment)
	g.POST("/api/segments/preview-count", app.PreviewSegmentCount)
	g.GET("/api/segments/{id}", app.GetSegment)
	g.PUT("/api/segments/{id}", app.UpdateSegment)
	g.DELETE("/api/segments/{id}", app.DeleteSegment)
	g.POST("/api/segments/{id}/count", app.CountSegment)
	g.POST("/api/segments/{id}/contacts", app.SegmentContacts)
	g.POST("/api/segments/{id}/export", app.ExportSegment)

	// CRM reports (plan 09)
	g.GET("/api/reports/contacts-by-source", app.ContactsBySourceReport)
	g.GET("/api/reports/lifecycle-funnel", app.LifecycleFunnelReport)
	g.GET("/api/reports/pipeline-funnel", app.PipelineFunnelReport)
	g.GET("/api/reports/campaign-replies", app.CampaignRepliesReport)
	g.GET("/api/reports/pipeline-forecast", app.PipelineForecastReport)
	g.GET("/api/reports/tasks-by-agent", app.TasksByAgentReport)
	g.GET("/api/reports/agent-performance", app.AgentPerformanceReport)
	g.GET("/api/reports/{key}/export.csv", app.ExportReport)

	// Automations (plan 08)
	g.GET("/api/automations", app.ListAutomations)
	g.POST("/api/automations", app.CreateAutomation)
	g.GET("/api/automations/catalog", app.AutomationCatalog)
	g.GET("/api/automations/{id}", app.GetAutomation)
	g.PUT("/api/automations/{id}", app.UpdateAutomation)
	g.DELETE("/api/automations/{id}", app.DeleteAutomation)
	g.POST("/api/automations/{id}/enable", app.EnableAutomation)
	g.POST("/api/automations/{id}/disable", app.DisableAutomation)
	g.POST("/api/automations/{id}/test", app.TestAutomation)
	g.GET("/api/automations/{id}/runs", app.AutomationRuns)
	g.GET("/api/contacts/{id}/automation-runs", app.ContactAutomationRuns)

	// Inbox and conversations (plan 03)
	g.GET("/api/inbox", app.ListInbox)
	g.GET("/api/inbox/counts", app.GetInboxCounts)
	g.GET("/api/contacts/{id}/conversation", app.GetConversation)
	g.POST("/api/conversations/resolve", app.ResolveConversation)
	g.POST("/api/conversations/snooze", app.SnoozeConversation)
	g.POST("/api/conversations/pending", app.MarkConversationPending)
	g.POST("/api/conversations/reopen", app.ReopenConversation)
	g.POST("/api/conversations/assign", app.AssignConversation)
	g.POST("/api/conversations/bulk", app.BulkConversations)
	g.GET("/api/conversations/{id}", app.GetConversationByID)

	// Contacts list v2 (plan 01 + plan 00 F6)
	g.POST("/api/contacts/search", app.SearchContacts)
	// One change applied to many contacts (plan 01).
	g.POST("/api/contacts/bulk", app.BulkUpdateContacts)
	g.GET("/api/contacts/filter-fields", app.GetContactFilterFields)

	// One variable catalog for every template picker (plan 10, S6).
	g.GET("/api/variables", app.GetVariableCatalog)

	// Contact fields (plan 01)
	g.GET("/api/contact-fields", app.ListContactFields)
	g.PUT("/api/contact-fields/reorder", app.ReorderContactFields)
	g.GET("/api/contact-fields/metadata-keys", app.ListContactMetadataKeys)
	g.POST("/api/contact-fields/promote-metadata", app.PromoteMetadata)
	g.POST("/api/contact-fields", app.CreateContactField)
	g.PUT("/api/contact-fields/{id}", app.UpdateContactField)
	g.DELETE("/api/contact-fields/{id}", app.DeleteContactField)

	// Notifications (self-service: a notification belongs to one user and
	// every query is scoped to the caller, so there is no permission resource)
	g.GET("/api/notifications", app.ListNotifications)
	g.GET("/api/notifications/unread-count", app.GetUnreadNotificationCount)
	g.POST("/api/notifications/{id}/read", app.MarkNotificationRead)
	g.POST("/api/notifications/read-all", app.MarkAllNotificationsRead)

	// Current User (all authenticated users)
	g.GET("/api/me", app.GetCurrentUser)
	g.PUT("/api/me/settings", app.UpdateCurrentUserSettings)
	g.PUT("/api/me/password", app.ChangePassword)
	g.PUT("/api/me/availability", app.UpdateAvailability)
	g.GET("/api/me/organizations", app.ListMyOrganizations)

	// User Management (admin only - enforced by middleware)
	g.GET("/api/users", app.ListUsers)
	g.GET("/api/invites", app.ListInvites)
	g.POST("/api/invites", app.CreateInvite)
	g.DELETE("/api/invites/{id}", app.RevokeInvite)
	g.POST("/api/users", app.CreateUser)
	g.GET("/api/users/{id}", app.GetUser)
	g.PUT("/api/users/{id}", app.UpdateUser)
	g.DELETE("/api/users/{id}", app.DeleteUser)
	g.POST("/api/users/{id}/password-reset-link", app.CreatePasswordResetLink)

	// Roles & Permissions (admin only - enforced by middleware)
	g.GET("/api/roles", app.ListRoles)
	g.POST("/api/roles", app.CreateRole)
	g.GET("/api/roles/{id}", app.GetRole)
	g.PUT("/api/roles/{id}", app.UpdateRole)
	g.DELETE("/api/roles/{id}", app.DeleteRole)
	g.GET("/api/permissions", app.ListPermissions)

	// API Keys (admin only - enforced by middleware)
	g.GET("/api/api-keys", app.ListAPIKeys)
	g.GET("/api/api-keys/{id}", app.GetAPIKey)
	g.POST("/api/api-keys", app.CreateAPIKey)
	g.PUT("/api/api-keys/{id}", app.UpdateAPIKey)
	g.DELETE("/api/api-keys/{id}", app.DeleteAPIKey)

	// Accounts
	g.GET("/api/accounts", app.ListAccounts)
	g.POST("/api/accounts", app.CreateAccount)
	g.POST("/api/accounts/exchange-token", app.ExchangeToken) // Embedded signup
	g.GET("/api/accounts/{id}", app.GetAccount)
	g.PUT("/api/accounts/{id}", app.UpdateAccount)
	g.DELETE("/api/accounts/{id}", app.DeleteAccount)
	g.POST("/api/accounts/{id}/register", app.RegisterPhoneNumber) // Embedded signup manual/2fa registration
	g.POST("/api/accounts/{id}/test", app.TestAccountConnection)
	g.POST("/api/accounts/{id}/subscribe", app.SubscribeApp)
	g.GET("/api/accounts/{id}/business_profile", app.GetBusinessProfile)
	g.PUT("/api/accounts/{id}/business_profile", app.UpdateBusinessProfile)
	g.POST("/api/accounts/{id}/business_profile/photo", app.UpdateProfilePicture)

	// Contacts
	g.GET("/api/contacts", app.ListContacts)
	g.POST("/api/contacts", app.CreateContact)
	g.GET("/api/contacts/{id}", app.GetContact)
	g.PUT("/api/contacts/{id}", app.UpdateContact)
	g.DELETE("/api/contacts/{id}", app.DeleteContact)
	g.PUT("/api/contacts/{id}/assign", app.AssignContact)
	g.PUT("/api/contacts/{id}/tags", app.UpdateContactTags)
	g.GET("/api/contacts/{id}/session-data", app.GetContactSessionData)

	// Generic Import/Export
	g.POST("/api/export", app.ExportData)
	g.POST("/api/import", app.ImportData)
	g.GET("/api/export/{table}/config", app.GetExportConfig)
	g.GET("/api/import/{table}/config", app.GetImportConfig)

	// Tags
	g.GET("/api/tags", app.ListTags)
	g.POST("/api/tags", app.CreateTag)
	g.PUT("/api/tags/{name}", app.UpdateTag)
	g.DELETE("/api/tags/{name}", app.DeleteTag)

	// Messages
	g.GET("/api/contacts/{id}/messages", app.GetMessages)
	g.POST("/api/contacts/{id}/messages", app.SendMessage)
	g.POST("/api/contacts/{id}/mark-read", app.MarkContactRead)
	g.POST("/api/contacts/{id}/messages/{message_id}/reaction", app.SendReaction)
	g.POST("/api/messages", app.SendMessage) // Legacy route
	g.POST("/api/messages/template", app.SendTemplateMessage)
	g.POST("/api/messages/media", app.SendMediaMessage)

	// Conversation Notes
	g.GET("/api/contacts/{id}/notes", app.ListConversationNotes)
	g.POST("/api/contacts/{id}/notes", app.CreateConversationNote)
	g.PUT("/api/contacts/{id}/notes/{note_id}", app.UpdateConversationNote)
	g.DELETE("/api/contacts/{id}/notes/{note_id}", app.DeleteConversationNote)

	// Media (serves media files for messages, auth-protected)
	g.GET("/api/media/{message_id}", app.ServeMedia)

	// Templates
	g.GET("/api/templates", app.ListTemplates)
	g.POST("/api/templates", app.CreateTemplate)
	g.GET("/api/templates/{id}", app.GetTemplate)
	g.PUT("/api/templates/{id}", app.UpdateTemplate)
	g.DELETE("/api/templates/{id}", app.DeleteTemplate)
	g.POST("/api/templates/sync", app.SyncTemplates)
	g.POST("/api/templates/{id}/publish", app.SubmitTemplate)
	g.POST("/api/templates/upload-media", app.UploadTemplateMedia)

	// WhatsApp Flows
	g.GET("/api/flows", app.ListFlows)
	g.POST("/api/flows", app.CreateFlow)
	g.GET("/api/flows/{id}", app.GetFlow)
	g.PUT("/api/flows/{id}", app.UpdateFlow)
	g.DELETE("/api/flows/{id}", app.DeleteFlow)
	g.POST("/api/flows/{id}/save-to-meta", app.SaveFlowToMeta)
	g.POST("/api/flows/{id}/publish", app.PublishFlow)
	g.POST("/api/flows/{id}/deprecate", app.DeprecateFlow)
	g.POST("/api/flows/{id}/duplicate", app.DuplicateFlow)
	g.POST("/api/flows/sync", app.SyncFlows)

	// Bulk Campaigns
	g.GET("/api/campaigns", app.ListCampaigns)
	g.POST("/api/campaigns", app.CreateCampaign)
	g.GET("/api/campaigns/{id}", app.GetCampaign)
	g.PUT("/api/campaigns/{id}", app.UpdateCampaign)
	g.DELETE("/api/campaigns/{id}", app.DeleteCampaign)
	g.POST("/api/campaigns/{id}/start", app.StartCampaign)
	g.POST("/api/campaigns/{id}/pause", app.PauseCampaign)
	g.POST("/api/campaigns/{id}/cancel", app.CancelCampaign)
	g.POST("/api/campaigns/{id}/retry-failed", app.RetryFailed)
	g.GET("/api/campaigns/{id}/progress", app.GetCampaign)
	g.POST("/api/campaigns/{id}/recipients/import", app.ImportRecipients)
	g.GET("/api/campaigns/{id}/recipients", app.GetCampaignRecipients)
	// Audience: point a campaign at a saved segment (plan 05).
	g.PUT("/api/campaigns/{id}/audience", app.SetCampaignAudience)
	g.POST("/api/campaigns/{id}/audience/preview", app.PreviewCampaignAudience)
	g.DELETE("/api/campaigns/{id}/recipients/{recipientId}", app.DeleteCampaignRecipient)
	g.POST("/api/campaigns/{id}/media", app.UploadCampaignMedia)
	g.GET("/api/campaigns/{id}/media", app.ServeCampaignMedia)

	// Chatbot Settings
	g.GET("/api/chatbot/settings", app.GetChatbotSettings)
	g.PUT("/api/chatbot/settings", app.UpdateChatbotSettings)

	// Keyword Rules
	g.GET("/api/chatbot/keywords", app.ListKeywordRules)
	g.POST("/api/chatbot/keywords", app.CreateKeywordRule)
	g.GET("/api/chatbot/keywords/{id}", app.GetKeywordRule)
	g.PUT("/api/chatbot/keywords/{id}", app.UpdateKeywordRule)
	g.DELETE("/api/chatbot/keywords/{id}", app.DeleteKeywordRule)

	// Chatbot Flows
	g.GET("/api/chatbot/flows", app.ListChatbotFlows)
	g.POST("/api/chatbot/flows", app.CreateChatbotFlow)
	g.GET("/api/chatbot/flows/{id}", app.GetChatbotFlow)
	g.PUT("/api/chatbot/flows/{id}", app.UpdateChatbotFlow)
	g.DELETE("/api/chatbot/flows/{id}", app.DeleteChatbotFlow)
	g.POST("/api/chatbot/flows/preview/evaluate", app.PreviewFlowEvaluate)

	// AI Contexts
	g.GET("/api/chatbot/ai-contexts", app.ListAIContexts)
	g.POST("/api/chatbot/ai-contexts", app.CreateAIContext)
	g.GET("/api/chatbot/ai-contexts/{id}", app.GetAIContext)
	g.PUT("/api/chatbot/ai-contexts/{id}", app.UpdateAIContext)
	g.DELETE("/api/chatbot/ai-contexts/{id}", app.DeleteAIContext)

	// Agent Transfers
	g.GET("/api/chatbot/transfers", app.ListAgentTransfers)
	g.POST("/api/chatbot/transfers", app.CreateAgentTransfer)
	g.POST("/api/chatbot/transfers/pick", app.PickNextTransfer)
	g.PUT("/api/chatbot/transfers/{id}/resume", app.ResumeFromTransfer)
	g.PUT("/api/chatbot/transfers/{id}/assign", app.AssignAgentTransfer)

	// Teams (admin/manager - access control in handler)
	g.GET("/api/teams", app.ListTeams)
	g.POST("/api/teams", app.CreateTeam)
	g.GET("/api/teams/{id}", app.GetTeam)
	g.PUT("/api/teams/{id}", app.UpdateTeam)
	g.DELETE("/api/teams/{id}", app.DeleteTeam)
	g.GET("/api/teams/{id}/members", app.ListTeamMembers)
	g.POST("/api/teams/{id}/members", app.AddTeamMember)
	g.DELETE("/api/teams/{id}/members/{member_user_id}", app.RemoveTeamMember)

	// Audit Logs
	g.GET("/api/audit-logs", app.ListAuditLogs)
	g.GET("/api/audit-logs/catalog", app.GetAuditCatalog)
	g.GET("/api/audit-logs/{id}", app.GetAuditLog)

	// Canned Responses
	g.GET("/api/canned-responses", app.ListCannedResponses)
	g.POST("/api/canned-responses", app.CreateCannedResponse)
	g.GET("/api/canned-responses/{id}", app.GetCannedResponse)
	g.PUT("/api/canned-responses/{id}", app.UpdateCannedResponse)
	g.DELETE("/api/canned-responses/{id}", app.DeleteCannedResponse)
	g.POST("/api/canned-responses/{id}/use", app.IncrementCannedResponseUsage)
	// Server-side rendering, so every screen resolves the same names (S6).
	g.POST("/api/canned-responses/{id}/resolve", app.ResolveCannedResponse)

	// Sessions (admin/debug)
	g.GET("/api/chatbot/sessions", app.ListChatbotSessions)
	g.GET("/api/chatbot/sessions/{id}", app.GetChatbotSession)

	// Analytics
	g.GET("/api/analytics/dashboard", app.GetDashboardStats)
	g.GET("/api/analytics/agents", app.GetAgentAnalytics)
	g.GET("/api/analytics/agents/{id}", app.GetAgentDetails)
	g.GET("/api/analytics/agents/comparison", app.GetAgentComparison)

	// Meta WhatsApp Analytics
	g.GET("/api/analytics/meta", app.GetMetaAnalytics)
	g.GET("/api/analytics/meta/accounts", app.ListMetaAccountsForAnalytics)
	g.POST("/api/analytics/meta/refresh", app.RefreshMetaAnalyticsCache)

	// Widgets (customizable analytics)
	g.GET("/api/widgets", app.ListWidgets)
	g.POST("/api/widgets", app.CreateWidget)
	g.GET("/api/widgets/data-sources", app.GetWidgetDataSources)
	g.GET("/api/widgets/catalog", app.GetWidgetCatalog)
	g.POST("/api/widgets/preview", app.PreviewWidget)
	g.GET("/api/widgets/data", app.GetAllWidgetsData)
	g.GET("/api/widgets/{id}", app.GetWidget)
	g.PUT("/api/widgets/{id}", app.UpdateWidget)
	g.DELETE("/api/widgets/{id}", app.DeleteWidget)
	g.GET("/api/widgets/{id}/data", app.GetWidgetData)
	g.POST("/api/widgets/layout", app.SaveWidgetLayout)

	// Organization Settings
	g.GET("/api/org/settings", app.GetOrganizationSettings)
	g.PUT("/api/org/settings", app.UpdateOrganizationSettings)
	g.POST("/api/org/audio", app.UploadOrgAudio)

	// Organizations
	g.GET("/api/organizations", app.ListOrganizations)
	g.POST("/api/organizations", app.CreateOrganization)
	g.GET("/api/organizations/current", app.GetCurrentOrganization)
	g.GET("/api/organizations/members", app.ListOrganizationMembers)
	g.POST("/api/organizations/members", app.AddOrganizationMember)
	g.PUT("/api/organizations/members/{member_id}", app.UpdateOrganizationMemberRole)
	g.DELETE("/api/organizations/members/{member_id}", app.RemoveOrganizationMember)

	// SSO Settings (admin only - enforced by middleware)
	g.GET("/api/settings/sso", app.GetSSOSettings)
	g.PUT("/api/settings/sso/{provider}", app.UpdateSSOProvider)
	g.DELETE("/api/settings/sso/{provider}", app.DeleteSSOProvider)

	// Webhooks
	g.GET("/api/webhooks", app.ListWebhooks)
	g.POST("/api/webhooks", app.CreateWebhook)
	g.GET("/api/webhooks/{id}", app.GetWebhook)
	g.PUT("/api/webhooks/{id}", app.UpdateWebhook)
	g.DELETE("/api/webhooks/{id}", app.DeleteWebhook)
	g.POST("/api/webhooks/{id}/test", app.TestWebhook)
	g.GET("/api/webhooks/{id}/deliveries", app.ListWebhookDeliveries)

	// Custom Actions
	g.GET("/api/custom-actions", app.ListCustomActions)
	g.POST("/api/custom-actions", app.CreateCustomAction)
	g.GET("/api/custom-actions/{id}", app.GetCustomAction)
	g.PUT("/api/custom-actions/{id}", app.UpdateCustomAction)
	g.DELETE("/api/custom-actions/{id}", app.DeleteCustomAction)
	g.POST("/api/custom-actions/{id}/execute", app.ExecuteCustomAction)
	g.GET("/api/custom-actions/redirect/{token}", app.CustomActionRedirect)

	// IVR Flows
	g.GET("/api/ivr-flows", app.ListIVRFlows)
	g.GET("/api/ivr-flows/{id}", app.GetIVRFlow)
	g.POST("/api/ivr-flows", app.CreateIVRFlow)
	g.PUT("/api/ivr-flows/{id}", app.UpdateIVRFlow)
	g.DELETE("/api/ivr-flows/{id}", app.DeleteIVRFlow)
	g.POST("/api/ivr-flows/audio", app.UploadIVRAudio)
	g.GET("/api/ivr-flows/audio/{filename}", app.ServeIVRAudio)

	// Call Logs
	g.GET("/api/call-logs", app.ListCallLogs)
	g.GET("/api/call-logs/{id}", app.GetCallLog)
	g.GET("/api/call-logs/{id}/recording", app.GetCallRecording)
	g.POST("/api/call-logs/{id}/outcome", app.RecordCallOutcome)

	// Call Transfers
	g.GET("/api/call-transfers", app.ListCallTransfers)
	g.GET("/api/call-transfers/{id}", app.GetCallTransfer)
	g.POST("/api/call-transfers/{id}/connect", app.ConnectCallTransfer)
	g.POST("/api/call-transfers/{id}/hangup", app.HangupCallTransfer)
	g.POST("/api/call-transfers/initiate", app.InitiateAgentTransfer)

	// Call Hold
	g.POST("/api/call-logs/{id}/hold", app.HoldCall)
	g.POST("/api/call-logs/{id}/resume", app.ResumeCall)

	// Outgoing Calls
	g.POST("/api/calls/outgoing", app.InitiateOutgoingCall)
	g.POST("/api/calls/outgoing/{id}/hangup", app.HangupOutgoingCall)
	g.POST("/api/calls/permission-request", app.SendCallPermissionRequest)
	g.GET("/api/calls/permission/{contactId}", app.GetCallPermission)
	g.GET("/api/calls/ice-servers", app.GetICEServers)

	// Catalogs
	g.GET("/api/catalogs", app.ListCatalogs)
	g.POST("/api/catalogs", app.CreateCatalog)
	g.GET("/api/catalogs/{id}", app.GetCatalog)
	g.DELETE("/api/catalogs/{id}", app.DeleteCatalog)
	g.POST("/api/catalogs/sync", app.SyncCatalogs)

	// Catalog Products
	g.GET("/api/catalogs/{id}/products", app.ListCatalogProducts)
	g.POST("/api/catalogs/{id}/products", app.CreateCatalogProduct)
	g.GET("/api/products/{id}", app.GetCatalogProduct)
	g.PUT("/api/products/{id}", app.UpdateCatalogProduct)
	g.DELETE("/api/products/{id}", app.DeleteCatalogProduct)

	// Serve embedded frontend (SPA)
	if frontend.IsEmbedded() {
		lo.Info("Serving embedded frontend", "base_path", basePath)
		frontendHandler := frontend.Handler(basePath)
		// Catch-all for frontend routes
		g.GET("/{path:*}", func(r *fastglue.Request) error {
			frontendHandler(r.RequestCtx)
			return nil
		})
		g.GET("/", func(r *fastglue.Request) error {
			frontendHandler(r.RequestCtx)
			return nil
		})
	} else {
		lo.Info("Frontend not embedded, API-only mode")
	}
}

// withRateLimit wraps a handler with the rate limit middleware.
func withRateLimit(handler fastglue.FastRequestHandler, opts middleware.RateLimitOpts) fastglue.FastRequestHandler {
	rl := middleware.RateLimit(opts)
	return func(r *fastglue.Request) error {
		if rl(r) == nil {
			return nil // Rate limited — response already sent.
		}
		return handler(r)
	}
}

// corsWrapper wraps a handler with CORS support at the fasthttp level.
// This ensures CORS headers are set even for auto-handled OPTIONS requests.
func corsWrapper(next fasthttp.RequestHandler, allowedOrigins map[string]bool) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		origin := string(ctx.Request.Header.Peek("Origin"))

		if origin != "" && middleware.IsOriginAllowed(origin, allowedOrigins) {
			ctx.Response.Header.Set("Access-Control-Allow-Origin", origin)
			ctx.Response.Header.Set("Access-Control-Allow-Credentials", "true")
		} else if len(allowedOrigins) == 0 && origin != "" {
			// Development: no whitelist configured
			ctx.Response.Header.Set("Access-Control-Allow-Origin", origin)
		}

		ctx.Response.Header.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS, PATCH")
		ctx.Response.Header.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key, X-Organization-ID, X-CSRF-Token")
		ctx.Response.Header.Set("Access-Control-Max-Age", "86400")

		// Handle preflight OPTIONS requests
		if string(ctx.Method()) == "OPTIONS" {
			ctx.SetStatusCode(fasthttp.StatusNoContent)
			return
		}

		next(ctx)
	}
}
