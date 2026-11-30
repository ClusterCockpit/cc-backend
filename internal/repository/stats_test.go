// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package repository

import (
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	"github.com/ClusterCockpit/cc-backend/internal/graph/model"
	"github.com/ClusterCockpit/cc-lib/v2/schema"
)

func TestBuildJobStatsQuery(t *testing.T) {
	r := setup(t)
	q := r.buildStatsQuery(nil, "USER", 300, nil)

	sql, _, err := q.ToSql()
	noErr(t, err)

	fmt.Printf("SQL: %s\n", sql)
}

func TestJobStats(t *testing.T) {
	r := setup(t)

	var expectedCount int
	err := r.DB.QueryRow(`SELECT COUNT(*) FROM job`).Scan(&expectedCount)
	noErr(t, err)

	stats, err := r.JobsStats(getContext(t), []*model.JobFilter{}, nil)
	noErr(t, err)

	if stats[0].TotalJobs != expectedCount {
		t.Fatalf("Want %d, Got %d", expectedCount, stats[0].TotalJobs)
	}
}

// TestJobsStatsDistinctNodes checks that totalNodes counts distinct nodes: jobs sharing a
// node count it once per group, and ungrouped stats count it once overall.
func TestJobsStatsDistinctNodes(t *testing.T) {
	r := setup(t)
	ctx := getContext(t)
	cluster := "distinctnodestest" // not in the fixture DB, so only the jobs below match

	var dbIDs []string
	insert := func(jobID int64, user, shared string, hosts ...string) {
		t.Helper()
		job := createTestJob(jobID, cluster)
		job.User = user
		job.Shared = shared
		job.NumNodes = int32(len(hosts))
		job.Resources = make([]*schema.Resource, 0, len(hosts))
		for _, h := range hosts {
			job.Resources = append(job.Resources, &schema.Resource{Hostname: h, HWThreads: []int{0, 1, 2, 3}})
		}
		job.RawResources, _ = json.Marshal(job.Resources)
		job.RawFootprint, _ = json.Marshal(job.Footprint)
		job.RawMetaData, _ = json.Marshal(job.MetaData)
		id, err := r.InsertJobDirect(job)
		noErr(t, err)
		dbIDs = append(dbIDs, strconv.FormatInt(id, 10))
	}

	// Three shared jobs of userA and one of userB on n1, one exclusive two-node job of userC.
	insert(990001, "userA", "multi_user", "n1")
	insert(990002, "userA", "multi_user", "n1")
	insert(990003, "userA", "multi_user", "n1")
	insert(990004, "userB", "multi_user", "n1")
	insert(990005, "userC", "none", "n2", "n3")

	clusterFilter := &model.JobFilter{Cluster: &model.StringInput{Eq: &cluster}}
	runningFilter := &model.JobFilter{State: []schema.JobState{schema.JobStateRunning}}
	filters := []*model.JobFilter{clusterFilter, runningFilter}
	groupByUser := model.AggregateUser

	wantPerUser := map[string]int{"userA": 1, "userB": 1, "userC": 2}
	checkPerUser := func(t *testing.T, stats []*model.JobsStatistics) {
		t.Helper()
		if len(stats) != len(wantPerUser) {
			t.Fatalf("want %d groups, got %d", len(wantPerUser), len(stats))
		}
		for _, s := range stats {
			if s.TotalNodes != wantPerUser[s.ID] {
				t.Errorf("user %s: want totalNodes %d, got %d", s.ID, wantPerUser[s.ID], s.TotalNodes)
			}
		}
	}

	t.Run("grouped by user", func(t *testing.T) {
		stats, err := r.JobsStatsGrouped(ctx, filters, nil, nil, &groupByUser, map[string]bool{"totalNodes": true})
		noErr(t, err)
		checkPerUser(t, stats)
	})

	t.Run("ungrouped", func(t *testing.T) {
		stats, err := r.JobsStats(ctx, filters, map[string]bool{"totalNodes": true, "totalCores": true, "totalAccs": true})
		noErr(t, err)
		if stats[0].TotalNodes != 3 {
			t.Errorf("want totalNodes 3, got %d", stats[0].TotalNodes)
		}
		if stats[0].TotalCores != 20 {
			t.Errorf("want totalCores 20, got %d", stats[0].TotalCores)
		}
	})

	t.Run("sorted and paged by totalNodes", func(t *testing.T) {
		sortBy := model.SortByAggregateTotalnodes
		page := &model.PageRequest{ItemsPerPage: 1, Page: 1}
		stats, err := r.JobsStatsGrouped(ctx, filters, page, &sortBy, &groupByUser, map[string]bool{"totalJobs": true})
		noErr(t, err)
		if len(stats) != 1 || stats[0].ID != "userC" || stats[0].TotalNodes != 2 {
			t.Fatalf("want [userC with 2 nodes], got %+v", stats)
		}
	})

	t.Run("node filter", func(t *testing.T) {
		host := "n1"
		nodeFilter := &model.JobFilter{Node: &model.StringInput{Eq: &host}}
		stats, err := r.JobsStats(ctx, append(filters, nodeFilter), map[string]bool{"totalNodes": true})
		noErr(t, err)
		if stats[0].TotalJobs != 4 || stats[0].TotalNodes != 1 {
			t.Errorf("want 4 jobs on 1 node, got %d jobs on %d nodes", stats[0].TotalJobs, stats[0].TotalNodes)
		}
	})

	t.Run("long dbId list", func(t *testing.T) {
		// More than maxInlineDbIDs ids switch the filter to json_each(?), next to json_each(job.resources).
		ids := append([]string{}, dbIDs...)
		for i := len(ids); i <= maxInlineDbIDs; i++ {
			ids = append(ids, strconv.Itoa(900000000+i))
		}
		stats, err := r.JobsStatsGrouped(ctx, append(filters, &model.JobFilter{DbID: ids}), nil, nil, &groupByUser, nil)
		noErr(t, err)
		checkPerUser(t, stats)
	})
}
