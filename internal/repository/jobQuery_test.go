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
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ClusterCockpit/cc-backend/internal/config"
	"github.com/ClusterCockpit/cc-backend/internal/graph/model"
	"github.com/ClusterCockpit/cc-lib/v2/schema"
	sq "github.com/Masterminds/squirrel"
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
		{"manager's projects, merged branches", manager, stateFilters("", "", completed), sortBy("startTime"), "+job.job_state = 'completed'"},
		{"manager's projects, one query", manager, stateFilters("", "", completed), sortBy("numNodes"), " job.job_state = 'completed'"},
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
// (sampled) and as ANALYZE does (full). The planner reads only these. Regime
// "none" removes them, as on a database that was never analysed.
func loadStat1(t *testing.T, path, regime string) {
	t.Helper()
	stmts := []string{"DELETE FROM sqlite_stat1 WHERE tbl = 'job'"}
	if regime == "none" {
		execSQL(t, path, stmts...)
		return
	}
	b, err := os.ReadFile(filepath.Join("testdata", "stat1-2m-"+regime+".txt"))
	require.NoError(t, err)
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
		{
			"user filter", admin, stateFilters("u001", "", completed), sortBy("startTime"),
			"SEARCH job USING INDEX jobs_user_starttime_stats (hpc_user=?)",
			map[string]string{"sampled": stateWalk, "full": sorted},
		},
		{
			"role user, own jobs", roleCtx("u001", []string{"user"}, nil), stateFilters("", "", completed), sortBy("startTime"),
			"SEARCH job USING INDEX jobs_user_starttime_stats (hpc_user=?)",
			map[string]string{"sampled": stateWalk, "full": sorted},
		},
		{
			"user filter, duration", admin, stateFilters("u001", "", completed), sortBy("duration"),
			"SEARCH job USING INDEX jobs_user_duration_starttime (hpc_user=?)",
			map[string]string{"sampled": stateWalk},
		},
		{
			"project filter", admin, stateFilters("", "p001", completed), sortBy("startTime"),
			"SEARCH job USING INDEX jobs_project_starttime_duration (project=?)",
			map[string]string{"sampled": stateWalk, "full": sorted},
		},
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

func managerCtx(projects ...string) context.Context {
	return roleCtx("mgr", []string{"user", "manager"}, projects)
}

// When the job list of a manager is merged from one query per project.
func TestManagerJobListScope(t *testing.T) {
	completed, running := schema.JobStateCompleted, schema.JobStateRunning
	page := &model.PageRequest{ItemsPerPage: 10, Page: 1}
	many := make([]string, maxMergedProjects+1)
	for i := range many {
		many[i] = fmt.Sprintf("p%03d", i)
	}
	tag := []string{"1"}
	for _, c := range []struct {
		name     string
		ctx      context.Context
		filters  []*model.JobFilter
		order    *model.OrderByInput
		page     *model.PageRequest
		branches int // 0: the single query
	}{
		{"no filter", managerCtx("pa", "o'q", "pa"), nil, sortBy("startTime"), page, 3},
		{"one state", managerCtx("pa", "o'q"), stateFilters("", "", completed), sortBy("duration"), page, 3},
		{"user contains", managerCtx("pa"), []*model.JobFilter{{User: &model.StringInput{Contains: &tag[0]}}}, sortBy("startTime"), page, 2},
		{"most projects", managerCtx(many[:maxMergedProjects]...), nil, sortBy("startTime"), page, maxMergedProjects + 1},
		{"too many projects", managerCtx(many...), nil, sortBy("startTime"), page, 0},
		{"running", managerCtx("pa"), stateFilters("", "", running), sortBy("startTime"), page, 0},
		{"several states", managerCtx("pa"), stateFilters("", "", completed, schema.JobStateFailed), sortBy("startTime"), page, 0},
		{"user eq", managerCtx("pa"), stateFilters("u001", "", completed), sortBy("startTime"), page, 0},
		{"project eq", managerCtx("pa"), stateFilters("", "pa", completed), sortBy("startTime"), page, 0},
		{"tags", managerCtx("pa"), []*model.JobFilter{{Tags: tag}}, sortBy("startTime"), page, 0},
		{"ids", managerCtx("pa"), []*model.JobFilter{{DbID: tag}}, sortBy("startTime"), page, 0},
		{"other sort", managerCtx("pa"), nil, sortBy("numNodes"), page, 0},
		{"no sort", managerCtx("pa"), nil, nil, page, 0},
		{"all rows", managerCtx("pa"), nil, sortBy("startTime"), &model.PageRequest{ItemsPerPage: -1}, 0},
		{"no page", managerCtx("pa"), nil, sortBy("startTime"), nil, 0},
		{"manager without projects", managerCtx(), nil, sortBy("startTime"), page, 0},
		{"manager and support", roleCtx("mgr", []string{"manager", "support"}, []string{"pa"}), nil, sortBy("startTime"), page, 0},
		{"admin", roleCtx("adm", []string{"admin"}, nil), nil, sortBy("startTime"), page, 0},
		{"user", roleCtx("u001", []string{"user"}, nil), nil, sortBy("startTime"), page, 0},
	} {
		q, err := jobListQuery(c.ctx, &FootprintQuery{Filters: c.filters, Order: c.order}, c.page)
		require.NoError(t, err, c.name)
		s, _, err := q.ToSql()
		require.NoError(t, err, c.name)
		if c.branches == 0 {
			assert.NotContains(t, s, "UNION ALL", c.name)
			continue
		}
		assert.Equal(t, c.branches-1, strings.Count(s, "UNION ALL"), c.name)
		assert.Equal(t, c.branches-1, strings.Count(s, "job.hpc_user <> ?"), c.name)
		assert.NotContains(t, s, " OR ", c.name)
	}
}

// branchIndex matches a merged branch that reads a project's or a user's jobs in
// sort order (also with a cluster filter).
var branchIndex = regexp.MustCompile(`SEARCH job USING INDEX jobs_(cluster_)?(project|user)_`)

// The merged branches walk a project or user index in sort order, and SQLite merges
// them, under sampled, full and no statistics. Only a start time range sorted by
// duration may sort (without statistics), within the range of each branch.
func TestManagerJobListPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.db")
	migrateTo(t, path, Version)
	projects := make([]string, maxMergedProjects)
	for i := range projects {
		projects[i] = fmt.Sprintf("p%03d", i)
	}
	cluster := "c2"
	last30d := &config.TimeRange{Range: "last30d"}
	filterSets := map[string][]*model.JobFilter{
		"no filter":           nil,
		"completed":           stateFilters("", "", schema.JobStateCompleted),
		"preempted":           stateFilters("", "", schema.JobStatePreempted),
		"cluster":             {{Cluster: &model.StringInput{Eq: &cluster}}},
		"completed, cluster":  {{Cluster: &model.StringInput{Eq: &cluster}}, {State: []schema.JobState{schema.JobStateCompleted}}},
		"start time":          {{StartTime: last30d}},
		"completed, start ti": {{StartTime: last30d}, {State: []schema.JobState{schema.JobStateCompleted}}},
	}
	for _, regime := range []string{"sampled", "full", "none"} {
		loadStat1(t, path, regime)
		for _, k := range []int{1, 3, maxMergedProjects} {
			for name, filters := range filterSets {
				for _, field := range []string{"startTime", "duration"} {
					for _, order := range []model.SortDirectionEnum{model.SortDirectionEnumDesc, model.SortDirectionEnumAsc} {
						what := fmt.Sprintf("%s, %d projects, %s, %s %s", regime, k, name, field, order)
						query, args := jobListSQL(t, managerCtx(projects[:k]...), filters,
							&model.OrderByInput{Field: field, Type: "col", Order: order})
						require.Equal(t, k, strings.Count(query, "UNION ALL"), what)
						plan := explain(t, path, query, args)
						assert.Contains(t, plan, "MERGE (UNION ALL)", what)
						assert.Len(t, branchIndex.FindAllString(plan, -1), k+1, what)
						assert.Equal(t, k, strings.Count(plan, "jobs_project_")+strings.Count(plan, "jobs_cluster_project_"), what)
						if !(filters != nil && filters[0].StartTime != nil && field == "duration") {
							assert.NotContains(t, plan, "USE TEMP B-TREE", what)
						}
					}
				}
			}
		}
	}
}

// seedManagerJobs inserts 630 jobs with unique start times and durations: users
// mgr and u1..u6, projects pa, o'q, pb and px, six states, clusters c1 and c2.
// Every combination of user, project, state and cluster occurs, so that the manager of pa
// and o'q sees jobs of others in them, own jobs in them, and own jobs in pb and
// px, and does not see the jobs of others in pb and px.
func seedManagerJobs(t *testing.T, path string) {
	t.Helper()
	execSQL(t, path, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 630)
		INSERT INTO job (job_id, cluster, subcluster, submit_time, start_time, hpc_user, project, duration,
			walltime, job_state, resources, num_nodes, smt, shared, monitoring_status, energy, footprint)
		SELECT i, CASE WHEN i % 11 < 4 THEN 'c2' ELSE 'c1' END, 'main', 0, 1700000000 + (i * 7907) % 630 * 60,
			CASE i % 7 WHEN 0 THEN 'mgr' ELSE 'u' || (i % 7) END,
			CASE i % 5 WHEN 0 THEN 'pa' WHEN 1 THEN 'o''q' WHEN 2 THEN 'pb' WHEN 3 THEN 'px' ELSE 'pa' END,
			(i * 7919) % 100003, 86400,
			CASE i % 6 WHEN 0 THEN 'completed' WHEN 1 THEN 'completed' WHEN 2 THEN 'failed' WHEN 3 THEN 'running'
				WHEN 4 THEN 'preempted' ELSE 'cancelled' END,
			'[]', 1, 1, 'none', 1, 0, 'null' FROM n`)
}

func queryIDs(t *testing.T, db *sql.DB, q sq.SelectBuilder) []int64 {
	t.Helper()
	s, args, err := q.ToSql()
	require.NoError(t, err)
	rows, err := db.Query(s, args...)
	require.NoError(t, err)
	defer rows.Close()
	cols, err := rows.Columns()
	require.NoError(t, err)
	ids := []int64{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		require.NoError(t, rows.Scan(ptrs...))
		ids = append(ids, vals[0].(int64))
	}
	require.NoError(t, rows.Err())
	return ids
}

// The merged job list of a manager returns the jobs of the single query, in the
// same order, on every page and next-page check. Sort values are unique in the
// seeded data, so the order is defined.
func TestManagerJobListEquivalence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.db")
	migrateTo(t, path, Version)
	seedManagerJobs(t, path)
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	require.NoError(t, err)
	defer db.Close()

	var overlap, ownOutside, othersOutside int
	require.NoError(t, db.QueryRow(`SELECT
		sum(hpc_user = 'mgr' AND project IN ('pa', 'o''q')),
		sum(hpc_user = 'mgr' AND project NOT IN ('pa', 'o''q')),
		sum(hpc_user <> 'mgr' AND project NOT IN ('pa', 'o''q')) FROM job`).Scan(&overlap, &ownOutside, &othersOutside))
	require.Positive(t, overlap)
	require.Positive(t, ownOutside)
	require.Positive(t, othersOutside)

	ctx := managerCtx("pa", "o'q", "pa", "pz")
	cluster, u1, a := "c2", "u1", "a"
	from, to := time.Unix(1700000000+10000, 0), time.Unix(1700000000+25000, 0)
	window := &config.TimeRange{From: &from, To: &to}
	filterSets := map[string][]*model.JobFilter{
		"no filter":            nil,
		"completed":            stateFilters("", "", schema.JobStateCompleted),
		"preempted":            stateFilters("", "", schema.JobStatePreempted),
		"failed, cluster":      {{Cluster: &model.StringInput{Eq: &cluster}}, {State: []schema.JobState{schema.JobStateFailed}}},
		"start time":           {{StartTime: window}},
		"completed, start ti":  {{StartTime: window}, {State: []schema.JobState{schema.JobStateCompleted}}},
		"user contains":        {{User: &model.StringInput{Contains: &u1}}},
		"project contains":     {{Project: &model.StringInput{Contains: &a}}},
		"cancelled, user cont": {{User: &model.StringInput{Contains: &u1}}, {State: []schema.JobState{schema.JobStateCancelled}}},
	}
	checks, rows := 0, 0
	for name, filters := range filterSets {
		setRows := rows
		for _, field := range []string{"startTime", "duration"} {
			for _, order := range []model.SortDirectionEnum{model.SortDirectionEnumDesc, model.SortDirectionEnumAsc} {
				fq := &FootprintQuery{Filters: filters, Order: &model.OrderByInput{Field: field, Type: "col", Order: order}}
				compare := func(page *model.PageRequest) int {
					what := fmt.Sprintf("%s, %s %s, %d per page, page %d", name, field, order, page.ItemsPerPage, page.Page)
					require.True(t, mergesManagerList(ctx, fq, page), what)
					merged, err := jobListQuery(ctx, fq, page)
					require.NoError(t, err, what)
					single, err := singleJobListQuery(ctx, fq, page)
					require.NoError(t, err, what)
					want := queryIDs(t, db, single)
					assert.Equal(t, want, queryIDs(t, db, merged), what)
					checks++
					rows += len(want)
					return len(want)
				}
				for _, perPage := range []int{10, 25} {
					for p := 1; ; p++ {
						n := compare(&model.PageRequest{ItemsPerPage: perPage, Page: p})
						// the next-page check of QueryJobs (schema.resolvers.go)
						compare(&model.PageRequest{ItemsPerPage: 1, Page: p*perPage + 1})
						if n == 0 {
							break
						}
					}
				}
			}
		}
		require.Positive(t, rows-setRows, "%s matches no rows", name)
	}
	require.Positive(t, rows)
	t.Logf("%d pages compared, %d rows", checks, rows)
}

// SecurityCheckWithUser, the state hint and the manager merge give every role
// combination the same access, because all three ask jobAccessOf.
func TestJobAccess(t *testing.T) {
	page := &model.PageRequest{ItemsPerPage: 10, Page: 1}
	fq := &FootprintQuery{Order: sortBy("startTime")}
	user := func(roles []string, projects []string) *schema.User {
		return &schema.User{Username: "u", Roles: roles, Projects: projects}
	}
	pa := []string{"pa"}
	for _, c := range []struct {
		name string
		user *schema.User
		want jobAccess
	}{
		{"no user", nil, accessNone},
		{"no roles", user(nil, nil), accessNone},
		{"anonymous", user([]string{"anonymous"}, nil), accessNone},
		{"api", user([]string{"api"}, nil), accessAll},
		{"admin", user([]string{"admin"}, nil), accessAll},
		{"support and user", user([]string{"support", "user"}, nil), accessAll},
		{"admin and manager with projects", user([]string{"admin", "manager"}, pa), accessAll},
		{"support and manager with projects", user([]string{"support", "manager"}, pa), accessAll},
		{"manager with projects", user([]string{"manager"}, pa), accessProjects},
		{"user and manager with projects", user([]string{"user", "manager"}, pa), accessProjects},
		{"api and manager with projects", user([]string{"api", "manager"}, pa), accessProjects},
		{"manager without projects", user([]string{"user", "manager"}, nil), accessOwn},
		{"user", user([]string{"user"}, nil), accessOwn},
		{"user with projects", user([]string{"user"}, pa), accessOwn},
		{"api and user", user([]string{"api", "user"}, nil), accessOwn},
		{"api and anonymous", user([]string{"api", "anonymous"}, nil), accessNone},
	} {
		access, err := jobAccessOf(c.user)
		assert.Equal(t, c.want, access, c.name)
		assert.Equal(t, c.want == accessNone, err != nil, c.name)

		q, err := SecurityCheckWithUser(c.user, sq.Select("job.id").From("job"))
		if c.want == accessNone {
			assert.Error(t, err, c.name)
		} else {
			require.NoError(t, err, c.name)
			s, _, err := q.ToSql()
			require.NoError(t, err, c.name)
			switch c.want {
			case accessAll:
				assert.Equal(t, "SELECT job.id FROM job", s, c.name)
			case accessProjects:
				assert.Equal(t, "SELECT job.id FROM job WHERE (job.project IN (?) OR job.hpc_user = ?)", s, c.name)
			case accessOwn:
				assert.Equal(t, "SELECT job.id FROM job WHERE job.hpc_user = ?", s, c.name)
			}
		}

		ctx := context.Background()
		if c.user != nil {
			ctx = context.WithValue(ctx, ContextUserKey, c.user)
		}
		assert.Equal(t, c.want == accessOwn, pinsUserOrProject(ctx, nil), "%s: state hint", c.name)
		assert.Equal(t, c.want == accessProjects, mergesManagerList(ctx, fq, page), "%s: merge", c.name)
	}
}
