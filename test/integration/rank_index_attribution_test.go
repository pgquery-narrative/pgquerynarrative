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
				if c.Kind == "index_ddl" {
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
		if c.Kind == "index_ddl" {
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
