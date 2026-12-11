// Copyright (C) NHR@FAU, University Erlangen-Nuremberg.
// All rights reserved. This file is part of cc-backend.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package graph

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobsStatisticsRejectsNonPositiveMetricBins(t *testing.T) {
	f := setupGraphFootprint(t)
	c := graphqlClient(f)

	var resp struct {
		JobsStatistics []struct{ TotalJobs int }
	}
	err := c.Post(`{ jobsStatistics(metrics: ["flops_any"], numMetricBins: 0) { histMetrics { metric } } }`, &resp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "numMetricBins must be positive")

	// Without histMetrics the argument is unused and not checked.
	require.NoError(t, c.Post(`{ jobsStatistics(numMetricBins: 0) { totalJobs } }`, &resp))
	require.Len(t, resp.JobsStatistics, 1)
}
