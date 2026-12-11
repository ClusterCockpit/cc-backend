// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package repository

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// migrateTo migrates the database file at path up or down to version v.
func migrateTo(t *testing.T, path string, v uint) {
	t.Helper()
	m, err := getMigrateInstance(path)
	require.NoError(t, err)
	if err := m.Migrate(v); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		require.NoError(t, err)
	}
	srcErr, dbErr := m.Close()
	require.NoError(t, srcErr)
	require.NoError(t, dbErr)
}

func execSQL(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path)
	require.NoError(t, err)
	defer db.Close()
	for _, s := range stmts {
		_, err := db.Exec(s)
		require.NoError(t, err)
	}
}

// userIndexes lists the job table's indexes whose name starts with jobs_user.
func userIndexes(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.Query(`SELECT name FROM sqlite_master
		WHERE type = 'index' AND tbl_name = 'job' AND name LIKE 'jobs_user%' ORDER BY name`)
	require.NoError(t, err)
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		require.NoError(t, rows.Scan(&n))
		names = append(names, n)
	}
	require.NoError(t, rows.Err())
	return names
}

func TestMigration14UserCoveringIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.db")
	withStats := []string{"jobs_user_duration_starttime", "jobs_user_starttime_stats"}

	migrateTo(t, path, 14)
	assert.Equal(t, withStats, userIndexes(t, path), "covering index replaces its prefix index")

	migrateTo(t, path, 13)
	assert.Equal(t, []string{"jobs_user_duration_starttime", "jobs_user_starttime_duration"}, userIndexes(t, path),
		"down restores the prefix index")

	// Builds before 2026-01-26 created migration 09's prefix index as
	// jobs_user_starttime; migration 14 drops that name as well.
	execSQL(t, path,
		"DROP INDEX jobs_user_starttime_duration",
		"CREATE INDEX jobs_user_starttime ON job (hpc_user, start_time)")
	migrateTo(t, path, 14)
	assert.Equal(t, withStats, userIndexes(t, path), "pre-release prefix index dropped")
}

// seedSkewedJobs inserts 9000 jobs: 2500 each of users aaa and aab, then 8 each of
// users u001 to u500, with the states cancelled, completed, failed and timeout in
// turn. PRAGMA optimize samples an index by reading about 2000 rows, skipping to
// the next value of the first column if they all share one, and stopping at about
// 4000: here it reads only aaa and aab and rates every user at 2001 jobs, as it
// rates a job state. Full statistics rate a user at 18 jobs and a user's jobs in
// one state at 5.
func seedSkewedJobs(t *testing.T, path string) {
	t.Helper()
	execSQL(t, path, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 9000)
		INSERT INTO job (job_id, cluster, subcluster, submit_time, start_time, hpc_user, project, duration,
			walltime, job_state, resources, num_nodes, smt, shared, monitoring_status, energy, footprint)
		SELECT i, 'c1', 'main', 0, 1700000000 + i,
			CASE WHEN i <= 2500 THEN 'aaa' WHEN i <= 5000 THEN 'aab' ELSE printf('u%03d', (i - 5001) / 8 + 1) END,
			CASE WHEN i <= 5000 THEN 'pa' ELSE 'pb' END,
			60, 3600, CASE i % 4 WHEN 0 THEN 'cancelled' WHEN 1 THEN 'completed' WHEN 2 THEN 'failed' ELSE 'timeout' END,
			'[]', 1, 1, 'none', 1, 0, 'null' FROM n`)
}

// statField returns field i of the job index's sqlite_stat1 row: 0 is the row
// count, 1 the average rows per value of the first column, and so on.
func statField(t *testing.T, path, idx string, i int) int {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	require.NoError(t, err)
	defer db.Close()
	var stat string
	require.NoError(t, db.QueryRow("SELECT stat FROM sqlite_stat1 WHERE tbl = 'job' AND idx = ?", idx).Scan(&stat))
	fields := strings.Fields(stat)
	require.Greater(t, len(fields), i, "stat row %q of %s", stat, idx)
	n, err := strconv.Atoi(fields[i])
	require.NoError(t, err)
	return n
}

func TestMigration14AnalyzesJobTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.db")
	migrateTo(t, path, 13)
	seedSkewedJobs(t, path)

	// Statistics as PRAGMA optimize leaves them (see seedSkewedJobs).
	execSQL(t, path, "PRAGMA optimize")
	require.Equal(t, 2001, statField(t, path, "jobs_user_starttime_duration", 1), "sampled statistics")

	migrateTo(t, path, 14)
	assert.Less(t, statField(t, path, "jobs_user_starttime_stats", 1), 100, "covering index: full statistics")
	assert.Less(t, statField(t, path, "jobs_user_duration_starttime", 1), 100, "other job indexes: full statistics")
	assert.Equal(t, 2250, statField(t, path, "jobs_jobstate_starttime_duration", 1), "other job indexes: full statistics")

	migrateTo(t, path, 13)
	assert.Less(t, statField(t, path, "jobs_user_starttime_duration", 1), 100, "down: restored index analysed")
	assert.Less(t, statField(t, path, "jobs_user_duration_starttime", 1), 100, "down: other statistics kept")
}
