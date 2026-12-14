// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package repository

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ClusterCockpit/cc-backend/internal/graph/model"
	"github.com/ClusterCockpit/cc-backend/pkg/archive"
	"github.com/ClusterCockpit/cc-lib/v2/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestAddHistogramsSelection(t *testing.T) {
	r := setup(t)
	bins := "1h"

	stat, err := r.AddHistograms(getContext(t), []*model.JobFilter{}, &model.JobsStatistics{}, &bins,
		HistogramSelection{Duration: true, NumNodes: true})
	require.NoError(t, err)
	assert.NotEmpty(t, stat.HistDuration)
	assert.NotEmpty(t, stat.HistNumNodes)
	assert.Nil(t, stat.HistNumCores, "not selected, not computed")
	assert.Nil(t, stat.HistNumAccs, "not selected, not computed")
}

const histCluster = "histcluster"

// histPeaks are the configured peaks of histCluster's metrics, by footprint key.
var histPeaks = map[string]float64{"flops_any_avg": 1000, "mem_bw_max": 100}

// setupMetricHistograms adds histCluster with two footprint metrics and finished
// jobs whose persisted footprints cover the binning edge cases.
func setupMetricHistograms(t *testing.T) *JobRepository {
	t.Helper()
	r := setup(t)
	saved := archive.Clusters
	t.Cleanup(func() { archive.Clusters = saved })
	archive.Clusters = []*schema.Cluster{{
		Name: histCluster,
		MetricConfig: []*schema.MetricConfig{
			{Metric: schema.Metric{Name: "flops_any", Peak: 1000, Unit: schema.Unit{Prefix: "G", Base: "F/s"}}, Footprint: "avg"},
			{Metric: schema.Metric{Name: "mem_bw", Peak: 100, Unit: schema.Unit{Prefix: "G", Base: "B/s"}}, Footprint: "max"},
		},
	}}

	footprints := []string{
		`{"flops_any_avg": 0, "mem_bw_max": 99.5}`,   // first bin; last bin
		`{"flops_any_avg": 150, "mem_bw_max": 5}`,    // second bin; first bin
		`{"flops_any_avg": 1000}`,                    // equal to the peak: last bin
		`{"flops_any_avg": 1500}`,                    // above the peak: not counted
		`{"flops_any_avg": "n/a", "mem_bw_max": 50}`, // JSON text: not counted; sixth bin
		`null`, // no footprint
	}
	for i, fp := range footprints {
		job := &schema.Job{
			JobID: int64(770000 + i), User: "histuser", Project: "p", Cluster: histCluster, SubCluster: "main",
			Partition: "batch", NumNodes: 1, NumHWThreads: 4, Shared: "none", SMT: 1, Walltime: 86400,
			MonitoringStatus: schema.MonitoringStatusArchivingSuccessful, State: schema.JobStateCompleted,
			StartTime: time.Now().Add(-2 * time.Hour).Unix(), Duration: 3600,
			Resources: []*schema.Resource{{Hostname: fmt.Sprintf("hn%d", i)}},
		}
		job.RawResources, _ = json.Marshal(job.Resources)
		job.RawFootprint, job.RawEnergyFootprint, job.RawMetaData = []byte(fp), []byte("null"), []byte("{}")
		_, err := r.InsertJobDirect(job)
		require.NoError(t, err)
	}
	return r
}

func histClusterFilter() []*model.JobFilter {
	c := histCluster
	return []*model.JobFilter{{Cluster: &model.StringInput{Eq: &c}}}
}

func histCounts(h *model.MetricHistoPoints) []int {
	counts := make([]int, 0, len(h.Data))
	for _, p := range h.Data {
		counts = append(counts, p.Count)
	}
	return counts
}

// sqlBinCounts bins a footprint key of histCluster's jobs with the per-metric SQL
// expression that jobsMetricStatisticsHistograms replaced.
func sqlBinCounts(t *testing.T, r *JobRepository, key string, peak float64, bins int) []int {
	t.Helper()
	q := fmt.Sprintf(`SELECT CAST(((CASE WHEN v = %[1]f THEN %[1]f * 0.999999999 ELSE v END) / %[1]f) * %[2]d AS INTEGER) + 1 AS bin, count(*)
		FROM (SELECT json_extract(footprint, '$.%[3]s') AS v FROM job WHERE cluster = ? AND JSON_VALID(footprint))
		WHERE v IS NOT NULL AND v <= %[1]f GROUP BY bin`, peak, bins, key)
	rows, err := r.DB.Query(q, histCluster)
	require.NoError(t, err)
	defer rows.Close()

	counts := make([]int, bins)
	for rows.Next() {
		var bin, n int
		require.NoError(t, rows.Scan(&bin, &n))
		if bin >= 1 && bin <= bins {
			counts[bin-1] = n
		}
	}
	require.NoError(t, rows.Err())
	return counts
}

func TestMetricHistogramsFinishedJobs(t *testing.T) {
	r := setupMetricHistograms(t)
	bins := 10

	stat, err := r.AddMetricHistograms(getContext(t), histClusterFilter(), []string{"flops_any", "mem_bw"},
		&model.JobsStatistics{}, &bins)
	require.NoError(t, err)
	require.Len(t, stat.HistMetrics, 2)

	flops, mem := stat.HistMetrics[0], stat.HistMetrics[1]
	assert.Equal(t, "flops_any", flops.Metric)
	assert.Equal(t, "GF/s", flops.Unit)
	require.NotNil(t, flops.Stat)
	assert.Equal(t, "avg", *flops.Stat)
	assert.Equal(t, []int{1, 1, 0, 0, 0, 0, 0, 0, 0, 1}, histCounts(flops))
	require.Len(t, flops.Data, bins)
	assert.Equal(t, 100, *flops.Data[1].Min)
	assert.Equal(t, 200, *flops.Data[1].Max)

	assert.Equal(t, "mem_bw", mem.Metric)
	require.NotNil(t, mem.Stat)
	assert.Equal(t, "max", *mem.Stat)
	assert.Equal(t, []int{1, 0, 0, 0, 0, 1, 0, 0, 0, 1}, histCounts(mem))

	for _, h := range stat.HistMetrics {
		key := h.Metric + "_" + *h.Stat
		assert.Equal(t, sqlBinCounts(t, r, key, histPeaks[key], bins), histCounts(h), "same bins as the SQL binning (%s)", key)
	}
}

func TestMetricHistogramsEdgeCases(t *testing.T) {
	r := setupMetricHistograms(t)
	ctx := getContext(t)
	bins := 10

	// A cluster filter without eq takes the largest configured peak (main
	// dereferenced Cluster.Eq without a nil check).
	prefix := "histclus"
	stat, err := r.AddMetricHistograms(ctx, []*model.JobFilter{{Cluster: &model.StringInput{StartsWith: &prefix}}},
		[]string{"flops_any"}, &model.JobsStatistics{}, &bins)
	require.NoError(t, err)
	require.Len(t, stat.HistMetrics, 1)
	assert.Equal(t, []int{1, 1, 0, 0, 0, 0, 0, 0, 0, 1}, histCounts(stat.HistMetrics[0]))

	// A metric the filtered cluster does not configure has no peak and bins
	// nothing (main dereferenced the missing metric config).
	stat, err = r.AddMetricHistograms(ctx, histClusterFilter(), []string{"cpu_load"}, &model.JobsStatistics{}, &bins)
	require.NoError(t, err)
	require.Len(t, stat.HistMetrics, 1)
	assert.Equal(t, make([]int, bins), histCounts(stat.HistMetrics[0]))

	// An invalid metric name is skipped, the other metrics are still binned.
	stat, err = r.AddMetricHistograms(ctx, histClusterFilter(), []string{`flops_any_avg") OR 1=1 --`, "mem_bw"},
		&model.JobsStatistics{}, &bins)
	require.NoError(t, err)
	require.Len(t, stat.HistMetrics, 1)
	assert.Equal(t, "mem_bw", stat.HistMetrics[0].Metric)

	// A non-positive bin count is an error, not a panic.
	zero := 0
	_, err = r.jobsMetricStatisticsHistograms(ctx, []string{"flops_any"}, histClusterFilter(), &zero)
	assert.Error(t, err)
}
