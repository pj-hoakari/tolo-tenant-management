ALTER TABLE events
    ADD COLUMN venue_name VARCHAR(255) NOT NULL DEFAULT '',
    ADD COLUMN starts_at TIMESTAMPTZ,
    ADD COLUMN ends_at TIMESTAMPTZ,
    ADD CONSTRAINT events_schedule_check CHECK (ends_at >= starts_at);
