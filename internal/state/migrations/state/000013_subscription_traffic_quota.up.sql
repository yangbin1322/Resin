ALTER TABLE subscriptions ADD COLUMN traffic_quota_bytes INTEGER NOT NULL DEFAULT 0 CHECK (traffic_quota_bytes >= 0);

CREATE TABLE IF NOT EXISTS subscription_traffic (
    subscription_id TEXT PRIMARY KEY,
    upload_bytes    INTEGER NOT NULL DEFAULT 0 CHECK (upload_bytes >= 0),
    download_bytes  INTEGER NOT NULL DEFAULT 0 CHECK (download_bytes >= 0),
    updated_at_ns   INTEGER NOT NULL DEFAULT 0
);
