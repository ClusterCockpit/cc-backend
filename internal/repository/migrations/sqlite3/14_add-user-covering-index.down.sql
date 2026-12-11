-- Migration 14 DOWN: restore the user prefix index of migration 09
CREATE INDEX IF NOT EXISTS jobs_user_starttime_duration ON job (hpc_user, start_time, duration);

DROP INDEX IF EXISTS jobs_user_starttime_stats;

-- Statistics for the restored index only; the others are kept (see the up file).
ANALYZE jobs_user_starttime_duration;
