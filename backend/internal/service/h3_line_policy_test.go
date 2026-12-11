//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// h3PolicyFakeRepo 是内存版 settings 表：整条值比较后写入，读写次数可数，读可以注入失败。
type h3PolicyFakeRepo struct {
	mu      sync.Mutex
	values  map[string]string
	reads   atomic.Int64
	failGet atomic.Bool
}

func newH3PolicyFakeRepo() *h3PolicyFakeRepo { return &h3PolicyFakeRepo{values: map[string]string{}} }

func (r *h3PolicyFakeRepo) Get(ctx context.Context, key string) (*Setting, error) {
	value, err := r.GetValue(ctx, key)
	if err != nil {
		return nil, err
	}
	return &Setting{Key: key, Value: value}, nil
}

func (r *h3PolicyFakeRepo) GetValue(_ context.Context, key string) (string, error) {
	r.reads.Add(1)
	if r.failGet.Load() {
		return "", errors.New("database is down")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	value, ok := r.values[key]
	if !ok {
		return "", ErrSettingNotFound
	}
	return value, nil
}

func (r *h3PolicyFakeRepo) Set(_ context.Context, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values[key] = value
	return nil
}
func (r *h3PolicyFakeRepo) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (r *h3PolicyFakeRepo) SetMultiple(context.Context, map[string]string) error { return nil }
func (r *h3PolicyFakeRepo) GetAll(context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}
func (r *h3PolicyFakeRepo) Delete(_ context.Context, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.values, key)
	return nil
}

func (r *h3PolicyFakeRepo) CompareAndSwapValue(_ context.Context, key string, expected *string, next string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, exists := r.values[key]
	if expected == nil && exists || expected != nil && (!exists || current != *expected) {
		return false, nil
	}
	r.values[key] = next
	return true, nil
}

func TestParseH3LinePolicyTreatsEverythingBrokenAsAuto(t *testing.T) {
	for name, raw := range map[string]string{
		"empty":        "",
		"blank":        "   ",
		"not json":     `{"line":`,
		"unknown line": `{"line":"nowhere","version":4}`,
		"wrong type":   `{"line":3}`,
		"array":        `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, H3PolicyAuto, parseH3LinePolicy(raw).Line)
		})
	}
	// 线路不合法时版本号尽量保留，之后的切换不会让版本倒退。
	require.Equal(t, 4, parseH3LinePolicy(`{"line":"nowhere","version":4}`).Version)
	require.Equal(t, 0, parseH3LinePolicy(`{"line":"metaso","version":-3}`).Version)
	require.Equal(t, H3PolicyMetaso, parseH3LinePolicy(`{"line":" METASO ","version":2}`).Line)
	require.Equal(t, H3LineMetasoModel, parseH3LinePolicy(`{"line":"metaso"}`).LineModel())
	require.Equal(t, "", parseH3LinePolicy(`{"line":"auto"}`).LineModel())
}

func TestH3LinePolicyIsCachedForAShortTimeAndWritesInvalidateIt(t *testing.T) {
	repo := newH3PolicyFakeRepo()
	repo.values[SettingKeyH3LinePolicy] = `{"line":"metaso","version":1}`
	settings := NewSettingService(repo, &config.Config{})
	ctx := context.Background()

	for i := 0; i < 50; i++ {
		require.Equal(t, H3PolicyMetaso, settings.H3LinePolicy(ctx).Line)
	}
	require.EqualValues(t, 1, repo.reads.Load(), "the hot path reads the database once per cache period")

	// 本实例写入后立刻读到新值。
	policy, raw, err := settings.ReadH3LinePolicyFresh(ctx)
	require.NoError(t, err)
	swapped, err := settings.WriteH3LinePolicy(ctx, raw, H3LinePolicy{Line: H3PolicyCompShare, Version: policy.Version + 1})
	require.NoError(t, err)
	require.True(t, swapped)
	require.Equal(t, H3PolicyCompShare, settings.H3LinePolicy(ctx).Line)
	require.Equal(t, 2, settings.H3LinePolicy(ctx).Version)
}

func TestH3LinePolicyKeepsThePreviousValueWhenTheDatabaseFails(t *testing.T) {
	repo := newH3PolicyFakeRepo()
	repo.values[SettingKeyH3LinePolicy] = `{"line":"metaso","version":1}`
	settings := NewSettingService(repo, &config.Config{})
	ctx := context.Background()
	require.Equal(t, H3PolicyMetaso, settings.H3LinePolicy(ctx).Line)

	// 缓存到期、库又读不了：沿用上一次读到的值，瞬时抖动不会让新任务悄悄改走另一条线路。
	repo.failGet.Store(true)
	settings.h3LinePolicyCache.Store(&cachedH3LinePolicy{value: H3LinePolicy{Line: H3PolicyMetaso, Version: 1}, expiresAt: 1})
	require.Equal(t, H3PolicyMetaso, settings.H3LinePolicy(ctx).Line)

	// 冷启动就读不了：回落 auto（旧名行为），库恢复后读到真实值。
	cold := NewSettingService(repo, &config.Config{})
	require.Equal(t, H3PolicyAuto, cold.H3LinePolicy(ctx).Line)
	repo.failGet.Store(false)
	cold.InvalidateH3LinePolicyCache()
	require.Equal(t, H3PolicyMetaso, cold.H3LinePolicy(ctx).Line)
}

func TestWriteH3LinePolicyIsCompareAndSwap(t *testing.T) {
	repo := newH3PolicyFakeRepo()
	settings := NewSettingService(repo, &config.Config{})
	ctx := context.Background()

	// 行不存在：expected=nil 才能写；写完再用 nil 写会失败。
	ok, err := settings.WriteH3LinePolicy(ctx, nil, H3LinePolicy{Line: H3PolicyMetaso, Version: 1})
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = settings.WriteH3LinePolicy(ctx, nil, H3LinePolicy{Line: H3PolicyCompShare, Version: 1})
	require.NoError(t, err)
	require.False(t, ok, "the row now exists")

	// 两个写入者拿着同一个基准同时写：只有一个成功。
	_, raw, err := settings.ReadH3LinePolicyFresh(ctx)
	require.NoError(t, err)
	var wg sync.WaitGroup
	var wins atomic.Int64
	start := make(chan struct{})
	for _, line := range []string{H3PolicyCompShare, H3PolicyAuto, H3PolicyMetaso, H3PolicyCompShare} {
		wg.Add(1)
		go func(line string) {
			defer wg.Done()
			<-start
			swapped, err := settings.WriteH3LinePolicy(ctx, raw, H3LinePolicy{Line: line, Version: 2})
			require.NoError(t, err)
			if swapped {
				wins.Add(1)
			}
		}(line)
	}
	close(start)
	wg.Wait()
	require.EqualValues(t, 1, wins.Load())

	// 写进去的是带版本的 JSON。
	var stored H3LinePolicy
	require.NoError(t, json.Unmarshal([]byte(repo.values[SettingKeyH3LinePolicy]), &stored))
	require.Equal(t, 2, stored.Version)
}

func TestWriteH3LinePolicyRefusesAnUnguardedStore(t *testing.T) {
	type plainRepo struct{ SettingRepository }
	settings := NewSettingService(plainRepo{newH3PolicyFakeRepo()}, &config.Config{})

	ok, err := settings.WriteH3LinePolicy(context.Background(), nil, H3LinePolicy{Line: H3PolicyMetaso, Version: 1})

	require.False(t, ok)
	require.ErrorIs(t, err, ErrH3LinePolicyCASUnsupported)
}

// 能力接口：按当前策略给出规格；自动是两条线路的并集；响应里没有线路名与厂商名。
func TestH3VideoCapabilitiesFollowThePolicyAndNeverNameALine(t *testing.T) {
	for _, tc := range []struct {
		policy      string
		resolutions []string
		maxDuration int
		maxImages   *int
		audio       bool
		adaptive    bool
	}{
		{"compshare", []string{"480P", "768P", "1080P", "2K", "4K"}, 30, nil, true, true},
		{"metaso", []string{"480P", "768P", "1080P", "2K"}, 15, intPtr(5), false, false},
		{"auto", []string{"480P", "768P", "1080P", "2K", "4K"}, 30, nil, true, true},
		{"", []string{"480P", "768P", "1080P", "2K", "4K"}, 30, nil, true, true},
	} {
		t.Run("policy "+tc.policy, func(t *testing.T) {
			repo := newH3PolicyFakeRepo()
			if tc.policy != "" {
				repo.values[SettingKeyH3LinePolicy] = `{"line":"` + tc.policy + `","version":9}`
			}
			settings := NewSettingService(repo, &config.Config{})

			caps := settings.H3VideoCapabilities(context.Background())

			require.Equal(t, CompShareH3Model, caps.Model)
			require.Equal(t, tc.resolutions, caps.Resolutions)
			require.Equal(t, 4, caps.Duration.Min)
			require.Equal(t, tc.maxDuration, caps.Duration.Max)
			require.Equal(t, tc.maxImages, caps.MaxReferenceImages)
			require.Equal(t, tc.audio, caps.ReferenceAudio)
			require.Equal(t, tc.adaptive, caps.AdaptiveRatioWithoutImage)
			require.Equal(t, H3DefaultResolution, caps.DefaultResolution)
			encoded, err := json.Marshal(caps)
			require.NoError(t, err)
			for _, word := range []string{"优云", "秘塔", "CompShare", "Metaso", "compshare", "metaso"} {
				require.False(t, strings.Contains(string(encoded), word), "%s in %s", word, encoded)
			}
		})
	}
}
