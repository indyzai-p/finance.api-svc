// Package accounting consumes accounting events from the AMQP broker (LavinMQ/RabbitMQ) and posts
// them to the ledger.
package accounting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"indyzai/finance/internal/ledger"
)

// The broker topology. Exchange is shared with the publisher (pos.api-svc).
const (
	Exchange = "pos.accounting"
	Queue    = "finance-accounting-svc"
	// Failed keeps the messages the ledger refused, for someone to look at and publish again.
	Failed = Queue + ".failed"
)

// Handle posts one message: an accounting event, or a journal as {"storeId": tenant, "journal": {...}}.
func Handle(ctx context.Context, l *ledger.Ledger, value []byte) (string, error) {
	var message struct {
		ledger.Event
		StoreID string          `json:"storeId"`
		Journal *ledger.Journal `json:"journal"`
	}
	if err := json.Unmarshal(value, &message); err != nil {
		return "", ledger.Invalid("invalid accounting message")
	}
	if message.Type == "" && message.Journal != nil && message.StoreID != "" {
		if err := message.Journal.Validate(); err != nil {
			return "", err
		}
		org, err := l.Organization(ctx, message.StoreID, "", "")
		if err != nil {
			return "", err
		}
		_, err = l.Post(ctx, org, *message.Journal)
		return "journal", err
	}
	return l.Apply(ctx, message.Event)
}

const (
	minReconnectDelay = time.Second
	maxReconnectDelay = 30 * time.Second
	// A session that lasted this long resets the backoff.
	stableSession = time.Minute
	retryDelay    = 5 * time.Second
)

// Run consumes until ctx ends, reconnecting with exponential backoff. Unacknowledged deliveries are
// redelivered by the broker, so nothing is lost across reconnects.
func Run(ctx context.Context, l *ledger.Ledger, url string) error {
	if _, err := amqp.ParseURI(url); err != nil {
		return fmt.Errorf("invalid AMQP_URL: %w", err)
	}
	delay := minReconnectDelay
	for {
		started := time.Now()
		err := session(ctx, l, url)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(started) >= stableSession {
			delay = minReconnectDelay
		}
		slog.Warn("AMQP session ended", "error", err, "reconnect_in", delay)
		if !wait(ctx, delay) {
			return ctx.Err()
		}
		delay = min(delay*2, maxReconnectDelay)
	}
}

func session(ctx context.Context, l *ledger.Ledger, url string) error {
	conn, err := amqp.DialConfig(url, amqp.Config{Properties: amqp.Table{"connection_name": Queue}})
	if err != nil {
		return fmt.Errorf("connect AMQP: %w", err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	if err := declare(ch); err != nil {
		return err
	}
	// Confirms, so a refused message is safely in Failed before it is acknowledged.
	if err := ch.Confirm(false); err != nil {
		return err
	}
	// Prefetch 1 keeps events in publication order.
	if err := ch.Qos(1, 0, false); err != nil {
		return err
	}
	deliveries, err := ch.ConsumeWithContext(ctx, Queue, Queue, false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume %q: %w", Queue, err)
	}
	slog.Info("AMQP consumer started", "exchange", Exchange, "queue", Queue)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d, ok := <-deliveries:
			if !ok {
				return errors.New("AMQP delivery channel closed")
			}
			if err := process(ctx, l, ch, d); err != nil {
				return err
			}
		}
	}
}

func declare(ch *amqp.Channel) error {
	if err := ch.ExchangeDeclare(Exchange, amqp.ExchangeDirect, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare exchange %q: %w", Exchange, err)
	}
	for _, queue := range []string{Queue, Failed} {
		if _, err := ch.QueueDeclare(queue, true, false, false, false, nil); err != nil {
			return fmt.Errorf("declare queue %q: %w", queue, err)
		}
	}
	return ch.QueueBind(Queue, Exchange, Exchange, false, nil)
}

// process retries database and network failures until they pass. A message the ledger refuses (bad
// content, a closed period, a missing mapping) is moved to Failed, so it does not hold up the
// organizations behind it.
func process(ctx context.Context, l *ledger.Ledger, ch *amqp.Channel, d amqp.Delivery) error {
	for {
		outcome, err := Handle(ctx, l, d.Body)
		var refused ledger.Invalid
		switch {
		case err == nil:
		case errors.As(err, &refused):
			confirm, publishErr := ch.PublishWithDeferredConfirmWithContext(ctx, "", Failed, false, false, amqp.Publishing{
				ContentType: d.ContentType, DeliveryMode: amqp.Persistent, MessageId: d.MessageId, Timestamp: time.Now().UTC(),
				Headers: amqp.Table{"reason": refused.Error()}, Body: d.Body,
			})
			if publishErr != nil {
				return publishErr
			}
			acked, publishErr := confirm.WaitContext(ctx)
			if publishErr != nil || !acked {
				return fmt.Errorf("keep refused message: %w", errors.Join(publishErr, errors.New("broker did not confirm")))
			}
			slog.Error("AMQP event refused", "message", d.MessageId, "reason", refused, "kept_in", Failed)
			outcome = "rejected"
		default:
			if ctx.Err() == nil {
				slog.Error("AMQP event processing failed", "message", d.MessageId, "error", err)
			}
			if !wait(ctx, retryDelay) {
				return ctx.Err()
			}
			continue
		}
		if err := d.Ack(false); err != nil {
			return fmt.Errorf("ack AMQP message=%q: %w", d.MessageId, err)
		}
		slog.Info("AMQP event acknowledged", "message", d.MessageId, "redelivered", d.Redelivered, "outcome", outcome)
		return nil
	}
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
