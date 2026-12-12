package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zhaochy1990/stride/internal/api"
	"github.com/zhaochy1990/stride/internal/gateway"
	"github.com/zhaochy1990/stride/internal/health"
	"github.com/zhaochy1990/stride/internal/httplog"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/x/logger"
	"go.uber.org/zap"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	config := gateway.Config{
		CoachSource:        os.Getenv("STRIDE_GATEWAY_COACH_DATA_SOURCE"),
		CoachToken:         os.Getenv("STRIDE_GATEWAY_COACH_TOKEN"),
		SkillTrialCoachURL: os.Getenv("STRIDE_GATEWAY_SKILL_COACH_URL"),
		SkillTrialToken:    os.Getenv("STRIDE_GATEWAY_SKILL_TRIAL_TOKEN"),
	}
	if err := json.Unmarshal([]byte(os.Getenv("STRIDE_GATEWAY_SOURCE_POLICY")), &config.Sources); err != nil || len(config.Sources) == 0 {
		return fmt.Errorf("STRIDE_GATEWAY_SOURCE_POLICY must specify allowed Stride API origins and credential references")
	}
	if len(args) == 1 && args[0] == "check-upstreams" {
		checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := gateway.CheckUpstreams(checkCtx, config.Sources); err != nil {
			return err
		}
		fmt.Println("Stride API upstreams ready")
		return nil
	}
	if len(args) != 0 {
		return fmt.Errorf("usage: stride-gateway [check-upstreams]")
	}

	if config.CoachToken != "" {
		versions := os.Getenv("STRIDE_GATEWAY_COACH_VERSIONS")
		if versions == "" {
			versions = `{"get_activity_details":1,"set_activity_feel":1}`
		}
		if err := json.Unmarshal([]byte(versions), &config.CoachVersions); err != nil {
			return fmt.Errorf("STRIDE_GATEWAY_COACH_VERSIONS must specify allowed Coach tool versions")
		}
	}
	if grants := os.Getenv("STRIDE_GATEWAY_ADMIN_GRANTS"); grants != "" {
		if err := json.Unmarshal([]byte(grants), &config.AdminGrants); err != nil || config.AdminGrants == nil {
			return fmt.Errorf("STRIDE_GATEWAY_ADMIN_GRANTS must specify an administrator grant object")
		}
	}
	audience := os.Getenv("STRIDE_GATEWAY_AUTH_ADMIN_AUDIENCE")
	issuer := os.Getenv("STRIDE_GATEWAY_AUTH_ISSUER")
	if audience == "" || issuer == "" {
		return fmt.Errorf("Gateway requires the admin JWT audience and issuer")
	}
	verifier, err := api.NewJWTVerifier(os.Getenv("STRIDE_GATEWAY_AUTH_PUBLIC_KEY_PATH"), issuer, "", audience)
	if err != nil {
		return err
	}
	dsn := os.Getenv("STRIDE_GATEWAY_MYSQL_DSN")
	if dsn == "" {
		return fmt.Errorf("STRIDE_GATEWAY_MYSQL_DSN is required")
	}
	store, err := storage.Open(dsn)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.AutoMigrateGateway(ctx); err != nil {
		return err
	}
	service, err := gateway.New(store, config)
	if err != nil {
		return err
	}

	gin.SetMode(gin.ReleaseMode)
	auth := api.NewAuthenticator("", verifier)
	log := logger.MustGetLogger(&logger.LoggerConfig{Format: "json", ServiceName: "stride-gateway", Level: "info"})
	defer func() { _ = log.Sync() }()
	router := service.Router(auth.RequireAdmin(), api.AdminCallerID, health.Endpoint(map[string]health.Check{"mysql": store.Ping}), httplog.RouteMiddleware(log))
	addr := os.Getenv("STRIDE_GATEWAY_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	log.Info("starting stride-gateway", zap.String("version", os.Getenv("APP_VERSION")), zap.String("listen", addr))
	server := &http.Server{Addr: addr, Handler: router, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 80 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return server.Shutdown(drain)
	}
}
