package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	gqlhandler "github.com/99designs/gqlgen/graphql/handler"
	"github.com/acme/attendance-service/internal/authz"
	"github.com/acme/attendance-service/internal/config"
	gqlgraph "github.com/acme/attendance-service/internal/graphql"
	"github.com/acme/attendance-service/internal/handler"
	"github.com/acme/attendance-service/internal/health"
	appkafka "github.com/acme/attendance-service/internal/kafka"
	"github.com/acme/attendance-service/internal/middleware"
	"github.com/acme/attendance-service/internal/migrations"
	"github.com/acme/attendance-service/internal/qr"
	pgrepo "github.com/acme/attendance-service/internal/repository/postgres"
	"github.com/acme/attendance-service/internal/security"
	"github.com/acme/attendance-service/internal/service"
	"github.com/acme/attendance-service/internal/tracing"
	"github.com/acme/attendance-service/pkg/logger"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo-contrib/echoprometheus"
	"github.com/labstack/echo/v4"
	echomiddleware "github.com/labstack/echo/v4/middleware"
	accountsv1 "github.com/org/ticketing/libs/grpc-stubs/go/accounts/v1"
	ticketsv1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	"go.opentelemetry.io/contrib/instrumentation/github.com/labstack/echo/otelecho"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: invalid configuration: %v\n", err)
		os.Exit(1)
	}

	log, err := logger.New(cfg.LogLevel, "attendance-service")
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: failed to create logger: %v\n", err)
		os.Exit(1)
	}
	defer log.Sync() //nolint:errcheck

	log.Info("starting attendance-service",
		zap.String("env", cfg.Env),
		zap.Int("port", cfg.Port),
	)

	shutdownTracing := tracing.InitWithEndpoint(context.Background(), "attendance-service", cfg.OTELEndpoint, log)
	defer shutdownTracing(context.Background())

	if err := migrations.Run(cfg.DatabaseURL, log); err != nil {
		log.Fatal("database migration failed", zap.Error(err))
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		log.Fatal("invalid DATABASE_URL", zap.Error(err))
	}
	// Stated rather than inherited: pgx defaults to max(4, GOMAXPROCS), which
	// moves with the container's CPU limit, so the connection budget would
	// change whenever someone retuned resources. See DB_POOL_MAX in config.
	poolCfg.MaxConns = int32(cfg.DBPoolMax)
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		log.Fatal("failed to create postgres pool", zap.Error(err))
	}
	defer pool.Close()

	if err := pool.Ping(context.Background()); err != nil {
		log.Fatal("postgres ping failed", zap.Error(err))
	}
	log.Info("postgres connected")

	// Health checkers
	dbChecker := health.NewDBChecker(pool)
	kafkaSecurity := appkafka.SecurityConfig{
		SecurityProtocol: cfg.KafkaSecurityProtocol,
		SASLMechanism:    cfg.KafkaSASLMechanism,
		SASLUsername:     cfg.KafkaSASLUsername,
		SASLPassword:     cfg.KafkaSASLPassword,
		SSLCALocation:    cfg.KafkaSSLCALocation,
	}
	kafkaChecker := health.NewKafkaChecker(cfg.KafkaBrokers, kafkaSecurity)

	// Kafka producer
	producer, err := appkafka.NewProducer(cfg.KafkaBrokers, log, kafkaSecurity)
	if err != nil {
		log.Fatal("failed to create Kafka producer", zap.Error(err))
	}
	defer producer.Close()

	// Repositories
	credRepo := pgrepo.NewCredentialRepo(pool)
	policyRepo := pgrepo.NewPolicyRepo(pool)
	scanRepo := pgrepo.NewScanRepo(pool)

	// Internal gRPC client: ticket-service (WS3 organizer ownership checks).
	// Use a blocking dial so that a misconfigured or unreachable TICKET_SERVICE_URL
	// causes an immediate startup failure rather than silently bypassing authorization.
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	// grpc.DialContext+WithBlock are deprecated since gRPC-go v1.56 but grpc.NewClient
	// removed blocking-dial support entirely; blocking at startup is required to fail loud.
	ticketConn, err := grpc.DialContext( //nolint:staticcheck
		dialCtx,
		cfg.TicketServiceURL,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(), //nolint:staticcheck
	)
	dialCancel()
	if err != nil {
		log.Fatal("failed to connect to ticket-service", zap.String("url", cfg.TicketServiceURL), zap.Error(err))
	}
	defer ticketConn.Close() //nolint:errcheck
	ticketClient := ticketsv1.NewTicketServiceClient(ticketConn)
	ticketLookup := service.NewGRPCTicketOwnerLookup(ticketClient, 0)
	userLookup := service.NewHTTPUserIdentityLookup(cfg.AuthServiceURL, nil, 0)

	// Service
	svc := service.NewAttendanceServiceWithLookups(credRepo, policyRepo, scanRepo, ticketLookup, userLookup)

	// QR token generator
	qrGen := qr.NewGenerator(cfg.QRSigningKey)
	scanSvc := service.NewScanService(credRepo, scanRepo, qrGen, log)

	// Organizer and door-staff permission check. Without an address (allowed
	// unless AUTHZ_ENFORCED=on, which config rejects) the client has no
	// connection and logging mode records "unavailable" while the old owner
	// check decides.
	var accountsRPC accountsv1.AccountsServiceClient
	if cfg.AccountsGRPCAddr != "" && cfg.AuthzMode != authz.ModeOff {
		accountsConn, err := grpc.NewClient(
			cfg.AccountsGRPCAddr,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithKeepaliveParams(keepalive.ClientParameters{
				Time:                30 * time.Second,
				Timeout:             10 * time.Second,
				PermitWithoutStream: true,
			}),
		)
		if err != nil {
			log.Fatal("failed to dial user-service accounts", zap.Error(err), zap.String("addr", cfg.AccountsGRPCAddr))
		}
		defer accountsConn.Close() //nolint:errcheck
		accountsRPC = accountsv1.NewAccountsServiceClient(accountsConn)
	}
	orgAccess := service.NewOrganizerAccess(
		authz.New(cfg.AuthzMode, accountsRPC, log), cfg.AuthzMode,
		service.NewGRPCTicketOwnershipLookup(ticketClient, 0), qrGen,
		pgrepo.NewTxRunner(pool), security.NewCallerVerifier(cfg.UserIDSigningKey), log)
	log.Info("organizer authz configured", zap.String("mode", string(cfg.AuthzMode)), zap.Bool("accountsConnected", accountsRPC != nil))

	// IssuanceService: implements kafka.OrderEventHandler and issues admission
	// credentials for each completed order event (WS2).
	issuanceSvc := service.NewIssuanceService(credRepo, qrGen, cfg.QRTokenTTL, log)
	// WS2 keeps a single process-local outbox relay per deployment; row claiming
	// across multiple instances is intentionally out of scope for this pass.
	outboxRelay := service.NewOutboxRelay(pool, credRepo, producer, log)
	outboxCleanup := service.NewOutboxCleanup(credRepo, log)

	// Kafka consumer
	consumer, err := appkafka.NewOrderConsumer(
		cfg.KafkaBrokers, "attendance-service",
		issuanceSvc,
		func(ctx context.Context, orderID string) error {
			return credRepo.RefundOrder(ctx, orderID, service.PassesRevokedNotice)
		},
		producer, log, kafkaSecurity,
	)
	if err != nil {
		log.Fatal("failed to create Kafka order consumer", zap.Error(err))
	}
	consumerCtx, consumerCancel := context.WithCancel(context.Background())
	defer consumerCancel()
	go consumer.Start(consumerCtx)
	go outboxRelay.Run(consumerCtx, 2*time.Second, 100)
	go outboxCleanup.Run(consumerCtx, service.OutboxCleanupInterval, service.OutboxRetention)

	// Echo setup
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true

	e.Use(otelecho.Middleware("attendance-service"))
	e.Use(echomiddleware.RequestID())
	e.Use(middleware.RequestLogger(log))
	e.Use(echomiddleware.Recover())

	// Handlers
	healthHandler := handler.NewHealthHandler(dbChecker, kafkaChecker, log)
	attendanceHandler := handler.NewAttendanceHandler(svc, log).WithAccess(orgAccess)
	scanHandler := handler.NewScanHandler(scanSvc, svc, log).WithAccess(orgAccess)

	// Health routes (no auth)
	e.GET("/healthz/live", healthHandler.Live)
	e.GET("/healthz/ready", healthHandler.Ready)

	// Prometheus metrics
	e.GET("/metrics", echoprometheus.NewHandler())
	e.Use(echoprometheus.NewMiddleware("http"))

	// GraphQL (no auth at transport; auth via context in resolvers)
	gqlResolver := &gqlgraph.Resolver{Svc: svc, ScanSvc: scanSvc, Access: orgAccess}
	gqlServer := gqlhandler.NewDefaultServer(gqlgraph.NewExecutableSchema(gqlgraph.Config{
		Resolvers: gqlResolver,
	}))
	sigValidator := security.NewUserIDSignatureValidator(cfg.UserIDSigningKey)
	gqlHandler := gqlgraph.WrapWithUserIDSignatureValidation(gqlServer, sigValidator)
	e.POST("/graphql", func(c echo.Context) error {
		ctx := gqlgraph.WithHTTPRequest(c.Request().Context(), c.Request())
		gqlHandler.ServeHTTP(c.Response(), c.Request().WithContext(ctx))
		return nil
	})
	e.GET("/graphql", func(c echo.Context) error {
		ctx := gqlgraph.WithHTTPRequest(c.Request().Context(), c.Request())
		gqlHandler.ServeHTTP(c.Response(), c.Request().WithContext(ctx))
		return nil
	})

	// Buyer REST routes
	buyer := e.Group("/api/attendance", middleware.KongAuth(true))
	buyer.GET("/tickets/:ticketId", attendanceHandler.GetTicket)

	// Organizer REST routes
	organizer := e.Group("/api/attendance", middleware.KongAuth(true))
	organizer.GET("/events/:eventId/settings", attendanceHandler.GetEventSettings)
	organizer.PATCH("/events/:eventId/settings", attendanceHandler.PatchEventSettings)
	organizer.GET("/events/:eventId/summary", attendanceHandler.GetEventSummary)
	organizer.GET("/events/:eventId/checkins", attendanceHandler.GetEventCheckIns)

	// Scanner REST routes (authenticated scanner identity via Kong headers)
	scanner := e.Group("/api/attendance/scan", middleware.KongAuth(true))
	scanner.POST("/validate", scanHandler.ValidateToken)
	scanner.POST("/check-in", scanHandler.CheckIn)
	scanner.POST("/check-in-user", scanHandler.CheckInByBuyer)

	// Asked by payment-service before it takes a buyer's refund request.
	passUsageHandler := handler.NewPassUsageHandler(credRepo, sigValidator, log)
	e.GET(handler.PassUsagePath, passUsageHandler.Get)

	// Graceful shutdown
	serverAddr := fmt.Sprintf(":%d", cfg.Port)
	server := &http.Server{
		Addr:         serverAddr,
		Handler:      e,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		log.Info("HTTP server listening", zap.String("addr", serverAddr))
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal("HTTP server error", zap.Error(err))
		}
	}()

	<-quit
	log.Info("shutdown signal received")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		log.Error("HTTP server shutdown error", zap.Error(err))
	}
	log.Info("attendance-service stopped")
}
