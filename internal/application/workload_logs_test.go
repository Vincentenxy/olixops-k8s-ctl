package application

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMergeWorkloadLogLinesRetainsNewestWithinBudget(t *testing.T) {
	old := strings.Repeat("2026-12-07T02:00:00Z "+strings.Repeat("x", 500)+"\n", 64)
	results := make([]workloadLogResult, 10)
	for i := range results {
		results[i] = workloadLogResult{
			source: WorkloadLogSource{Pod: "web-0", Container: "app"},
			text:   old,
		}
	}
	results[0].text += "2026-12-07T02:00:01Z newest\n"

	merged, truncated := mergeWorkloadLogLines(results, maxWorkloadLogBytes)
	require.True(t, truncated)
	require.LessOrEqual(t, len(merged), maxWorkloadLogBytes)
	require.True(t, strings.HasPrefix(merged, "2026-12-07T02:00:00Z [web-0/app] "))
	require.True(t, strings.HasSuffix(merged, "2026-12-07T02:00:01Z [web-0/app] newest\n"))
}
