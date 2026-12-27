// finance-api-svc serves the finance REST API. Data lives behind indyzai.db-svc (MySQL by default);
// callers are authenticated by the auth service. `finance-api-svc healthcheck` probes the local server.
package main

import (
	"context"
	"errors"
	"fmt"
	"indyzai/finance/internal/platform/telemetry"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"indyzai/finance/internal/httpapi"
	"indyzai/finance/internal/ledger"
	"indyzai/finance/internal/platform/accesslog"
	"indyzai/finance/internal/platform/store"
	"indyzai/finance/internal/secure"
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func healthcheck(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	client := http.Client{Timeout: 5 * time.Second}
	res, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

func run() error {
	defer telemetry.Start("finance-api")()
	addr := env("HTTP_ADDR", ":8080")
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		return healthcheck(addr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := store.Open(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	keys, err := secure.New(os.Getenv("FINANCE_ENCRYPTION_KEYS"), os.Getenv("FINANCE_ENCRYPTION_ACTIVE_KEY_ID"), os.Getenv("FINANCE_INDEX_KEY"))
	if err != nil {
		return err
	}
	auth, err := httpapi.NewAuth(env("AUTH_GRPC_ADDR", "auth-api:30051"))
	if err != nil {
		return err
	}
	application := os.Getenv("FINANCE_AUTH_APPLICATION_ID")
	if application == "" {
		slog.Warn("FINANCE_AUTH_APPLICATION_ID is not set: organization books stay hidden; personal finance works")
	}
	var origins []string
	for _, o := range strings.Split(os.Getenv("CORS_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			origins = append(origins, o)
		}
	}
	gsp, err := ledger.NewGSP(os.Getenv("FINANCE_GSP_URL"), os.Getenv("FINANCE_GSP_TOKEN"))
	if err != nil {
		return err
	}
	api := &httpapi.Server{
		Auth:         auth,
		Entitlements: httpapi.NewEntitlements(env("AUTH_URL", "http://auth-api:3504"), application),
		Ledger:       &ledger.Ledger{Store: db, DefaultCurrency: env("FINANCE_DEFAULT_CURRENCY", "INR"), Keys: keys, GSP: gsp},
		Roles:        httpapi.Roles(os.Getenv("FINANCE_ROLES")),
		Origins:      origins,
		Ping:         db.Ready,
	}
	server := &http.Server{
		Addr: addr, Handler: accesslog.Handler(accesslog.New(telemetry.Tee(os.Stdout)), telemetry.HTTP(api.Handler(), accesslog.Route)),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		server.Shutdown(shutdown) //nolint:errcheck // exiting anyway
	}()
	slog.Info("finance-api-svc listening", "addr", addr, "dialect", db.Dialect)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		slog.Error("finance-api-svc", "error", err)
		os.Exit(1)
	}
}
