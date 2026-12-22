package integration

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgquerynarrative/pgquerynarrative/api/gen/investigations"
	"github.com/pgquerynarrative/pgquerynarrative/internal/auth"
	"github.com/pgquerynarrative/pgquerynarrative/internal/config"
	"github.com/pgquerynarrative/pgquerynarrative/internal/db"
	"github.com/pgquerynarrative/pgquerynarrative/internal/queryrunner"
	"github.com/pgquerynarrative/pgquerynarrative/internal/service"
)

// An index DDL candidate is credited only with the planner savings the index
// itself adds. An index that adds nothing on top of a rewrite must not be
// ranked on the rewrite's savings; an index that only a rewrite (here
// COALESCE unwrapping) makes usable is projected together with that rewrite.
func TestRankCandidatesCreditsIndexOnlyWithItsOwnBenefit(t *testing.T) {
	pool, ctx := setupHypopgPool(t)
	if _, err := pool.Exec(ctx, `
		CREATE SCHEMA review;
		CREATE TABLE review.orders (id bigint, created_at timestamptz, status text, payload text);
		INSERT INTO review.orders
		SELECT g, timestamptz '2025-01-01' + g * interval '90 seconds',
		       (ARRAY['paid','shipped','refunded','pending'])[1 + g % 4], repeat('x', 80)
		FROM generate_series(1, 1000000) g;
		CREATE TABLE review.coalesced (id bigint, status text, payload text);
		INSERT INTO review.coalesced
		SELECT g, CASE WHEN g % 1000 = 0 THEN 'paid' WHEN g % 2 = 0 THEN NULL ELSE 'pending' END, repeat('x', 80)
		FROM generate_series(1, 300000) g;
		ANALYZE review.orders;
		ANALYZE review.coalesced;
	`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, sql      string
		disableIndexes bool
	}{
		{"index adds nothing", `SELECT id, payload FROM review.orders WHERE date_trunc('day', created_at) = '2025-06-15' AND status = 'paid'`, true},
		{"coalesce enabling rewrite", `SELECT id, payload FROM review.coalesced WHERE COALESCE(status, 'pending') = 'paid' AND status IS NOT NULL`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := pool.Config()
			if tc.disableIndexes {
				// PostgreSQL supports these planner settings; an index that the
				// configured planner cannot use must not get credit for a rewrite.
				for _, setting := range []string{"enable_indexscan", "enable_indexonlyscan", "enable_bitmapscan"} {
					cfg.ConnConfig.RuntimeParams[setting] = "off"
				}
			}
			reader, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(reader.Close)
			runner := queryrunner.NewRunner(reader, queryrunner.NewValidator([]string{"review"}, 10000), 1000, 30*time.Second)
			appDB := db.NewOrgScoped(pool)
			qs := service.NewQueriesService(pool, appDB, runner, config.MetricsConfig{})
			svc := service.NewInvestigationsService(appDB, qs, service.NewReportsService(pool, appDB, runner, noopLLM{}, config.MetricsConfig{}))
			reqCtx := auth.WithPrincipal(ctx, auth.Principal{UserID: "rank-index-attribution", OrgID: auth.DefaultOrganizationID, Role: auth.RoleAdmin})
			inv, err := svc.Create(reqCtx, &investigations.CreateInvestigationPayload{Title: tc.name, SQL: tc.sql})
			if err != nil {
				t.Fatalf("create: %s", validationMessage(err))
			}
			ranked, err := svc.RankCandidates(reqCtx, &investigations.RankCandidatesPayload{ID: inv.ID})
			if err != nil {
				t.Fatalf("rank: %s", validationMessage(err))
			}
			b, _ := json.Marshal(ranked)
			t.Log(string(b))
			var rewrite, index *investigations.RankedCandidate
			for _, c := range ranked.Candidates {
				if c.Kind == "sql_rewrite" {
					rewrite = c
				}
				// The plain-column index; an expression index is listed beside it, unranked.
				if c.Kind == "index_ddl" && !strings.Contains(*c.Ddl, "_expr_") {
					index = c
				}
			}
			if rewrite == nil || index == nil || rewrite.TotalCost == nil || index.TotalCost == nil {
				t.Fatalf("fixture did not yield planner-backed rewrite and index: %s", b)
			}
			marginal := runner.ProjectIndexCost(context.Background(), *rewrite.SQL, *index.Ddl, *rewrite.TotalCost)
			t.Logf("actual index contribution: method=%s rewriteOnly=%.2f withIndex=%.2f delta=%.2f", marginal.Method, marginal.BaselineCost, marginal.ProjectedCost, marginal.CostDelta)
			if tc.disableIndexes {
				if marginal.Method != "hypopg" || math.Abs(marginal.CostDelta) > .01 {
					t.Fatal("fixture did not prove the index unused")
				}
				if index.Rank != nil {
					t.Fatalf("an unused index was recommended at rank %d using rewrite-only savings %.2f", *index.Rank, *index.CostDelta)
				}
			} else {
				if marginal.Method != "hypopg" || marginal.ProjectedCost >= marginal.BaselineCost/2 {
					t.Fatal("fixture did not prove coalesce enables this index")
				}
				if math.Abs(*index.TotalCost-marginal.ProjectedCost) > .01 {
					t.Fatalf("coalesce index projected against original query: reported=%.2f enabled=%.2f", *index.TotalCost, marginal.ProjectedCost)
				}
				if index.Rank == nil || !strings.Contains(index.Rationale, "coalesce_unwrap rewrite") {
					t.Fatalf("enabled index must be ranked and name its rewrite: %s", b)
				}
			}
		})
	}
}

// Partition pruning gained by a rewrite is the rewrite's saving, not the
// index's: an index that adds nothing once the rewrite prunes must stay unranked.
func TestRankCandidatesPartitionPruningDoesNotCreditIndex(t *testing.T) {
	pool, ctx := setupHypopgPool(t)
	if _, err := pool.Exec(ctx, `
		CREATE SCHEMA review;
		CREATE TABLE review.daily (id bigint, created_at timestamp, payload text) PARTITION BY RANGE (created_at);
		CREATE TABLE review.daily15 PARTITION OF review.daily FOR VALUES FROM ('2025-06-15') TO ('2025-06-16');
		CREATE TABLE review.daily16 PARTITION OF review.daily FOR VALUES FROM ('2025-06-16') TO ('2025-06-17');
		INSERT INTO review.daily SELECT g, timestamp '2025-06-15' + (g % 172800) * interval '1 second', repeat('x', 80) FROM generate_series(1, 500000) g;
		ANALYZE review.daily;
		ANALYZE review.daily15;
		ANALYZE review.daily16;
	`); err != nil {
		t.Fatal(err)
	}
	runner := queryrunner.NewRunner(pool, queryrunner.NewValidator([]string{"review"}, 10000), 1000, 30*time.Second)
	appDB := db.NewOrgScoped(pool)
	qs := service.NewQueriesService(pool, appDB, runner, config.MetricsConfig{})
	svc := service.NewInvestigationsService(appDB, qs, service.NewReportsService(pool, appDB, runner, noopLLM{}, config.MetricsConfig{}))
	reqCtx := auth.WithPrincipal(ctx, auth.Principal{UserID: "rank-index-pruning", OrgID: auth.DefaultOrganizationID, Role: auth.RoleAdmin})
	inv, err := svc.Create(reqCtx, &investigations.CreateInvestigationPayload{Title: "partition pruning", SQL: `SELECT id, payload FROM review.daily WHERE date_trunc('day', created_at) = '2025-06-15'`})
	if err != nil {
		t.Fatalf("create: %s", validationMessage(err))
	}
	ranked, err := svc.RankCandidates(reqCtx, &investigations.RankCandidatesPayload{ID: inv.ID})
	if err != nil {
		t.Fatalf("rank: %s", validationMessage(err))
	}
	b, _ := json.Marshal(ranked)
	t.Log(string(b))
	var rewrite, index *investigations.RankedCandidate
	for _, c := range ranked.Candidates {
		if c.Kind == "sql_rewrite" {
			rewrite = c
		}
		// The plain-column index; an expression index is listed beside it, unranked.
		if c.Kind == "index_ddl" && !strings.Contains(*c.Ddl, "_expr_") {
			index = c
		}
	}
	if rewrite == nil || index == nil || rewrite.TotalCost == nil || index.TotalCost == nil {
		t.Fatal("missing projected candidate")
	}
	marginal := runner.ProjectIndexCost(ctx, *rewrite.SQL, *index.Ddl, *rewrite.TotalCost)
	t.Logf("rewrite-only=%.2f index=%.2f marginal=%.2f method=%s", *rewrite.TotalCost, marginal.ProjectedCost, marginal.CostDelta, marginal.Method)
	if marginal.Method != "hypopg" || math.Abs(marginal.CostDelta) > .01 {
		t.Fatal("fixture did not establish unused index")
	}
	if index.Rank != nil {
		t.Fatalf("partition-pruning savings wrongly recommend an unused index at rank %d", *index.Rank)
	}
}

// rankIndexContext is one place an index can be projected: the original query
// or a generated rewrite, with the plan cost there without and with the index.
type rankIndexContext struct {
	sql            string
	alone, indexed float64
}

func rankIndexContexts(t *testing.T, ctx context.Context, runner *queryrunner.Runner, sql string, ranked *investigations.RankedCandidateList, ddl string) []rankIndexContext {
	t.Helper()
	out := []rankIndexContext{}
	base := runner.ProjectIndexCost(ctx, sql, ddl, *ranked.Baseline.TotalCost)
	if base.Method == "hypopg" {
		out = append(out, rankIndexContext{sql: "", alone: *ranked.Baseline.TotalCost, indexed: base.ProjectedCost})
	}
	for _, rw := range ranked.Candidates {
		if rw.Kind != "sql_rewrite" || rw.SQL == nil || rw.TotalCost == nil {
			continue
		}
		if p := runner.ProjectIndexCost(ctx, *rw.SQL, ddl, *rw.TotalCost); p.Method == "hypopg" {
			out = append(out, rankIndexContext{sql: *rw.SQL, alone: *rw.TotalCost, indexed: p.ProjectedCost})
		}
	}
	return out
}

func newRankService(t *testing.T, pool *pgxpool.Pool, ctx context.Context, schema string, opts ...queryrunner.RunnerOption) (*service.InvestigationsService, *queryrunner.Runner, context.Context) {
	t.Helper()
	runner := queryrunner.NewRunner(pool, queryrunner.NewValidator([]string{schema}, 10000), 1000, 30*time.Second, opts...)
	appDB := db.NewOrgScoped(pool)
	qs := service.NewQueriesService(pool, appDB, runner, config.MetricsConfig{})
	svc := service.NewInvestigationsService(appDB, qs, service.NewReportsService(pool, appDB, runner, noopLLM{}, config.MetricsConfig{}))
	return svc, runner, auth.WithPrincipal(ctx, auth.Principal{UserID: "rank-index", OrgID: auth.DefaultOrganizationID, Role: auth.RoleAdmin})
}

// Among the contexts where the index itself lowers cost, the cheapest final
// plan must be kept — not the one where the index saves the most. The fixture
// is asserted to contain such a divergence, so this cannot pass vacuously.
func TestRankCandidatesKeepsCheapestQualifyingIndexPlan(t *testing.T) {
	pool, ctx := setupHypopgPool(t)
	if _, err := pool.Exec(ctx, `CREATE SCHEMA mixed;
		CREATE TABLE mixed.t (id bigint, a int, b int, created_at timestamp, payload text);
		INSERT INTO mixed.t SELECT g, g % 100, g % 333, timestamp '2025-01-01' + g * interval '90 seconds', repeat('x', 80)
		FROM generate_series(1, 400000) g;
		ANALYZE mixed.t;`); err != nil {
		t.Fatal(err)
	}
	svc, runner, reqCtx := newRankService(t, pool, ctx, "mixed")
	const sql = `SELECT id, payload FROM mixed.t WHERE a = 1 AND (b = 2 OR id = 3)`
	inv, err := svc.Create(reqCtx, &investigations.CreateInvestigationPayload{Title: "cheapest plan", SQL: sql})
	if err != nil {
		t.Fatalf("create: %s", validationMessage(err))
	}
	ranked, err := svc.RankCandidates(reqCtx, &investigations.RankCandidatesPayload{ID: inv.ID})
	if err != nil {
		t.Fatalf("rank: %s", validationMessage(err))
	}
	checked := 0
	for _, c := range ranked.Candidates {
		if c.Kind != "index_ddl" || c.Ddl == nil || c.TotalCost == nil {
			continue
		}
		var cheapest, biggestSaving *rankIndexContext
		for _, cx := range rankIndexContexts(t, ctx, runner, sql, ranked, *c.Ddl) {
			cx := cx
			if cx.indexed-cx.alone >= -.01 {
				continue // the index adds nothing here
			}
			if cheapest == nil || cx.indexed < cheapest.indexed {
				cheapest = &cx
			}
			if biggestSaving == nil || cx.indexed-cx.alone < biggestSaving.indexed-biggestSaving.alone {
				biggestSaving = &cx
			}
		}
		if cheapest == nil || cheapest.indexed > biggestSaving.indexed-.01 {
			continue // no divergence for this index
		}
		checked++
		if math.Abs(*c.TotalCost-cheapest.indexed) > .01 {
			t.Errorf("kept %.2f, cheapest qualifying plan is %.2f (largest index saving would give %.2f)", *c.TotalCost, cheapest.indexed, biggestSaving.indexed)
		}
		gotSQL := ""
		if c.SQL != nil {
			gotSQL = *c.SQL
		}
		if gotSQL != cheapest.sql {
			t.Errorf("enabling SQL %q, want %q (empty = original query)", gotSQL, cheapest.sql)
		}
	}
	if checked == 0 {
		b, _ := json.Marshal(ranked)
		t.Fatalf("fixture no longer has an index whose largest saving differs from its cheapest plan: %s", b)
	}
}

// A dependent index is returned with the exact rewrite it was measured with.
// A parameterized query keeps its existing behavior: hypopg cannot plan $1
// without values, none are invented, so the index stays review-only.
func TestRankCandidatesReturnsEnablingSQLForDependentIndex(t *testing.T) {
	pool, ctx := setupHypopgPool(t)
	if _, err := pool.Exec(ctx, `CREATE SCHEMA shop;
		CREATE TABLE shop.orders (id bigint, created_at timestamptz, status text, payload text);
		INSERT INTO shop.orders SELECT g, timestamptz '2025-01-01' + g * interval '90 seconds',
		       (ARRAY['paid','shipped','refunded','pending'])[1 + g % 4], repeat('x', 80)
		FROM generate_series(1, 300000) g;
		ANALYZE shop.orders;`); err != nil {
		t.Fatal(err)
	}
	svc, _, reqCtx := newRankService(t, pool, ctx, "shop")
	for _, sql := range []string{
		`SELECT id, payload FROM shop.orders WHERE date_trunc('day', created_at) = '2025-06-15' AND status = 'paid'`,
		`SELECT id, payload FROM shop.orders WHERE date_trunc('day', created_at) = $1 AND status = 'paid'`,
	} {
		t.Run(sql, func(t *testing.T) {
			inv, err := svc.Create(reqCtx, &investigations.CreateInvestigationPayload{Title: "enabling sql", SQL: sql})
			if err != nil {
				t.Fatalf("create: %s", validationMessage(err))
			}
			ranked, err := svc.RankCandidates(reqCtx, &investigations.RankCandidatesPayload{ID: inv.ID})
			if err != nil {
				t.Fatalf("rank: %s", validationMessage(err))
			}
			rewrites := map[string]bool{}
			for _, c := range ranked.Candidates {
				if c.Kind == "sql_rewrite" && c.SQL != nil {
					rewrites[*c.SQL] = true
				}
			}
			for _, c := range ranked.Candidates {
				if c.Kind != "index_ddl" || c.SQL == nil {
					continue
				}
				if !rewrites[*c.SQL] {
					t.Errorf("index carries SQL that is not one of the generated rewrites: %q", *c.SQL)
				}
				if strings.Contains(sql, "$1") != strings.Contains(*c.SQL, "$1") {
					t.Errorf("placeholders changed in returned SQL: %q", *c.SQL)
				}
				if !strings.Contains(c.Rationale, "Requires the") {
					t.Errorf("dependency not stated: %s", c.Rationale)
				}
			}
			if strings.Contains(sql, "$1") {
				// Without values hypopg cannot plan $1, and none are invented:
				// the index stays review-only and is never paired with a rewrite.
				for _, c := range ranked.Candidates {
					if c.Kind == "index_ddl" && (c.SQL != nil || (c.ProjectionMethod != nil && *c.ProjectionMethod == "hypopg")) {
						b, _ := json.Marshal(ranked)
						t.Fatalf("parameterized index was projected or paired: %s", b)
					}
				}
			} else {
				found := false
				for _, c := range ranked.Candidates {
					found = found || (c.Kind == "index_ddl" && c.SQL != nil && c.Rank != nil)
				}
				if !found {
					b, _ := json.Marshal(ranked)
					t.Fatalf("fixture should yield a ranked index that depends on the date_trunc rewrite: %s", b)
				}
			}
		})
	}
}

// An index that already lowers the original query's cost, but is cheapest
// paired with a rewrite, is returned with that rewrite and described as paired
// with it, never as requiring it. The fixture asserts both premises.
func TestRankCandidatesDoesNotCallAPairedIndexDependent(t *testing.T) {
	pool, ctx := setupHypopgPool(t)
	if _, err := pool.Exec(ctx, `CREATE SCHEMA shop;
		CREATE TABLE shop.orders (id bigint, created_at timestamptz, status text, payload text);
		INSERT INTO shop.orders SELECT g, timestamptz '2025-01-01' + g * interval '90 seconds',
		       CASE WHEN g % 50 = 0 THEN 'refunded' ELSE 'paid' END, repeat('x', 80)
		FROM generate_series(1, 400000) g;
		ANALYZE shop.orders;`); err != nil {
		t.Fatal(err)
	}
	svc, runner, reqCtx := newRankService(t, pool, ctx, "shop")
	const sql = `SELECT id, payload FROM shop.orders WHERE status = 'refunded' AND date_trunc('day', created_at) = '2025-06-15'`
	inv, err := svc.Create(reqCtx, &investigations.CreateInvestigationPayload{Title: "paired index", SQL: sql})
	if err != nil {
		t.Fatalf("create: %s", validationMessage(err))
	}
	ranked, err := svc.RankCandidates(reqCtx, &investigations.RankCandidatesPayload{ID: inv.ID})
	if err != nil {
		t.Fatalf("rank: %s", validationMessage(err))
	}
	b, _ := json.Marshal(ranked)
	var index *investigations.RankedCandidate
	for _, c := range ranked.Candidates {
		if c.Kind == "index_ddl" && c.SQL != nil && c.Rank != nil {
			index = c
		}
	}
	if index == nil {
		t.Fatalf("fixture should yield a ranked index paired with a rewrite: %s", b)
	}
	if !helpsOriginal(rankIndexContexts(t, ctx, runner, sql, ranked, *index.Ddl)) {
		t.Fatalf("fixture should yield an index that lowers the original query's cost on its own: %s", b)
	}
	if strings.Contains(index.Rationale, "Requires the") || !strings.Contains(index.Rationale, "which it does not require") {
		t.Fatalf("an index that helps the original query is described as dependent on the rewrite: %s", index.Rationale)
	}
}

// helpsOriginal reports whether the index lowers the original query's cost
// (the context with empty sql).
func helpsOriginal(contexts []rankIndexContext) bool {
	for _, cx := range contexts {
		if cx.sql == "" && cx.indexed-cx.alone < -.01 {
			return true
		}
	}
	return false
}
