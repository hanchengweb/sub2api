package handler

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 用户侧的模型统计：上线前按线路名记过账的 H3 用量并进 MiniMax-H3 一行，不出现线路名。
func TestUserModelStatsMergeH3LineNamesIntoMiniMaxH3(t *testing.T) {
	stats := []usagestats.ModelStat{
		{Model: service.H3LineMetasoModel, Requests: 2, InputTokens: 1, OutputTokens: 2, CacheCreationTokens: 3, CacheReadTokens: 4, TotalTokens: 10, Cost: 1.5, ActualCost: 1.0},
		{Model: "kling-v3", Requests: 7, TotalTokens: 70, Cost: 7, ActualCost: 7},
		{Model: service.CompShareH3Model, Requests: 5, TotalTokens: 50, Cost: 5, ActualCost: 4},
		{Model: service.H3LineCompShareModel, Requests: 1, TotalTokens: 1, Cost: 0.5, ActualCost: 0.5},
	}

	got := userModelStatsFromUsageStats(stats)

	require.Len(t, got, 2)
	require.Equal(t, service.CompShareH3Model, got[0].Model)
	require.EqualValues(t, 8, got[0].Requests)
	require.EqualValues(t, 61, got[0].TotalTokens)
	require.EqualValues(t, 1, got[0].InputTokens)
	require.EqualValues(t, 2, got[0].OutputTokens)
	require.EqualValues(t, 3, got[0].CacheCreationTokens)
	require.EqualValues(t, 4, got[0].CacheReadTokens)
	require.InDelta(t, 7.0, got[0].Cost, 1e-9)
	require.InDelta(t, 5.5, got[0].ActualCost, 1e-9)
	require.Equal(t, "kling-v3", got[1].Model)
	require.EqualValues(t, 7, got[1].Requests)
}
