package repository_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// requestIDWidthDB creates an empty database on the dedicated test cluster, applies every
// migration and returns it. Same safety rules as the other MEDIA_QUOTA_TEST_DSN tests: the
// DSN must target media_quota_test on a literal loopback address.
func requestIDWidthDB(t *testing.T) (context.Context, *sql.DB) {
	t.Helper()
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

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)
	root, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	name := fmt.Sprintf("request_id_width_%d", time.Now().UnixNano())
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
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, repository.ApplyMigrations(ctx, db))
	return ctx, db
}

type requestIDFixture struct {
	userID, apiKeyID, otherAPIKeyID, accountID int64
}

func seedRequestIDFixture(t *testing.T, ctx context.Context, db *sql.DB) requestIDFixture {
	t.Helper()
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	group, err := client.Group.Create().SetName("request-id-width").Save(ctx)
	require.NoError(t, err)
	user, err := client.User.Create().SetEmail("request-id-width@example.test").SetPasswordHash("x").Save(ctx)
	require.NoError(t, err)
	key, err := client.APIKey.Create().SetUserID(user.ID).SetGroupID(group.ID).SetKey("sk-request-id-width-1").SetName("k1").Save(ctx)
	require.NoError(t, err)
	other, err := client.APIKey.Create().SetUserID(user.ID).SetGroupID(group.ID).SetKey("sk-request-id-width-2").SetName("k2").Save(ctx)
	require.NoError(t, err)
	account, err := client.Account.Create().SetName("request-id-width").SetPlatform("openai").SetType("apikey").Save(ctx)
	require.NoError(t, err)
	return requestIDFixture{userID: user.ID, apiKeyID: key.ID, otherAPIKeyID: other.ID, accountID: account.ID}
}

// requestKey builds a key of exactly n bytes shaped like the tenant's "wxm:teaching-job:..." keys.
func requestKey(n int) string {
	const stem = "wxm:teaching-job:0123456789abcdef0123456789abcdef0123:"
	return strings.Repeat(stem, n/len(stem)+1)[:n]
}

func columnWidth(t *testing.T, ctx context.Context, db *sql.DB, table, column string) int {
	t.Helper()
	var width int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT character_maximum_length FROM information_schema.columns
		WHERE table_schema='public' AND table_name=$1 AND column_name=$2`, table, column).Scan(&width))
	return width
}

func countUsageLogs(t *testing.T, ctx context.Context, db *sql.DB, apiKeyID int64, requestID string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs WHERE api_key_id=$1 AND request_id=$2`, apiKeyID, requestID).Scan(&n))
	return n
}

func TestRequestIDColumnWidthsPostgres(t *testing.T) {
	ctx, db := requestIDWidthDB(t)

	for _, c := range []struct {
		table, column string
		want          int
	}{
		{"usage_logs", "request_id", 128},
		{"media_task_charges", "request_id", 128},
		{"ops_error_logs", "request_id", 128},
		{"ops_error_logs", "client_request_id", 128},
		// Already wide, untouched by migration 255.
		{"usage_billing_dedup", "request_id", 255},
		{"usage_billing_dedup_archive", "request_id", 255},
	} {
		require.Equal(t, c.want, columnWidth(t, ctx, db, c.table, c.column), "%s.%s", c.table, c.column)
	}
}

// 65 and 71 bytes overflowed the old VARCHAR(64) once the gateway added "client:" and lost the
// usage_logs row after the balance was charged; 96 is the new gateway limit. The persisted key
// is "client:" + the header value, so it reaches 72, 78 and 103 bytes.
func TestUsageLogsStoreClientKeysUpToGatewayLimitPostgres(t *testing.T) {
	ctx, db := requestIDWidthDB(t)
	fx := seedRequestIDFixture(t, ctx, db)
	usageRepo := repository.NewUsageLogRepository(nil, db)
	bestEffortRepo, ok := usageRepo.(interface {
		CreateBestEffort(context.Context, *service.UsageLog) error
	})
	require.True(t, ok, "the gateway's best-effort writer must be exposed by the repository")

	newLog := func(requestID string, apiKeyID int64) *service.UsageLog {
		return &service.UsageLog{
			UserID: fx.userID, APIKeyID: apiKeyID, AccountID: fx.accountID,
			RequestID: requestID, Model: "request-id-width", InputTokens: 10, OutputTokens: 5,
			BillingType: service.BillingTypeBalance, RequestType: service.RequestTypeSync,
		}
	}

	for _, n := range []int{65, 71, 96} {
		persisted := "client:" + requestKey(n)

		inserted, err := usageRepo.Create(ctx, newLog(persisted, fx.apiKeyID))
		require.NoError(t, err, "client key of %d bytes (%d persisted)", n, len(persisted))
		require.True(t, inserted)
		require.Equal(t, 1, countUsageLogs(t, ctx, db, fx.apiKeyID, persisted), "the full key must be stored, not a prefix")

		// The best-effort batch writer is the path the gateway normally uses.
		bestEffort := persisted + "-be"
		if len(bestEffort) > service.MaxUsageRequestIDBytes {
			bestEffort = "client:" + requestKey(n-3)
		}
		require.NoError(t, bestEffortRepo.CreateBestEffort(ctx, newLog(bestEffort, fx.apiKeyID)))
		require.Equal(t, 1, countUsageLogs(t, ctx, db, fx.apiKeyID, bestEffort))
	}

	t.Run("the column limit itself is accepted and one byte more is an explicit error", func(t *testing.T) {
		atLimit := "client:" + requestKey(service.MaxUsageRequestIDBytes-len("client:"))
		require.Len(t, atLimit, service.MaxUsageRequestIDBytes)
		inserted, err := usageRepo.Create(ctx, newLog(atLimit, fx.apiKeyID))
		require.NoError(t, err)
		require.True(t, inserted)

		overLimit := atLimit + "x"
		before := rowCount(t, ctx, db, "usage_logs")
		_, err = usageRepo.Create(ctx, newLog(overLimit, fx.apiKeyID))
		require.ErrorIs(t, err, service.ErrUsageLogRequestIDTooLong)
		require.Contains(t, err.Error(), "129 bytes")

		err = bestEffortRepo.CreateBestEffort(ctx, newLog(overLimit, fx.apiKeyID))
		require.ErrorIs(t, err, service.ErrUsageLogRequestIDTooLong)
		require.Equal(t, before, rowCount(t, ctx, db, "usage_logs"), "a refused key must not leave a partial row")
	})

	t.Run("existing dedup behaviour is unchanged", func(t *testing.T) {
		key := "client:" + requestKey(71)

		inserted, err := usageRepo.Create(ctx, newLog(key, fx.apiKeyID))
		require.NoError(t, err)
		require.False(t, inserted, "the same (request_id, api_key_id) is still written once")
		require.Equal(t, 1, countUsageLogs(t, ctx, db, fx.apiKeyID, key))

		inserted, err = usageRepo.Create(ctx, newLog(key, fx.otherAPIKeyID))
		require.NoError(t, err)
		require.True(t, inserted, "the same key under another API key is a different request")
		require.Equal(t, 1, countUsageLogs(t, ctx, db, fx.otherAPIKeyID, key))
	})
}

func rowCount(t *testing.T, ctx context.Context, db *sql.DB, table string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+pq.QuoteIdentifier(table)).Scan(&n))
	return n
}

// The billing dedup rule is not changed: one key bills once, replaying the same request is a
// no-op, and the same key with a different payload is a conflict. Long keys behave the same.
func TestUsageBillingDedupUnchangedForLongKeysPostgres(t *testing.T) {
	ctx, db := requestIDWidthDB(t)
	fx := seedRequestIDFixture(t, ctx, db)
	billing := repository.NewUsageBillingRepository(nil, db)

	for _, n := range []int{65, 71, 96} {
		key := "client:" + requestKey(n)
		command := func(outputTokens int) *service.UsageBillingCommand {
			return &service.UsageBillingCommand{
				RequestID: key, APIKeyID: fx.apiKeyID, UserID: fx.userID, AccountID: fx.accountID,
				Model: "request-id-width", BillingType: service.BillingTypeBalance,
				InputTokens: 10, OutputTokens: outputTokens,
			}
		}

		first, err := billing.Apply(ctx, command(5))
		require.NoError(t, err, "length %d", n)
		require.True(t, first.Applied)

		replay, err := billing.Apply(ctx, command(5))
		require.NoError(t, err)
		require.False(t, replay.Applied, "the same request must not be billed twice")

		// This is what the tenant's second model call under one key still hits until the tenant
		// derives a unique key per call. The PR does not change it.
		_, err = billing.Apply(ctx, command(6))
		require.ErrorIs(t, err, service.ErrUsageBillingRequestConflict)
	}
}

func TestMediaTaskChargeAndOpsErrorLogStoreWideKeysPostgres(t *testing.T) {
	ctx, db := requestIDWidthDB(t)
	fx := seedRequestIDFixture(t, ctx, db)
	persisted := "client:" + requestKey(96)

	billing := repository.NewUsageBillingRepository(nil, db)
	require.NoError(t, billing.BindMediaTaskCharge(ctx, &service.MediaTaskChargeCommand{
		TaskKey: "task-key-1", TaskID: "task-1", UserID: fx.userID, APIKeyID: fx.apiKeyID, Credits: 1.5, RequestID: persisted,
	}))
	var stored string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT request_id FROM media_task_charges WHERE task_key='task-key-1'`).Scan(&stored))
	require.Equal(t, persisted, stored, "the refund link to usage_logs must keep the full key")

	ops := repository.NewOpsRepository(db)
	logID, err := ops.InsertErrorLog(ctx, &service.OpsInsertErrorLogInput{
		RequestID:       requestKey(96),
		ClientRequestID: requestKey(96),
		ErrorPhase:      "upstream",
		ErrorType:       "upstream_error",
		Severity:        "P2",
		StatusCode:      502,
		ErrorMessage:    "request id width",
		CreatedAt:       time.Now(),
	})
	require.NoError(t, err, "a 96-byte X-Request-ID / X-Client-Request-ID must not drop the ops error log")
	var requestID, clientRequestID string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT request_id, client_request_id FROM ops_error_logs WHERE id=$1`, logID).Scan(&requestID, &clientRequestID))
	require.Equal(t, requestKey(96), requestID)
	require.Equal(t, requestKey(96), clientRequestID)
}

// Widening VARCHAR(n) to VARCHAR(m) must stay a catalog-only change for the large tables: the
// heap and every index of usage_logs and ops_error_logs keep their relfilenode. A rewrite would
// hold ACCESS EXCLUSIVE on the hot usage_logs table for the length of the copy; this test fails
// if a future PostgreSQL or an edit of the migration turns the statement into one.
//
// One exception is known and measured: PostgreSQL never reuses a PARTIAL (or expression) index
// when a column it references changes type, so idx_media_task_h3_request (a partial unique index
// on media_task_charges, H3 video rows only) is rebuilt. media_task_charges is a small table.
func TestRequestIDWidthMigrationIsMetadataOnlyPostgres(t *testing.T) {
	ctx, db := requestIDWidthDB(t)
	fx := seedRequestIDFixture(t, ctx, db)

	_, err := db.ExecContext(ctx, `
		INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model, created_at)
		SELECT $1, $2, $3, 'seed-' || g, 'request-id-width', now() FROM generate_series(1, 50000) g`,
		fx.userID, fx.apiKeyID, fx.accountID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO ops_error_logs (request_id, client_request_id, error_phase, error_type, created_at)
		SELECT 'seed-' || g, 'seed-' || g, 'upstream', 'upstream_error', now() FROM generate_series(1, 5000) g`)
	require.NoError(t, err)

	// Step 1 of the documented rollback: shrink back to the pre-migration width. Allowed only
	// while no row is longer than 64 bytes (all seeded keys are short).
	for _, stmt := range []string{
		`ALTER TABLE usage_logs ALTER COLUMN request_id TYPE VARCHAR(64)`,
		`ALTER TABLE media_task_charges ALTER COLUMN request_id TYPE VARCHAR(64)`,
		`ALTER TABLE ops_error_logs ALTER COLUMN request_id TYPE VARCHAR(64), ALTER COLUMN client_request_id TYPE VARCHAR(64)`,
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	require.Equal(t, 64, columnWidth(t, ctx, db, "usage_logs", "request_id"))

	tables := []string{"usage_logs", "media_task_charges", "ops_error_logs"}
	before := relfilenodes(t, ctx, db, tables)
	require.NotEmpty(t, before)

	migration, err := migrations.FS.ReadFile("255_widen_request_id_columns.sql")
	require.NoError(t, err)
	start := time.Now()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	t.Logf("migration 255 applied in %s on usage_logs=%d rows, ops_error_logs=%d rows",
		time.Since(start).Round(time.Millisecond), rowCount(t, ctx, db, "usage_logs"), rowCount(t, ctx, db, "ops_error_logs"))

	require.Equal(t, 128, columnWidth(t, ctx, db, "usage_logs", "request_id"))
	require.Equal(t, 128, columnWidth(t, ctx, db, "ops_error_logs", "client_request_id"))
	after := relfilenodes(t, ctx, db, tables)
	require.Equal(t, withoutPartialIndexes(before), withoutPartialIndexes(after),
		"no heap or ordinary index file may be rewritten: widening must only change the catalog")
	for _, entry := range append(append([]string{}, before...), after...) {
		if strings.HasPrefix(entry, "usage_logs") || strings.HasPrefix(entry, "idx_usage_logs") {
			require.Contains(t, before, entry)
			require.Contains(t, after, entry, "the hot usage_logs table and all its indexes must be untouched")
		}
	}

	// Which indexes PostgreSQL has to rebuild is decided by the catalog, not by this test: list
	// the partial/expression indexes that reference a widened column and require that the only
	// one is the small H3 index, so a new such index on a big table is noticed.
	require.Equal(t, []string{"idx_media_task_h3_request"}, partialIndexesOnWidenedColumns(t, ctx, db))

	// The migration is idempotent: the runner can replay it.
	tx, err = db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.Equal(t, withoutPartialIndexes(before), withoutPartialIndexes(relfilenodes(t, ctx, db, tables)))
}

// The rollback in the PR description only works while no stored key is longer than 64 bytes.
// This pins both halves: the pre-check query finds the blocking rows, and the shrink refuses
// to run (instead of truncating) when they are present.
func TestRequestIDWidthRollbackPreconditionPostgres(t *testing.T) {
	ctx, db := requestIDWidthDB(t)
	fx := seedRequestIDFixture(t, ctx, db)
	usageRepo := repository.NewUsageLogRepository(nil, db)

	_, err := usageRepo.Create(ctx, &service.UsageLog{
		UserID: fx.userID, APIKeyID: fx.apiKeyID, AccountID: fx.accountID,
		RequestID: "client:" + requestKey(71), Model: "request-id-width",
		BillingType: service.BillingTypeBalance, RequestType: service.RequestTypeSync,
	})
	require.NoError(t, err)

	var blocking int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs WHERE length(request_id) > 64`).Scan(&blocking))
	require.Equal(t, 1, blocking)

	_, err = db.ExecContext(ctx, `ALTER TABLE usage_logs ALTER COLUMN request_id TYPE VARCHAR(64)`)
	var pqErr *pq.Error
	require.True(t, errors.As(err, &pqErr), "expected a PostgreSQL error, got %v", err)
	require.Equal(t, pq.ErrorCode("22001"), pqErr.Code, "the shrink must refuse, never truncate")
	require.Equal(t, 128, columnWidth(t, ctx, db, "usage_logs", "request_id"))
}

// relfilenodes returns "<relation>=<relfilenode>" for each table and every one of its indexes.
func relfilenodes(t *testing.T, ctx context.Context, db *sql.DB, tables []string) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, `
		SELECT c.relname || '=' || c.relfilenode::text
		FROM pg_class c
		WHERE c.relname = ANY($1)
		   OR c.oid IN (SELECT i.indexrelid FROM pg_index i JOIN pg_class t ON t.oid = i.indrelid WHERE t.relname = ANY($1))`,
		pq.Array(tables))
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var out []string
	for rows.Next() {
		var entry string
		require.NoError(t, rows.Scan(&entry))
		out = append(out, entry)
	}
	require.NoError(t, rows.Err())
	sort.Strings(out)
	return out
}

// withoutPartialIndexes drops the entries PostgreSQL is allowed to rebuild (see the test above).
func withoutPartialIndexes(entries []string) []string {
	var out []string
	for _, entry := range entries {
		if strings.HasPrefix(entry, "idx_media_task_h3_request=") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// partialIndexesOnWidenedColumns lists indexes with a predicate or expression on the columns
// migration 255 widens; PostgreSQL rebuilds exactly these during ALTER COLUMN TYPE.
func partialIndexesOnWidenedColumns(t *testing.T, ctx context.Context, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, `
		SELECT ic.relname
		FROM pg_index i
		JOIN pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_class tc ON tc.oid = i.indrelid
		JOIN (VALUES ('usage_logs', 'request_id'), ('media_task_charges', 'request_id'),
		             ('ops_error_logs', 'request_id'), ('ops_error_logs', 'client_request_id')) AS w(tbl, col)
		  ON w.tbl = tc.relname
		WHERE (i.indpred IS NOT NULL OR i.indexprs IS NOT NULL)
		  AND pg_get_indexdef(i.indexrelid) LIKE '%' || w.col || '%'
		GROUP BY ic.relname
		ORDER BY ic.relname`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var out []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		out = append(out, name)
	}
	require.NoError(t, rows.Err())
	return out
}
