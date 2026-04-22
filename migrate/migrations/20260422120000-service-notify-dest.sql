-- +migrate Up
ALTER TABLE services
    ADD COLUMN notify_dest_channel_id uuid REFERENCES notification_channels (id) ON DELETE SET NULL;

CREATE INDEX idx_services_notify_dest_channel ON services (notify_dest_channel_id) WHERE notify_dest_channel_id IS NOT NULL;

-- +migrate Down
DROP INDEX IF EXISTS idx_services_notify_dest_channel;
ALTER TABLE services DROP COLUMN notify_dest_channel_id;
