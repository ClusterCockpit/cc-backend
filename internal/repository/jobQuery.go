// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

// Package repository provides job query functionality with filtering, pagination,
// and security controls. This file contains the main query builders and security
// checks for job retrieval operations.
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ClusterCockpit/cc-backend/internal/config"
	"github.com/ClusterCockpit/cc-backend/internal/graph/model"
	cclog "github.com/ClusterCockpit/cc-lib/v2/ccLogger"
	"github.com/ClusterCockpit/cc-lib/v2/schema"
	sq "github.com/Masterminds/squirrel"
)

const (
	// Default initial capacity for job result slices
	defaultJobsCapacity = 50
)

// QueryJobs retrieves jobs from the database with optional filtering, pagination,
// and sorting. Security controls are automatically applied based on the user context.
// Queries that filter or sort on footprint or energy values are routed by job
// state first (see RouteFootprintQuery).
//
// Parameters:
//   - ctx: Context containing user authentication information
//   - filters: Optional job filters (cluster, state, user, time ranges, etc.)
//   - page: Optional pagination parameters (page number and items per page)
//   - order: Optional sorting specification (column or footprint field)
//
// Returns a slice of jobs matching the criteria, or an error if the query fails.
// The function enforces role-based access control through SecurityCheck, or,
// for a page of a manager's jobs, through the same predicate split into branches
// (see managerJobListQuery).
func (r *JobRepository) QueryJobs(
	ctx context.Context,
	filters []*model.JobFilter,
	page *model.PageRequest,
	order *model.OrderByInput,
) ([]*schema.Job, error) {
	fq, err := r.RouteFootprintQuery(ctx, filters, order, false)
	if err != nil {
		return nil, err
	}
	return r.QueryJobsRouted(ctx, fq, page)
}

// QueryJobsRouted is QueryJobs for a filter list already routed by
// RouteFootprintQuery, so that one request can share a single routing.
func (r *JobRepository) QueryJobsRouted(
	ctx context.Context,
	fq *FootprintQuery,
	page *model.PageRequest,
) ([]*schema.Job, error) {
	if fq.Empty {
		return []*schema.Job{}, nil
	}
	if fq.SortedIDs != nil {
		return r.queryJobsByIDs(ctx, fq, page)
	}

	query, err := jobListQuery(ctx, fq, page)
	if err != nil {
		return nil, err
	}

	jobs, err := r.scanJobs(ctx, query)
	if err != nil {
		return nil, err
	}
	fq.applyLive(jobs)
	return jobs, nil
}

// jobListQuery builds the SELECT of QueryJobsRouted.
func jobListQuery(ctx context.Context, fq *FootprintQuery, page *model.PageRequest) (sq.SelectBuilder, error) {
	if mergesManagerList(ctx, fq, page) {
		return managerJobListQuery(GetUserFromContext(ctx), fq, page)
	}
	return singleJobListQuery(ctx, fq, page)
}

// maxMergedProjects is the most distinct projects of a manager whose job list is
// merged from one branch per project (see managerJobListQuery). Above it the
// single query is used.
const maxMergedProjects = 32

// mergesManagerList reports whether jobListQuery builds a job list with
// managerJobListQuery: a page of the jobs of a user with accessProjects (a
// manager with projects), not pinned to one user or project by an eq filter,
// sorted by start_time or duration, with no state filter or one state other
// than running, without tag or id filters, and for at most maxMergedProjects
// distinct projects.
func mergesManagerList(ctx context.Context, fq *FootprintQuery, page *model.PageRequest) bool {
	if page == nil || page.ItemsPerPage == -1 || !orderedByUserIndex(fq.Order) {
		return false
	}
	user := GetUserFromContext(ctx)
	if access, _ := jobAccessOf(user); access != accessProjects {
		return false
	}
	for _, f := range fq.Filters {
		if f == nil {
			continue
		}
		if f.User != nil && f.User.Eq != nil || f.Project != nil && f.Project.Eq != nil ||
			f.Tags != nil || f.DbID != nil ||
			len(f.State) > 1 || len(f.State) == 1 && f.State[0] == schema.JobStateRunning {
			return false
		}
	}
	return len(distinctProjects(user)) <= maxMergedProjects
}

// managerJobListQuery builds a page of a manager's jobs as one query per branch
// of splitProjectAccess, combined with UNION ALL. Each branch is pinned to one
// project or one user, so it walks that project's or user's index in sort order
// (with the state hint, see buildWhereClause), and SQLite merges the branches and
// stops after the page. With a state filter, the single query reads every job of the
// projects in that state from the table and sorts them, so its cost grows with
// the projects' jobs in that state. Rows with equal sort values may come in
// another order than from the single query; neither order is defined.
func managerJobListQuery(user *schema.User, fq *FootprintQuery, page *model.PageRequest) (sq.SelectBuilder, error) {
	var none sq.SelectBuilder
	offset, limit, err := pageBounds(page)
	if err != nil {
		return none, err
	}
	var dir string
	switch fq.Order.Order {
	case model.SortDirectionEnumAsc:
		dir = "ASC"
	case model.SortDirectionEnumDesc:
		dir = "DESC"
	default:
		return none, errors.New("invalid sorting order for column")
	}

	branch := func(scope sq.Sqlizer) sq.SelectBuilder {
		q := sq.Select(jobColumns...).From("job").Where(scope)
		for _, f := range fq.Filters {
			q = buildWhereClause(f, q, true)
		}
		return q
	}
	scopes := splitProjectAccess(user)
	query := branch(scopes[0])
	for _, scope := range scopes[1:] {
		s, args, err := branch(scope).ToSql()
		if err != nil {
			return none, err
		}
		query = query.Suffix("UNION ALL "+s, args...)
	}
	// The ORDER BY of a compound SELECT names result columns, which are unqualified.
	// orderedByUserIndex allows only start_time and duration here.
	return query.Suffix(fmt.Sprintf("ORDER BY %s %s LIMIT %d OFFSET %d",
		toSnakeCase(fq.Order.Field), dir, limit, offset)), nil
}

// singleJobListQuery builds the SELECT of QueryJobsRouted as one query with the
// security predicate of SecurityCheck.
func singleJobListQuery(ctx context.Context, fq *FootprintQuery, page *model.PageRequest) (sq.SelectBuilder, error) {
	query, qerr := SecurityCheck(ctx, sq.Select(jobColumns...).From("job"))
	if qerr != nil {
		return query, qerr
	}

	if order := fq.Order; order != nil {
		field := toSnakeCase(order.Field)
		if order.Type == "col" {
			switch order.Order {
			case model.SortDirectionEnumAsc:
				query = query.OrderBy(fmt.Sprintf("job.%s ASC", field))
			case model.SortDirectionEnumDesc:
				query = query.OrderBy(fmt.Sprintf("job.%s DESC", field))
			default:
				return query, errors.New("invalid sorting order for column")
			}
		} else {
			// Order by footprint JSON field values
			query = query.Where("JSON_VALID(footprint)")
			switch order.Order {
			case model.SortDirectionEnumAsc:
				query = query.OrderBy(fmt.Sprintf("JSON_EXTRACT(footprint, \"$.%s\") ASC", field))
			case model.SortDirectionEnumDesc:
				query = query.OrderBy(fmt.Sprintf("JSON_EXTRACT(footprint, \"$.%s\") DESC", field))
			default:
				return query, errors.New("invalid sorting order for footprint")
			}
		}
	}

	if page != nil && page.ItemsPerPage != -1 {
		offset, limit, err := pageBounds(page)
		if err != nil {
			return query, err
		}
		query = query.Offset(offset).Limit(limit)
	}

	stateHint := orderedByUserIndex(fq.Order) && pinsUserOrProject(ctx, fq.Filters)
	for _, f := range fq.Filters {
		query = buildWhereClause(f, query, stateHint)
	}
	return query, nil
}

// pageBounds converts a page request into an SQL offset and limit.
// -1 is the only valid non-positive value ("load all") and is handled by the
// callers; other non-positive values are rejected so that
// uint64(page.ItemsPerPage) cannot underflow into a huge limit. Page is
// clamped to >= 1 to avoid the same on the offset.
func pageBounds(page *model.PageRequest) (offset, limit uint64, err error) {
	if page.ItemsPerPage < 1 {
		return 0, 0, fmt.Errorf("invalid items-per-page value: %d", page.ItemsPerPage)
	}
	p := max(page.Page, 1)
	limit = uint64(page.ItemsPerPage)
	return (uint64(p) - 1) * limit, limit, nil
}

// queryJobsByIDs returns one page of a LIVE footprint sort: the page is cut
// from the ordered ids in Go and its rows are loaded by id.
func (r *JobRepository) queryJobsByIDs(
	ctx context.Context,
	fq *FootprintQuery,
	page *model.PageRequest,
) ([]*schema.Job, error) {
	ids := fq.SortedIDs
	if page != nil && page.ItemsPerPage != -1 {
		offset, limit, err := pageBounds(page)
		if err != nil {
			return nil, err
		}
		if offset >= uint64(len(ids)) {
			return []*schema.Job{}, nil
		}
		ids = ids[offset:min(offset+limit, uint64(len(ids)))]
	}
	if len(ids) == 0 {
		return []*schema.Job{}, nil
	}

	query, err := SecurityCheck(ctx, sq.Select(jobColumns...).From("job"))
	if err != nil {
		return nil, err
	}
	strIDs := make([]string, len(ids))
	for i, id := range ids {
		strIDs[i] = strconv.FormatInt(id, 10)
	}
	query = BuildWhereClause(&model.JobFilter{DbID: strIDs}, query)

	jobs, err := r.scanJobs(ctx, query)
	if err != nil {
		return nil, err
	}

	pos := make(map[int64]int, len(ids))
	for i, id := range ids {
		pos[id] = i
	}
	sort.Slice(jobs, func(i, j int) bool { return pos[*jobs[i].ID] < pos[*jobs[j].ID] })
	fq.applyLive(jobs)
	return jobs, nil
}

// scanJobs runs a query selecting jobColumns and scans all rows.
func (r *JobRepository) scanJobs(ctx context.Context, query sq.SelectBuilder) ([]*schema.Job, error) {
	rows, err := query.RunWith(r.stmtCache).QueryContext(ctx)
	if err != nil {
		queryString, queryVars, _ := query.ToSql()
		return nil, fmt.Errorf("query failed [%s] %v: %w", queryString, queryVars, err)
	}
	defer rows.Close()

	jobs := make([]*schema.Job, 0, defaultJobsCapacity)
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			cclog.Warnf("Error scanning job row: %v", err)
			return nil, fmt.Errorf("failed to scan job row: %w", err)
		}
		jobs = append(jobs, job)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating job rows: %w", err)
	}

	return jobs, nil
}

// CountJobs returns the total number of jobs matching the given filters.
// Security controls are automatically applied based on the user context.
// Uses DISTINCT count to handle tag filters correctly (jobs may appear multiple
// times when joined with the tag table).
func (r *JobRepository) CountJobs(
	ctx context.Context,
	filters []*model.JobFilter,
) (int, error) {
	fq, err := r.RouteFootprintQuery(ctx, filters, nil, false)
	if err != nil {
		return 0, err
	}
	return r.CountJobsRouted(ctx, fq)
}

// CountJobsRouted is CountJobs for a filter list already routed by
// RouteFootprintQuery.
func (r *JobRepository) CountJobsRouted(
	ctx context.Context,
	fq *FootprintQuery,
) (int, error) {
	if fq.Empty {
		return 0, nil
	}

	query, qerr := SecurityCheck(ctx, sq.Select("count(DISTINCT job.id)").From("job"))
	if qerr != nil {
		return 0, qerr
	}

	for _, f := range fq.Filters {
		query = BuildWhereClause(f, query)
	}

	var count int
	if err := query.RunWith(r.DB).QueryRowContext(ctx).Scan(&count); err != nil {
		return 0, fmt.Errorf("failed to count jobs: %w", err)
	}

	return count, nil
}

// SecurityCheckWithUser applies role-based access control filters to a job query
// based on the provided user's roles and permissions.
//
// Access rules by role:
//   - API role (exclusive): Full access to all jobs
//   - Admin/Support roles: Full access to all jobs
//   - Manager role: Access to jobs in managed projects plus own jobs
//   - User role: Access only to own jobs
//
// Returns an error if the user is nil or has no recognized roles. The rules are
// decided by jobAccessOf.
func SecurityCheckWithUser(user *schema.User, query sq.SelectBuilder) (sq.SelectBuilder, error) {
	access, err := jobAccessOf(user)
	switch access {
	case accessAll:
		return query, nil
	case accessProjects:
		return query.Where(sq.Or{sq.Eq{"job.project": user.Projects}, sq.Eq{"job.hpc_user": user.Username}}), nil
	case accessOwn:
		if user.HasRole(schema.RoleManager) {
			cclog.Debugf("Manager '%s' has no assigned projects, restricting to personal jobs", user.Username)
		}
		return query.Where("job.hpc_user = ?", user.Username), nil
	default:
		var qnil sq.SelectBuilder
		return qnil, err
	}
}

// jobAccess says which jobs a user may see.
type jobAccess int

const (
	accessNone     jobAccess = iota // no user, or no known role
	accessAll                       // the API role alone, admin, support
	accessProjects                  // a manager with projects: the projects' jobs and own jobs
	accessOwn                       // a user, or a manager without projects: own jobs
)

// jobAccessOf decides which jobs a user may see, for SecurityCheckWithUser and
// for the job list builders that choose a query shape by it (pinsUserOrProject,
// mergesManagerList). The first matching rule wins. With an error it returns
// accessNone.
func jobAccessOf(user *schema.User) (jobAccess, error) {
	switch {
	case user == nil:
		return accessNone, fmt.Errorf("user context is nil")
	case len(user.Roles) == 1 && user.HasRole(schema.RoleAPI):
		return accessAll, nil
	case user.HasAnyRole([]schema.Role{schema.RoleAdmin, schema.RoleSupport}):
		return accessAll, nil
	case user.HasRole(schema.RoleManager) && len(user.Projects) != 0:
		return accessProjects, nil
	case user.HasRole(schema.RoleManager), user.HasRole(schema.RoleUser):
		return accessOwn, nil
	default:
		return accessNone, fmt.Errorf("user has no or unknown roles")
	}
}

// splitProjectAccess is the accessProjects predicate of SecurityCheckWithUser,
// job.project IN (...) OR job.hpc_user = ?, split into disjoint predicates, one
// per UNION ALL branch: one per distinct project without the user's own jobs,
// then one for all of the user's own jobs. They are disjoint because hpc_user and
// project are NOT NULL.
func splitProjectAccess(user *schema.User) []sq.Sqlizer {
	projects := distinctProjects(user)
	scopes := make([]sq.Sqlizer, 0, len(projects)+1)
	for _, p := range projects {
		scopes = append(scopes, sq.And{sq.Eq{"job.project": p}, sq.NotEq{"job.hpc_user": user.Username}})
	}
	return append(scopes, sq.Eq{"job.hpc_user": user.Username})
}

// distinctProjects returns the user's projects sorted and without duplicates.
func distinctProjects(user *schema.User) []string {
	projects := slices.Clone(user.Projects)
	slices.Sort(projects)
	return slices.Compact(projects)
}

// SecurityCheck extracts the user from the context and applies role-based access
// control filters to the query. This is a convenience wrapper around SecurityCheckWithUser.
func SecurityCheck(ctx context.Context, query sq.SelectBuilder) (sq.SelectBuilder, error) {
	user := GetUserFromContext(ctx)
	return SecurityCheckWithUser(user, query)
}

// BuildWhereClause constructs SQL WHERE conditions from a JobFilter and applies
// them to the query. Supports filtering by job properties (cluster, state, user),
// time ranges, resource usage, tags, and JSON field searches in meta_data,
// footprint, and resources columns.
func BuildWhereClause(filter *model.JobFilter, query sq.SelectBuilder) sq.SelectBuilder {
	return buildWhereClause(filter, query, false)
}

// orderedByUserIndex reports whether a job list is sorted by a column that the
// user and project indexes hold right after hpc_user or project: start_time or
// duration. Other sorts need a sort step anyway.
func orderedByUserIndex(order *model.OrderByInput) bool {
	if order == nil || order.Type != "col" {
		return false
	}
	f := toSnakeCase(order.Field)
	return f == "start_time" || f == "duration"
}

// pinsUserOrProject reports whether a job query is limited to one user or one
// project by equality: a user or project eq filter, or the security predicate of
// a user with accessOwn (see jobAccessOf).
func pinsUserOrProject(ctx context.Context, filters []*model.JobFilter) bool {
	for _, f := range filters {
		if f != nil && (f.User != nil && f.User.Eq != nil || f.Project != nil && f.Project.Eq != nil) {
			return true
		}
	}
	access, _ := jobAccessOf(GetUserFromContext(ctx))
	return access == accessOwn
}

// buildWhereClause is BuildWhereClause. With stateHint, a single state other than
// running is written as +job.job_state, which no index can use. The planner only
// knows average rows per value: with sampled statistics a user looks as selective
// as a job state, so a sorted list of one user walks a job_state index through
// everyone's jobs; with full statistics a (job_state, hpc_user) lookup looks
// cheapest, which sorts all of a heavy user's jobs in that state. Without the
// state index, a sorted list of one user or project walks that user's or
// project's index in sort order and stops at the end of the page. running keeps
// its literal term, which the partial indexes need.
func buildWhereClause(filter *model.JobFilter, query sq.SelectBuilder, stateHint bool) sq.SelectBuilder {
	// Primary Key
	if filter.DbID != nil {
		query = buildDbIDCondition(filter.DbID, query)
	}
	// Explicit indices
	if filter.Cluster != nil {
		query = buildStringCondition("job.cluster", filter.Cluster, query)
	}
	if filter.SubCluster != nil {
		query = buildStringCondition("job.subcluster", filter.SubCluster, query)
	}
	if filter.Partition != nil {
		query = buildStringCondition("job.cluster_partition", filter.Partition, query)
	}
	if filter.State != nil {
		if len(filter.State) == 1 {
			// Inline literal value so SQLite can match partial indexes (WHERE job_state = 'running').
			// Safe: values come from validated GraphQL enum (model.JobState).
			singleStat := string(filter.State[0])
			col := "job.job_state"
			if stateHint && filter.State[0] != schema.JobStateRunning {
				col = "+job.job_state"
			}
			query = query.Where(fmt.Sprintf("%s = '%s'", col, singleStat))
		} else {
			states := make([]string, len(filter.State))
			for i, val := range filter.State {
				states[i] = string(val)
			}
			query = query.Where(sq.Eq{"job.job_state": states})
		}
	}
	if filter.Shared != nil {
		// Inline literal value so SQLite can match partial indexes (see above).
		query = query.Where(fmt.Sprintf("job.shared = '%s'", *filter.Shared))
	}
	if filter.Project != nil {
		query = buildStringCondition("job.project", filter.Project, query)
	}
	if filter.User != nil {
		query = buildStringCondition("job.hpc_user", filter.User, query)
	}
	if filter.NumNodes != nil {
		query = buildIntCondition("job.num_nodes", filter.NumNodes, query)
	}
	if filter.NumAccelerators != nil {
		query = buildIntCondition("job.num_acc", filter.NumAccelerators, query)
	}
	if filter.NumHWThreads != nil {
		query = buildIntCondition("job.num_hwthreads", filter.NumHWThreads, query)
	}
	if filter.ArrayJobID != nil {
		// Inline literal value so SQLite can match partial indexes (see above).
		query = query.Where(fmt.Sprintf("job.array_job_id = %d", *filter.ArrayJobID))
	}
	if filter.StartTime != nil {
		query = buildTimeCondition("job.start_time", filter.StartTime, query)
	}
	if filter.Duration != nil {
		query = buildIntCondition("job.duration", filter.Duration, query)
	}
	if filter.Energy != nil {
		query = buildFloatCondition("job.energy", filter.Energy, query)
	}
	// Indices on Tag Table
	if filter.Tags != nil {
		// This is an OR-Logic query: Returns all distinct jobs with at least one of the requested tags; TODO: AND-Logic query?
		query = query.Join("jobtag ON jobtag.job_id = job.id").Where(sq.Eq{"jobtag.tag_id": filter.Tags}).Distinct()
	}
	// No explicit Indices
	if filter.JobID != nil {
		query = buildStringCondition("job.job_id", filter.JobID, query)
	}
	// Queries Within JSONs
	if filter.MetricStats != nil {
		for _, ms := range filter.MetricStats {
			query = buildFloatJSONCondition(ms.MetricName, ms.Range, query)
		}
	}
	if filter.Node != nil {
		query = buildResourceJSONCondition("hostname", filter.Node, query)
	}
	if filter.JobName != nil {
		query = buildMetaJSONCondition("jobName", filter.JobName, query)
	}
	if filter.Schedule != nil {
		interactiveJobname := "interactive"
		switch *filter.Schedule {
		case "interactive":
			iFilter := model.StringInput{Eq: &interactiveJobname}
			query = buildMetaJSONCondition("jobName", &iFilter, query)
		case "batch":
			sFilter := model.StringInput{Neq: &interactiveJobname}
			query = buildMetaJSONCondition("jobName", &sFilter, query)
		}
	}

	return query
}

// maxInlineDbIDs is the largest id list bound as one placeholder per id. Larger
// lists, as produced by the live footprint routing, are bound as a single JSON
// array so that SQLite's limit on bound variables cannot be exceeded.
const maxInlineDbIDs = 500

// buildDbIDCondition restricts the query to the given job ids.
func buildDbIDCondition(dbIDs []string, query sq.SelectBuilder) sq.SelectBuilder {
	if len(dbIDs) > maxInlineDbIDs {
		ids := make([]int64, len(dbIDs))
		valid := true
		for i, s := range dbIDs {
			id, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				valid = false
				break
			}
			ids[i] = id
		}
		if valid {
			raw, err := json.Marshal(ids)
			if err == nil {
				return query.Where("job.id IN (SELECT value FROM json_each(?))", string(raw))
			}
		}
	}
	return query.Where(sq.Eq{"job.id": slices.Clone(dbIDs)})
}

// buildIntCondition creates clauses for integer range filters, using BETWEEN only if required.
func buildIntCondition(field string, cond *config.IntRange, query sq.SelectBuilder) sq.SelectBuilder {
	if cond.From > 0 && cond.To > 0 {
		return query.Where(field+" BETWEEN ? AND ?", cond.From, cond.To)
	} else if cond.From > 0 && cond.To == 0 {
		return query.Where(field+" >= ?", cond.From)
	} else if cond.From == 0 && cond.To > 0 {
		return query.Where(field+" <= ?", cond.To)
	} else {
		return query
	}
}

// buildFloatCondition creates a clauses for float range filters, using BETWEEN only if required.
func buildFloatCondition(field string, cond *model.FloatRange, query sq.SelectBuilder) sq.SelectBuilder {
	if cond.From > 0.0 && cond.To > 0.0 {
		return query.Where(field+" BETWEEN ? AND ?", cond.From, cond.To)
	} else if cond.From > 0.0 && cond.To == 0.0 {
		return query.Where(field+" >= ?", cond.From)
	} else if cond.From == 0.0 && cond.To > 0.0 {
		return query.Where(field+" <= ?", cond.To)
	} else {
		return query
	}
}

// buildTimeCondition creates time range filters supporting absolute timestamps,
// relative time ranges (last6h, last24h, last7d, last30d), or open-ended ranges.
// Reminder: BETWEEN Queries are slower and dont use indices as frequently: Only use if both conditions required
func buildTimeCondition(field string, cond *config.TimeRange, query sq.SelectBuilder) sq.SelectBuilder {
	if cond.From != nil && cond.To != nil {
		return query.Where(field+" BETWEEN ? AND ?", cond.From.Unix(), cond.To.Unix())
	} else if cond.From != nil {
		return query.Where(field+" >= ?", cond.From.Unix())
	} else if cond.To != nil {
		return query.Where(field+" <= ?", cond.To.Unix())
	} else if cond.Range != "" {
		now := time.Now().Unix()
		var then int64
		switch cond.Range {
		case "last6h":
			then = now - (60 * 60 * 6)
		case "last24h":
			then = now - (60 * 60 * 24)
		case "last7d":
			then = now - (60 * 60 * 24 * 7)
		case "last30d":
			then = now - (60 * 60 * 24 * 30)
		default:
			cclog.Debugf("No known named timeRange: startTime.range = %s", cond.Range)
			return query
		}
		return query.Where(field+" >= ?", then)
	} else {
		return query
	}
}

// validMetricName guards metric/footprint names that are interpolated into the
// json_extract() path of footprint queries. SQLite treats double-quoted strings
// as string literals, so an unescaped name (e.g. containing a `"`) would allow
// SQL injection. Legitimate metric names only use these characters.
var validMetricName = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

// buildFloatJSONCondition creates a filter on a numeric field within the footprint JSON column, using BETWEEN only if required.
func buildFloatJSONCondition(jsonField string, cond *model.FloatRange, query sq.SelectBuilder) sq.SelectBuilder {
	if !validMetricName.MatchString(jsonField) {
		cclog.Warnf("buildFloatJSONCondition: rejecting invalid metric name %q", jsonField)
		return query.Where("0 = 1")
	}
	query = query.Where("JSON_VALID(footprint)")
	if cond.From > 0.0 && cond.To > 0.0 {
		return query.Where("JSON_EXTRACT(footprint, \"$."+jsonField+"\") BETWEEN ? AND ?", cond.From, cond.To)
	} else if cond.From > 0.0 && cond.To == 0.0 {
		return query.Where("JSON_EXTRACT(footprint, \"$."+jsonField+"\") >= ?", cond.From)
	} else if cond.From == 0.0 && cond.To > 0.0 {
		return query.Where("JSON_EXTRACT(footprint, \"$."+jsonField+"\") <= ?", cond.To)
	} else {
		return query
	}
}

// buildStringCondition creates filters for string fields supporting equality,
// inequality, prefix, suffix, substring, and IN list matching.
func buildStringCondition(field string, cond *model.StringInput, query sq.SelectBuilder) sq.SelectBuilder {
	if cond.Eq != nil {
		return query.Where(field+" = ?", *cond.Eq)
	}
	if cond.Neq != nil {
		return query.Where(field+" != ?", *cond.Neq)
	}
	if cond.StartsWith != nil {
		return query.Where(field+" LIKE ?", fmt.Sprint(*cond.StartsWith, "%"))
	}
	if cond.EndsWith != nil {
		return query.Where(field+" LIKE ?", fmt.Sprint("%", *cond.EndsWith))
	}
	if cond.Contains != nil {
		return query.Where(field+" LIKE ?", fmt.Sprint("%", *cond.Contains, "%"))
	}
	if cond.In != nil {
		queryElements := make([]string, len(cond.In))
		copy(queryElements, cond.In)
		return query.Where(sq.Or{sq.Eq{field: queryElements}})
	}
	return query
}

// buildMetaJSONCondition creates filters on fields within the meta_data JSON column.
func buildMetaJSONCondition(jsonField string, cond *model.StringInput, query sq.SelectBuilder) sq.SelectBuilder {
	query = query.Where("JSON_VALID(meta_data)")
	if cond.Eq != nil {
		return query.Where("JSON_EXTRACT(meta_data, \"$."+jsonField+"\") = ?", *cond.Eq)
	}
	if cond.Neq != nil {
		return query.Where("JSON_EXTRACT(meta_data, \"$."+jsonField+"\") != ?", *cond.Neq)
	}
	if cond.StartsWith != nil {
		return query.Where("JSON_EXTRACT(meta_data, \"$."+jsonField+"\") LIKE ?", fmt.Sprint(*cond.StartsWith, "%"))
	}
	if cond.EndsWith != nil {
		return query.Where("JSON_EXTRACT(meta_data, \"$."+jsonField+"\") LIKE ?", fmt.Sprint("%", *cond.EndsWith))
	}
	if cond.Contains != nil {
		return query.Where("JSON_EXTRACT(meta_data, \"$."+jsonField+"\") LIKE ?", fmt.Sprint("%", *cond.Contains, "%"))
	}
	return query
}

// buildResourceJSONCondition creates filters on fields within the resources JSON array column.
// Uses json_each to search within array elements.
func buildResourceJSONCondition(jsonField string, cond *model.StringInput, query sq.SelectBuilder) sq.SelectBuilder {
	query = query.Where("JSON_VALID(resources)")
	if cond.Eq != nil {
		return query.Where("EXISTS (SELECT 1 FROM json_each(job.resources) WHERE json_extract(value, \"$."+jsonField+"\") = ?)", *cond.Eq)
	}
	if cond.Neq != nil { // Currently Unused
		return query.Where("EXISTS (SELECT 1 FROM json_each(job.resources) WHERE json_extract(value, \"$."+jsonField+"\") != ?)", *cond.Neq)
	}
	if cond.StartsWith != nil { // Currently Unused
		return query.Where("EXISTS (SELECT 1 FROM json_each(job.resources) WHERE json_extract(value, \"$."+jsonField+"\")) LIKE ?)", fmt.Sprint(*cond.StartsWith, "%"))
	}
	if cond.EndsWith != nil { // Currently Unused
		return query.Where("EXISTS (SELECT 1 FROM json_each(job.resources) WHERE json_extract(value, \"$."+jsonField+"\") LIKE ?)", fmt.Sprint("%", *cond.EndsWith))
	}
	if cond.Contains != nil {
		return query.Where("EXISTS (SELECT 1 FROM json_each(job.resources) WHERE json_extract(value, \"$."+jsonField+"\") LIKE ?)", fmt.Sprint("%", *cond.Contains, "%"))
	}
	return query
}

var (
	matchFirstCap = regexp.MustCompile("(.)([A-Z][a-z]+)")
	matchAllCap   = regexp.MustCompile("([a-z0-9])([A-Z])")
)

// toSnakeCase converts camelCase strings to snake_case for SQL column names.
// Includes security checks to prevent SQL injection attempts.
// Panics if potentially dangerous characters are detected.
func toSnakeCase(str string) string {
	for _, c := range str {
		if c == '\'' || c == '\\' || c == '"' || c == ';' || c == '-' || c == ' ' {
			cclog.Panicf("toSnakeCase: potentially dangerous character detected in input: %q", str)
		}
	}

	snake := matchFirstCap.ReplaceAllString(str, "${1}_${2}")
	snake = matchAllCap.ReplaceAllString(snake, "${1}_${2}")
	return strings.ToLower(snake)
}
