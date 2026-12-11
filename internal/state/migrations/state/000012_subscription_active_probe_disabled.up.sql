ALTER TABLE subscriptions ADD COLUMN active_probe_disabled INTEGER NOT NULL DEFAULT 0 CHECK (active_probe_disabled IN (0, 1));
