package integration

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/pgquerynarrative/pgquerynarrative/internal/queryrunner"
)

// An E-string with a backslash-escaped quote, as real PostgreSQL deparses it in
// EXPLAIN, must not leak its contents into plan columns (Viewer redaction).
func TestPlanColumnNamesIgnoresEscapedQuoteLiteral(t *testing.T) {
	ctx := context.Background()
	pool, _ := pilotPostgres(t, ctx)
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `CREATE TABLE public.literal_review(id int, message text)`); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := pool.QueryRow(ctx, `EXPLAIN (FORMAT JSON) SELECT id FROM public.literal_review WHERE message = E'lead\' bearersecret = privatevalue'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plan any
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	cols := queryrunner.PlanColumnNames(plan)
	t.Logf("plan=%s columns=%v", raw, cols)
	if len(cols) != 1 || !cols["message"] {
		t.Fatalf("literal was read as columns: %v", cols)
	}
}
