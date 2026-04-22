package alert

import (
	"context"
	"database/sql"

	"github.com/target/goalert/util/log"
)

// insertServiceNotifyMessageTx inserts an immediate alert_notification outgoing
// message targeting the service's notify_dest_channel_id (if any). It is a
// no-op if the service has no notify destination configured.
//
// Errors are logged but not returned; failure to enqueue the service-level
// channel notification must not prevent alert creation.
func (s *Store) insertServiceNotifyMessageTx(ctx context.Context, tx *sql.Tx, alertID int, serviceID string) error {
	const q = `
		INSERT INTO outgoing_messages (message_type, alert_id, service_id, escalation_policy_id, channel_id)
		SELECT 'alert_notification'::enum_outgoing_messages_type, $1, s.id, s.escalation_policy_id, s.notify_dest_channel_id
		FROM services s
		WHERE s.id = $2
		  AND s.notify_dest_channel_id IS NOT NULL
		  AND s.maintenance_expires_at IS NULL
	`
	res, err := tx.ExecContext(ctx, q, alertID, serviceID)
	if err != nil {
		// Log but do not fail the transaction.
		log.Log(log.WithFields(ctx, log.Fields{
			"AlertID":   alertID,
			"ServiceID": serviceID,
		}), err)
		return nil
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Logf(log.WithFields(ctx, log.Fields{
			"AlertID":   alertID,
			"ServiceID": serviceID,
		}), "Service notify-dest message enqueued.")
	}
	return nil
}
