// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package repository

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ClusterCockpit/cc-backend/internal/graph/model"
	"github.com/ClusterCockpit/cc-lib/v2/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func roleCtx(username string, roles []string, projects []string) context.Context {
	return context.WithValue(context.Background(), ContextUserKey,
		&schema.User{Username: username, Roles: roles, Projects: projects})
}

func stateFilters(user, project string, states ...schema.JobState) []*model.JobFilter {
	var fs []*model.JobFilter
	if user != "" {
		fs = append(fs, &model.JobFilter{User: &model.StringInput{Eq: &user}})
	}
	if project != "" {
		fs = append(fs, &model.JobFilter{Project: &model.StringInput{Eq: &project}})
	}
	return append(fs, &model.JobFilter{State: states})
}

func sortBy(field string) *model.OrderByInput {
	return &model.OrderByInput{Field: field, Type: "col", Order: model.SortDirectionEnumDesc}
}

func jobListSQL(t *testing.T, ctx context.Context, filters []*model.JobFilter, order *model.OrderByInput) (string, []any) {
	t.Helper()
	q, err := jobListQuery(ctx, &FootprintQuery{Filters: filters, Order: order}, &model.PageRequest{ItemsPerPage: 10, Page: 1})
	require.NoError(t, err)
	s, args, err := q.ToSql()
	require.NoError(t, err)
	return s, args
}

func TestJobListStateHint(t *testing.T) {
	admin := roleCtx("adm", []string{"admin"}, nil)
	user := roleCtx("u001", []string{"user"}, nil)
	manager := roleCtx("mgr", []string{"user", "manager"}, []string{"pb"})
	completed, running := schema.JobStateCompleted, schema.JobStateRunning
	for _, c := range []struct {
		name    string
		ctx     context.Context
		filters []*model.JobFilter
		order   *model.OrderByInput
		want    string
	}{
		{"user filter", admin, stateFilters("u001", "", completed), sortBy("startTime"), "+job.job_state = 'completed'"},
		{"project filter, duration", admin, stateFilters("", "pb", completed), sortBy("duration"), "+job.job_state = 'completed'"},
		{"role user, own jobs", user, stateFilters("", "", completed), sortBy("startTime"), "+job.job_state = 'completed'"},
		{"all users", admin, stateFilters("", "", completed), sortBy("startTime"), " job.job_state = 'completed'"},
		{"manager's projects", manager, stateFilters("", "", completed), sortBy("startTime"), " job.job_state = 'completed'"},
		{"running keeps the partial indexes", admin, stateFilters("u001", "", running), sortBy("startTime"), " job.job_state = 'running'"},
		{"sort not in the user index", admin, stateFilters("u001", "", completed), sortBy("numNodes"), " job.job_state = 'completed'"},
		{"several states", admin, stateFilters("u001", "", completed, schema.JobStateFailed), sortBy("startTime"), " job.job_state IN (?,?)"},
	} {
		s, _ := jobListSQL(t, c.ctx, c.filters, c.order)
		assert.Contains(t, s, c.want, c.name)
		if !strings.HasPrefix(c.want, "+") {
			assert.NotContains(t, s, "+job.job_state", c.name)
		}
	}
}

func explain(t *testing.T, path, query string, args []any) string {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var steps []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		steps = append(steps, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(steps, " | ")
}

// loadStat1 replaces the job table's planner statistics by those in
// testdata/stat1-2m-<regime>.txt: the statistics of a synthetic database with 2
// million jobs, 7000 users and 8 job states, as PRAGMA optimize leaves them
// (sampled) and as ANALYZE does (full). The planner reads only these.
func loadStat1(t *testing.T, path, regime string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "stat1-2m-"+regime+".txt"))
	require.NoError(t, err)
	stmts := []string{"DELETE FROM sqlite_stat1 WHERE tbl = 'job'"}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		idx, stat, ok := strings.Cut(l, "|")
		require.True(t, ok, l)
		stmts = append(stmts, fmt.Sprintf("INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES ('job', '%s', '%s')", idx, stat))
	}
	execSQL(t, path, stmts...)
}

// Sorted job lists of one user or project with a state filter. Without the hint,
// sampled statistics walk a job_state index through all users' jobs, and full
// statistics sort all of the user's or project's jobs in that state. With it,
// both walk the user's or project's index in sort order.
func TestJobListStateHintPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.db")
	migrateTo(t, path, Version)
	admin := roleCtx("adm", []string{"admin"}, nil)
	completed := schema.JobStateCompleted
	// without: what the plan contains without the hint, by regime ("" = no problem)
	const stateWalk, sorted = "INDEX jobs_jobstate_", "USE TEMP B-TREE FOR ORDER BY"
	cases := []struct {
		name    string
		ctx     context.Context
		filters []*model.JobFilter
		order   *model.OrderByInput
		want    string
		without map[string]string
	}{
		{"user filter", admin, stateFilters("u001", "", completed), sortBy("startTime"),
			"SEARCH job USING INDEX jobs_user_starttime_stats (hpc_user=?)",
			map[string]string{"sampled": stateWalk, "full": sorted}},
		{"role user, own jobs", roleCtx("u001", []string{"user"}, nil), stateFilters("", "", completed), sortBy("startTime"),
			"SEARCH job USING INDEX jobs_user_starttime_stats (hpc_user=?)",
			map[string]string{"sampled": stateWalk, "full": sorted}},
		{"user filter, duration", admin, stateFilters("u001", "", completed), sortBy("duration"),
			"SEARCH job USING INDEX jobs_user_duration_starttime (hpc_user=?)",
			map[string]string{"sampled": stateWalk}},
		{"project filter", admin, stateFilters("", "p001", completed), sortBy("startTime"),
			"SEARCH job USING INDEX jobs_project_starttime_duration (project=?)",
			map[string]string{"sampled": stateWalk, "full": sorted}},
	}
	for _, regime := range []string{"sampled", "full"} {
		loadStat1(t, path, regime)
		for _, c := range cases {
			query, args := jobListSQL(t, c.ctx, c.filters, c.order)
			require.Contains(t, query, "+job.job_state", c.name)
			assert.Equal(t, c.want, explain(t, path, query, args), "%s, %s", regime, c.name)

			if w := c.without[regime]; w != "" {
				unhinted := explain(t, path, strings.Replace(query, "+job.job_state", "job.job_state", 1), args)
				assert.Contains(t, unhinted, w, "%s, %s, without hint", regime, c.name)
			}
		}
	}
}
