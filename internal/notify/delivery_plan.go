package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

// deliveryPlan governs both queued and explicit dispatch. Queued fan-out can
// write all plans in the same transaction as the event's dedupe record.
type deliveryPlan struct {
	channel   Channel
	event     Event
	created   time.Time
	due       time.Time
	immediate bool
	sendNow   bool
}

func planDelivery(c Channel, e Event, opts DeliverOptions, now time.Time) deliveryPlan {
	due := now
	if !opts.BypassDigest {
		due = now.Add(time.Duration(c.DigestMinutes) * time.Minute)
	}
	return deliveryPlan{
		channel: c, event: e, created: now, due: due,
		immediate: opts.BypassDigest,
		sendNow:   !opts.QueueOnly && !due.After(now),
	}
}

func (p deliveryPlan) enqueue(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}) error {
	raw, err := json.Marshal(p.event)
	if err != nil {
		return err
	}
	immediate := 0
	if p.immediate {
		immediate = 1
	}
	_, err = db.ExecContext(ctx, `INSERT INTO notify_queue(channel,event,created,due,immediate) VALUES(?,?,?,?,?)`,
		p.channel.ID, string(raw), p.created.Unix(), p.due.Unix(), immediate)
	return err
}

// Critical lifecycle events bypass digest delays. Crash delivery itself is handled
// by the independent monitor, without relying on this queue or database.
func emittedDeliveryOptions(e Event) DeliverOptions {
	return DeliverOptions{
		QueueOnly:    true,
		BypassDigest: strings.HasPrefix(e.Kind, "server.") || e.Kind == "test" || e.Kind == "newsletter.weekly",
	}
}
