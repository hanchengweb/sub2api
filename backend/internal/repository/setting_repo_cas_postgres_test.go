package repository_test

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// 真实 PostgreSQL 上验证 settings 的「整条值比较后写入」：H3 线路策略靠它做乐观锁，
// 两人同时改只能有一个成功；行不存在时并发创建也只能有一个成功。
func TestSettingRepositoryCompareAndSwapPostgres(t *testing.T) {
	dsn := os.Getenv("MEDIA_QUOTA_TEST_DSN")
	if dsn == "" {
		t.Skip("MEDIA_QUOTA_TEST_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
		u.Path != "/media_quota_test" || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("MEDIA_QUOTA_TEST_DSN must target media_quota_test on a literal loopback address")
	}
	for _, key := range []string{"host", "hostaddr", "port", "dbname", "service"} {
		require.False(t, u.Query().Has(key), "test DSN must not override %s", key)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	root, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	name := fmt.Sprintf("setting_cas_%d", time.Now().UnixNano())
	_, err = root.ExecContext(ctx, "CREATE DATABASE "+pq.QuoteIdentifier(name)+" TEMPLATE template0")
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		_, dropErr := root.ExecContext(cleanupCtx, "DROP DATABASE "+pq.QuoteIdentifier(name)+" WITH (FORCE)")
		require.NoError(t, dropErr)
	})
	u.Path = "/" + name
	db, err := sql.Open("postgres", u.String())
	require.NoError(t, err)
	db.SetMaxOpenConns(16)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, repository.ApplyMigrations(ctx, db))
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	repo := repository.NewSettingRepository(client)
	swapper, ok := repo.(service.SettingCompareAndSwapper)
	require.True(t, ok, "the real settings repository must support compare-and-swap")
	const key = "h3_line_policy"

	// 行不存在：expected=nil 才能创建；已存在时再用 nil 创建失败，且不改动现有值。
	swapped, err := swapper.CompareAndSwapValue(ctx, key, nil, `{"line":"metaso","version":1}`)
	require.NoError(t, err)
	require.True(t, swapped)
	swapped, err = swapper.CompareAndSwapValue(ctx, key, nil, `{"line":"compshare","version":1}`)
	require.NoError(t, err)
	require.False(t, swapped)
	got, err := repo.GetValue(ctx, key)
	require.NoError(t, err)
	require.Equal(t, `{"line":"metaso","version":1}`, got)

	// 基准对得上才写；对不上不写。
	stale := `{"line":"compshare","version":0}`
	swapped, err = swapper.CompareAndSwapValue(ctx, key, &stale, `{"line":"auto","version":2}`)
	require.NoError(t, err)
	require.False(t, swapped)
	current := got
	swapped, err = swapper.CompareAndSwapValue(ctx, key, &current, `{"line":"compshare","version":2}`)
	require.NoError(t, err)
	require.True(t, swapped)
	got, err = repo.GetValue(ctx, key)
	require.NoError(t, err)
	require.Equal(t, `{"line":"compshare","version":2}`, got)

	// 十几个写入者拿着同一个基准同时写：恰好一个成功，库里是它写的值。
	base := got
	var wins atomic.Int64
	winner := make(chan string, 16)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			next := fmt.Sprintf(`{"line":"metaso","version":3,"updated_by":"writer-%d"}`, i)
			ok, err := swapper.CompareAndSwapValue(ctx, key, &base, next)
			require.NoError(t, err)
			if ok {
				wins.Add(1)
				winner <- next
			}
		}(i)
	}
	close(start)
	wg.Wait()
	require.EqualValues(t, 1, wins.Load())
	got, err = repo.GetValue(ctx, key)
	require.NoError(t, err)
	require.Equal(t, <-winner, got)

	// 并发创建一行不存在的键：也只有一个成功。
	var created atomic.Int64
	start = make(chan struct{})
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ok, err := swapper.CompareAndSwapValue(ctx, "h3_line_policy_probe", nil, fmt.Sprintf(`{"writer":%d}`, i))
			require.NoError(t, err)
			if ok {
				created.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	require.EqualValues(t, 1, created.Load())
}
