-- +migrate Up
CREATE TABLE alert_slack_threads (
    alert_id   bigint      NOT NULL,
    channel_id text        NOT NULL,
    thread_ts  text        NOT NULL,
    team_id    text        NOT NULL DEFAULT '',
    posted_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (alert_id),
    CONSTRAINT alert_slack_threads_alert_id_fkey FOREIGN KEY (alert_id) REFERENCES alerts (id) ON DELETE CASCADE
);

-- +migrate Down
DROP TABLE alert_slack_threads;
