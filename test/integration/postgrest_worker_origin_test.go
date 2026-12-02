package integration

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgquerynarrative/pgquerynarrative/internal/queryrunner"
	"github.com/pgquerynarrative/pgquerynarrative/test/helpers"
)

// stderr cannot show which process wrote a record. An unprivileged role can
// RAISE LOG the postmaster's worker-exit text, and with terse,
// statement-suppressed logging that PID logs nothing else. Such a line must not
// mark a genuine second failed request as a worker echo.
func TestParsePostgRESTLogRefusesClientRaisedWorkerExit(t *testing.T) {
	ctx := context.Background()
	container := helpers.RunPostgresContainer(t, ctx)
	t.Cleanup(func() { _ = container.Terminate(ctx) })
	connStr, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, ctx, connStr)
	cfg, err := pgxpool.ParseConfig(connStr)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `SET log_statement = 'none'; SET log_min_duration_statement = -1; SET log_error_verbosity = 'terse'; SET log_min_error_statement = 'panic'`); err != nil {
		t.Fatal(err)
	}
	// These logging settings can be configured by the operator. The message
	// itself needs no privileged role or ability to change those settings.
	if _, err := pool.Exec(ctx, `CREATE ROLE review_log_client; SET ROLE review_log_client`); err != nil {
		t.Fatal(err)
	}
	readLogs := func() string {
		r, err := container.Logs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := readLogs()
	const fakeExit = `background worker "parallel worker" (PID 303) exited with exit code 1`
	if _, err := pool.Exec(ctx, `DO $$ BEGIN RAISE LOG 'background worker "parallel worker" (PID 303) exited with exit code 1'; END $$`); err != nil {
		t.Fatal(err)
	}
	var emitted string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		emitted = strings.TrimPrefix(readLogs(), before)
		if strings.Contains(emitted, fakeExit) {
			break
		}
	}
	if !strings.Contains(emitted, fakeExit) {
		t.Fatal("PostgreSQL did not log the client message")
	}
	t.Logf("actual PostgreSQL client log:\n%s", emitted)
	fixture, err := os.ReadFile("../../internal/queryrunner/testdata/postgrest_timeout.log")
	if err != nil {
		t.Fatal(err)
	}
	leader, err := queryrunner.ParsePostgRESTLog(string(fixture))
	if err != nil {
		t.Fatal(err)
	}
	second := fmt.Sprintf("2026-10-08 17:39:15.349 UTC [303] 0 app=PostgREST ERROR:  canceling statement due to statement timeout\n2026-10-08 17:39:15.349 UTC [303] 0 app=PostgREST STATEMENT:  %s\n", leader.SQL)
	got, err := queryrunner.ParsePostgRESTLog(string(fixture) + "\n" + second + emitted)
	if err == nil {
		t.Fatalf("an exit-only LOG from a real client collapsed two requests into one: recovered binds=%v", got.Binds)
	}
	if !strings.Contains(err.Error(), "PostgREST read requests") {
		t.Fatalf("unexpected refusal: %v", err)
	}
}
