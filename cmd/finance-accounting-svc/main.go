// finance-accounting-svc posts the accounting events published by POS (AMQP_URL) to the ledger.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"indyzai/finance/internal/accounting"
	"indyzai/finance/internal/ledger"
	"indyzai/finance/internal/platform/store"
)

func run() error {
	url := os.Getenv("AMQP_URL")
	if url == "" {
		return errors.New("AMQP_URL required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := store.Open(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	currency := os.Getenv("FINANCE_DEFAULT_CURRENCY")
	if currency == "" {
		currency = "INR"
	}
	if err := accounting.Run(ctx, &ledger.Ledger{Store: db, DefaultCurrency: currency}, url); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		slog.Error("finance-accounting-svc", "error", err)
		os.Exit(1)
	}
}
