// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.
package repository

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/ClusterCockpit/cc-lib/v2/schema"
	sq "github.com/Masterminds/squirrel"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// In testdata/job.db, mppi067h runs jobs only in project caph and iwi5056h only
// in project iwi5. A manager of caph may therefore resolve mppi067h, but not
// iwi5056h.
const (
	scopeInUser      = "mppi067h"
	scopeInName      = "Alice Inscope"
	scopeInProject   = "caph"
	scopeForeignUser = "iwi5056h"
	scopeForeignName = "Bob Foreign"
	scopeForeignProj = "iwi5"
)

func setupUserScope(t *testing.T) *JobRepository {
	t.Helper()
	r := setup(t)
	ur := GetUserRepository()
	for _, u := range []*schema.User{
		{Username: scopeInUser, Name: scopeInName, Email: "alice@example.com", Roles: []string{"user"}, AuthSource: schema.AuthViaToken},
		{Username: scopeForeignUser, Name: scopeForeignName, Email: "bob@example.com", Roles: []string{"user"}, AuthSource: schema.AuthViaToken},
		{Username: "mgr1", Name: "Manny Manager", Roles: []string{"user", "manager"}, Projects: []string{scopeInProject}, AuthSource: schema.AuthViaToken},
	} {
		require.NoError(t, ur.AddUser(u))
	}
	return r
}

func scopeManager() *schema.User {
	return &schema.User{Username: "mgr1", Roles: []string{"user", "manager"}, Projects: []string{scopeInProject}}
}

func ctxWith(user *schema.User) context.Context {
	return context.WithValue(context.Background(), ContextUserKey, user)
}

func TestFetchUserInCtxScope(t *testing.T) {
	_ = setupUserScope(t)
	ur := GetUserRepository()

	t.Run("manager resolves a user with jobs in a managed project", func(t *testing.T) {
		u, err := ur.FetchUserInCtx(ctxWith(scopeManager()), scopeInUser)
		require.NoError(t, err)
		require.NotNil(t, u)
		assert.Equal(t, scopeInName, u.Name)
		assert.Equal(t, "alice@example.com", u.Email)
	})

	t.Run("manager gets nothing for a user outside the managed projects", func(t *testing.T) {
		u, err := ur.FetchUserInCtx(ctxWith(scopeManager()), scopeForeignUser)
		require.NoError(t, err)
		assert.Nil(t, u)
	})

	t.Run("manager resolves themself", func(t *testing.T) {
		u, err := ur.FetchUserInCtx(ctxWith(scopeManager()), "mgr1")
		require.NoError(t, err)
		require.NotNil(t, u)
		assert.Equal(t, "Manny Manager", u.Name)
	})

	t.Run("manager without projects resolves only themself", func(t *testing.T) {
		me := &schema.User{Username: "mgr1", Roles: []string{"user", "manager"}}
		u, err := ur.FetchUserInCtx(ctxWith(me), scopeInUser)
		require.NoError(t, err)
		assert.Nil(t, u)
	})

	for _, role := range []string{"admin", "support"} {
		t.Run(role+" resolves any user", func(t *testing.T) {
			me := &schema.User{Username: "staff", Roles: []string{role}}
			for _, name := range []string{scopeInUser, scopeForeignUser} {
				u, err := ur.FetchUserInCtx(ctxWith(me), name)
				require.NoError(t, err)
				require.NotNil(t, u, name)
			}
		})
	}

	t.Run("plain user may not resolve another user", func(t *testing.T) {
		me := &schema.User{Username: scopeInUser, Roles: []string{"user"}}
		u, err := ur.FetchUserInCtx(ctxWith(me), scopeForeignUser)
		assert.Error(t, err)
		assert.Nil(t, u)
	})
}

func TestFindColumnValueScope(t *testing.T) {
	r := setupUserScope(t)
	mgr := scopeManager()
	admin := &schema.User{Username: "staff", Roles: []string{"admin"}}

	lookups := []struct {
		name                                 string
		table, selectCol, whereCol, inTerm   string
		foreignTerm, inResult, foreignResult string
		isLike                               bool
	}{
		{"real name to username", "hpc_user", "username", "name", "Alice", "Bob", scopeInUser, scopeForeignUser, true},
		{"username in job table", "job", "hpc_user", "hpc_user", scopeInUser, scopeForeignUser, scopeInUser, scopeForeignUser, false},
		{"project in job table", "job", "project", "project", scopeInProject, scopeForeignProj, scopeInProject, scopeForeignProj, false},
	}

	for _, l := range lookups {
		t.Run("manager: "+l.name, func(t *testing.T) {
			got, err := r.FindColumnValue(mgr, l.inTerm, l.table, l.selectCol, l.whereCol, l.isLike)
			require.NoError(t, err)
			assert.Equal(t, l.inResult, got)

			got, err = r.FindColumnValue(mgr, l.foreignTerm, l.table, l.selectCol, l.whereCol, l.isLike)
			assert.ErrorIs(t, err, ErrNotFound)
			assert.Empty(t, got)
		})

		t.Run("admin: "+l.name, func(t *testing.T) {
			got, err := r.FindColumnValue(admin, l.foreignTerm, l.table, l.selectCol, l.whereCol, l.isLike)
			require.NoError(t, err)
			assert.Equal(t, l.foreignResult, got)
		})
	}

	t.Run("manager lookup on another table is refused", func(t *testing.T) {
		_, err := r.FindColumnValue(mgr, "x", "tag", "tag_name", "tag_name", false)
		assert.ErrorIs(t, err, ErrForbidden)
	})

	t.Run("FindColumnValues: manager gets only in-scope names", func(t *testing.T) {
		// "n" matches "Alice Inscope", "Bob Foreign" and "Manny Manager"
		got, err := r.FindColumnValues(mgr, "n", "hpc_user", "username", "name")
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{scopeInUser, "mgr1"}, got)
	})

	t.Run("FindColumnValues: admin gets every match", func(t *testing.T) {
		got, err := r.FindColumnValues(admin, "n", "hpc_user", "username", "name")
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{scopeInUser, scopeForeignUser, "mgr1"}, got)
	})
}

// A manager's own jobs are in scope as well. iwi5056h runs jobs only in iwi5;
// as a manager of caph it may look up itself, iwi5 and caph's users, but neither
// iwi5's other users nor an unrelated project.
func TestFindColumnValueScopeOwnJobs(t *testing.T) {
	r := setup(t)
	const me, myProject, coworker, unrelated = "iwi5056h", "iwi5", "iwi5045h", "iwal"
	caph := []string{scopeInProject}

	tests := []struct {
		name         string
		projects     []string
		column, term string
		found        bool
	}{
		{"self", caph, "hpc_user", me, true},
		{"own project", caph, "project", myProject, true},
		{"user of a managed project", caph, "hpc_user", scopeInUser, true},
		{"managed project", caph, "project", scopeInProject, true},
		{"co-worker in an own, unmanaged project", caph, "hpc_user", coworker, false},
		{"unrelated project", caph, "project", unrelated, false},
		{"no projects: self", nil, "hpc_user", me, true},
		{"no projects: own project", nil, "project", myProject, true},
		{"no projects: another user", nil, "hpc_user", scopeInUser, false},
		{"no projects: another project", nil, "project", scopeInProject, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mgr := &schema.User{Username: me, Roles: []string{"user", "manager"}, Projects: tc.projects}
			got, err := r.FindColumnValue(mgr, tc.term, "job", tc.column, tc.column, false)
			if tc.found {
				require.NoError(t, err)
				assert.Equal(t, tc.term, got)
			} else {
				assert.ErrorIs(t, err, ErrNotFound)
				assert.Empty(t, got)
			}
		})
	}
}

// Exact job lookups decide SecurityCheckWithUser's OR in Go
// (scopeExactColumnLookup). They must answer exactly what the plain
// SecurityCheckWithUser query answers, for every user and project in the fixture.
func TestFindColumnValueExactMatchesSecurityCheck(t *testing.T) {
	r := setup(t)
	managers := []*schema.User{
		{Username: "mgr1", Roles: []string{"user", "manager"}, Projects: []string{scopeInProject}},
		{Username: scopeForeignUser, Roles: []string{"user", "manager"}, Projects: []string{scopeInProject}},
		{Username: scopeForeignUser, Roles: []string{"user", "manager"}, Projects: []string{scopeInProject, scopeForeignProj, "iwal"}},
		{Username: scopeForeignUser, Roles: []string{"user", "manager"}},
	}

	for _, column := range []string{"hpc_user", "project"} {
		var values []string
		require.NoError(t, r.DB.Select(&values, "SELECT DISTINCT "+column+" FROM job WHERE "+column+" IS NOT NULL"))
		require.NotEmpty(t, values)
		values = append(values, "nobody")

		for _, mgr := range managers {
			for _, v := range values {
				ref, err := SecurityCheckWithUser(mgr, sq.Select("job."+column).Distinct().From("job").Where("job."+column+" = ?", v))
				require.NoError(t, err)
				query, args, err := ref.ToSql()
				require.NoError(t, err)
				var want string
				if err := r.DB.QueryRow(query, args...).Scan(&want); err != nil {
					require.ErrorIs(t, err, sql.ErrNoRows)
				}

				got, err := r.FindColumnValue(mgr, v, "job", column, column, false)
				msg := column + "=" + v + " for " + mgr.Username + " managing " + fmt.Sprint(mgr.Projects)
				if want == "" {
					assert.ErrorIs(t, err, ErrNotFound, msg)
				} else {
					assert.NoError(t, err, msg)
				}
				assert.Equal(t, want, got, msg)
			}
		}
	}
}
