ALTER TABLE events
    DROP CONSTRAINT IF EXISTS events_schedule_check,
    DROP COLUMN IF EXISTS ends_at,
    DROP COLUMN IF EXISTS starts_at,
    DROP COLUMN IF EXISTS venue_name;
