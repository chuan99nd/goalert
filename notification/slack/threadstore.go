package slack

import (
	"context"
	"database/sql"
	"errors"

	"github.com/target/goalert/gadb"
)

// alertThread is the metadata persisted for the first Slack post of an alert.
type alertThread struct {
	AlertID   int
	ChannelID string
	ThreadTS  string
	TeamID    string
}

// recordAlertThread upserts the alert -> thread mapping. If a row already
// exists for the alert, no change is made (the first thread wins).
func (s *ChannelSender) recordAlertThread(ctx context.Context, t alertThread) error {
	if s.cfg.DB == nil || t.AlertID == 0 || t.ThreadTS == "" || t.ChannelID == "" {
		return nil
	}
	const q = `
		INSERT INTO alert_slack_threads (alert_id, channel_id, thread_ts, team_id)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (alert_id) DO NOTHING
	`
	_, err := s.cfg.DB.ExecContext(ctx, q, t.AlertID, t.ChannelID, t.ThreadTS, t.TeamID)
	return err
}

// lookupAlertThread returns the persisted thread for the alert. Returns nil if
// there is no DB or no row.
func (s *ChannelSender) lookupAlertThread(ctx context.Context, alertID int) (*alertThread, error) {
	if s.cfg.DB == nil || alertID == 0 {
		return nil, nil
	}
	const q = `SELECT channel_id, thread_ts, team_id FROM alert_slack_threads WHERE alert_id = $1`
	row := s.cfg.DB.QueryRowContext(ctx, q, alertID)
	t := &alertThread{AlertID: alertID}
	err := row.Scan(&t.ChannelID, &t.ThreadTS, &t.TeamID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// serviceNotifyChannelArg returns the slack channel ID configured as the
// service's notify destination, or "" if none is configured / not slack.
func (s *ChannelSender) serviceNotifyChannelArg(ctx context.Context, serviceID string) (string, error) {
	if s.cfg.DB == nil || serviceID == "" {
		return "", nil
	}
	const q = `
		SELECT nc.dest
		FROM services s
		JOIN notification_channels nc ON nc.id = s.notify_dest_channel_id
		WHERE s.id = $1
	`
	var dest gadb.NullDestV1
	err := s.cfg.DB.QueryRowContext(ctx, q, serviceID).Scan(&dest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !dest.Valid || dest.DestV1.Type != DestTypeSlackChannel {
		return "", nil
	}
	return dest.DestV1.Arg(FieldSlackChannelID), nil
}
