package sqlite

import (
	"context"

	"github.com/openvibely/openvibely/internal/channel"
)

// A retry is durable before the poller advances the checkpoint. A redelivery
// after a crash must not replace the original payload or resurrect accepted work.
func (s *ChannelStore) QueueTelegramRetry(ctx context.Context, e channel.Event, payload []byte, reason string) error {
	o := e.Origin
	if o.Provider != "telegram" || e.Lease == "" || len(payload) == 0 {
		return channel.ErrUnavailable
	}
	return withImmediateTx(ctx, s.db, func(q sqlExecutor) error {
		var current bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_runtime WHERE connection_id=? AND lease=? AND expires>unixepoch())`, o.ConnectionID, e.Lease).Scan(&current); err != nil {
			return err
		}
		if !current {
			return channel.ErrConflict
		}
		_, err := q.ExecContext(ctx, `INSERT INTO telegram_retries(connection_id,event_id,project_id,payload,reason)
 SELECT ?1,?2,?3,?4,?5 WHERE NOT EXISTS (SELECT 1 FROM channel_receipts WHERE connection_id=?1 AND kind='message' AND event_id=?2 AND project_id=?3)
 ON CONFLICT(connection_id,event_id,project_id) DO NOTHING`, o.ConnectionID, e.ID, o.Project, payload, reason)
		return err
	})
}

// The single leased poller owns retries. Wait for its checkpoint so a crash
// in the middle of a batch leaves ownership with normal Telegram redelivery.
func (s *ChannelStore) TelegramRetries(ctx context.Context, id, lease string) ([]channel.TelegramRetry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.event_id,t.project_id,t.payload,t.reason FROM telegram_retries t JOIN channel_runtime r USING(connection_id)
 WHERE t.connection_id=? AND r.lease=? AND r.lease<>'' AND r.expires>unixepoch()
 AND CAST(r.checkpoint AS INTEGER)>CAST(t.event_id AS INTEGER) AND t.due<=unixepoch()
 ORDER BY t.due,CAST(t.event_id AS INTEGER),t.project_id LIMIT 16`, id, lease)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []channel.TelegramRetry
	for rows.Next() {
		var item channel.TelegramRetry
		if err := rows.Scan(&item.EventID, &item.Project, &item.Payload, &item.Reason); err != nil {
			return nil, err
		}
		pending = append(pending, item)
	}
	return pending, rows.Err()
}

func (s *ChannelStore) FinishTelegramRetry(ctx context.Context, id, lease string, item channel.TelegramRetry, done bool) error {
	query := `UPDATE telegram_retries SET attempts=attempts+1,due=unixepoch()+30`
	if done {
		query = `DELETE FROM telegram_retries`
	}
	_, err := execBoundSQLite(ctx, s.db, query+` WHERE connection_id=?1 AND event_id=?2 AND project_id=?3 AND EXISTS (SELECT 1 FROM channel_runtime WHERE connection_id=?1 AND lease=?4 AND lease<>'' AND expires>unixepoch())`, id, item.EventID, item.Project, lease)
	return err
}
