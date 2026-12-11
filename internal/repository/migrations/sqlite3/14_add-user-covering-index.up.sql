-- Migration 14: Covering index for per-user job queries
--   Per-user statistics (user view totals, duration/node histograms, metric
--   histograms) and filtered job counts are answered from this index alone, for the
--   admin, user and manager roles (project is included for the manager's
--   "project IN (...) OR hpc_user = ?"). hpc_user comes first, so the planner picks
--   it with approximate and full statistics alike. footprint is last: it is read,
--   never searched.

CREATE INDEX IF NOT EXISTS jobs_user_starttime_stats
  ON job (hpc_user, start_time, duration, job_state, num_nodes, num_hwthreads, num_acc,
          cluster, project, footprint);

-- Prefixes of jobs_user_starttime_stats: every query they serve, it serves in the same
-- order. Migration 09 created jobs_user_starttime before 2026-01-26 (pre-release
-- builds) and jobs_user_starttime_duration since.
DROP INDEX IF EXISTS jobs_user_starttime_duration;
DROP INDEX IF EXISTS jobs_user_starttime;

-- Full statistics for the job table. PRAGMA optimize would re-analyse it with a
-- 2000-row sample (the new index has no statistics yet), which rates a user as
-- selective as a job state and puts state-filtered job lists of one user on a
-- job_state index. ANALYZE job also gives statistics to databases with jobs that
-- never had any (created empty and never run with -optimize-db).
ANALYZE job;
