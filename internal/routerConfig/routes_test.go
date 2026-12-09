// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.
package routerConfig

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/ClusterCockpit/cc-backend/internal/repository"
	"github.com/ClusterCockpit/cc-backend/web"
	"github.com/ClusterCockpit/cc-lib/v2/schema"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupSearchDB(t *testing.T) {
	t.Helper()
	require.NoError(t, repository.ResetConnection())
	dbfile := filepath.Join(t.TempDir(), "job.db")
	require.NoError(t, repository.MigrateDB(dbfile))
	repository.Connect(dbfile)
	t.Cleanup(func() { repository.ResetConnection() })

	ur := repository.GetUserRepository()
	for _, u := range []*schema.User{
		{Username: "alice1", Name: "Alice Example", Roles: []string{"user"}, AuthSource: schema.AuthViaToken},
		{Username: "al+ice2", Name: "Alice Other", Roles: []string{"user"}, AuthSource: schema.AuthViaToken},
		{Username: "bob1", Name: "Bob Example", Roles: []string{"user"}, AuthSource: schema.AuthViaToken},
	} {
		require.NoError(t, ur.AddUser(u))
	}
}

func searchAs(user *schema.User, searchID string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/search?searchId="+url.QueryEscape(searchID), nil)
	r = r.WithContext(context.WithValue(r.Context(), repository.ContextUserKey, user))
	rw := httptest.NewRecorder()
	HandleSearchBar(rw, r, web.Build{})
	return rw
}

func TestHandleSearchBarNameSearch(t *testing.T) {
	setupSearchDB(t)
	admin := &schema.User{Username: "staff", Roles: []string{"admin"}}

	t.Run("redirects to every matching user, escaped", func(t *testing.T) {
		rw := searchAs(admin, "name:Alice")
		require.Equal(t, http.StatusFound, rw.Code)

		loc, err := url.Parse(rw.Header().Get("Location"))
		require.NoError(t, err)
		assert.Equal(t, "/monitoring/users/", loc.Path)
		assert.ElementsMatch(t, []string{"alice1", "al+ice2"}, loc.Query()["user"])
		assert.Equal(t, "last30d", loc.Query().Get("startTime"))
	})

	t.Run("no match redirects temporarily", func(t *testing.T) {
		rw := searchAs(admin, "name:Nobody")
		require.Equal(t, http.StatusFound, rw.Code)
		assert.Contains(t, rw.Header().Get("Location"), "user=NoUserNameFound")
	})

	t.Run("empty term does not list every user", func(t *testing.T) {
		rw := searchAs(admin, "name: ")
		assert.Empty(t, rw.Header().Get("Location"))
		assert.Contains(t, rw.Body.String(), "Empty search")
	})

	t.Run("plain user is refused", func(t *testing.T) {
		rw := searchAs(&schema.User{Username: "alice1", Roles: []string{"user"}}, "name:Alice")
		assert.Empty(t, rw.Header().Get("Location"))
		assert.Contains(t, rw.Body.String(), "Missing Access Rights")
	})
}
