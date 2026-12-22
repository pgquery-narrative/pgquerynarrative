package integration

import (
	"strings"
	"testing"

	"github.com/pgquerynarrative/pgquerynarrative/api/gen/investigations"
	"github.com/pgquerynarrative/pgquerynarrative/internal/queryrunner"
)

// A predicate that wraps a column in an expression gets an expression index
// drafted for it: projected with hypopg but not ranked (the planner has no
// statistics on the expression), and real DDL the planner uses once built.
func TestRankCandidatesDraftsExpressionIndex(t *testing.T) {
	pool, ctx := setupHypopgPool(t)
	if _, err := pool.Exec(ctx, `CREATE SCHEMA ex;
		CREATE TABLE ex.c (id int PRIMARY KEY, email text NOT NULL, region varchar(10), ts timestamptz NOT NULL, tag text);
		INSERT INTO ex.c SELECT g, 'u' || g || '@x.io', (ARRAY['North','South'])[1 + g % 2], timestamptz '2025-01-01' + g * interval '1 minute', 't' || (g % 1000)
		FROM generate_series(1, 100000) g;
		CREATE INDEX c_email ON ex.c (email);
		CREATE INDEX c_region ON ex.c (region);
		CREATE TABLE ex.p (id int, d date NOT NULL, tag text) PARTITION BY RANGE (d);
		CREATE TABLE ex.p1 PARTITION OF ex.p FOR VALUES FROM ('2024-01-01') TO ('2024-05-01');
		CREATE TABLE ex.p2 PARTITION OF ex.p FOR VALUES FROM ('2024-05-01') TO ('2024-09-01');
		CREATE TABLE ex.p3 PARTITION OF ex.p FOR VALUES FROM ('2024-09-01') TO ('2025-01-01');
		INSERT INTO ex.p SELECT g, date '2024-01-01' + (g % 360), 't' || (g % 1000) FROM generate_series(1, 100000) g;
		ANALYZE ex.c; ANALYZE ex.p;`); err != nil {
		t.Fatal(err)
	}
	svc, _, reqCtx := newRankService(t, pool, ctx, "ex")
	var exprFindings int // expression-index findings on the last investigation
	rank := func(sql string) *investigations.RankedCandidateList {
		t.Helper()
		inv, err := svc.Create(reqCtx, &investigations.CreateInvestigationPayload{Title: "expr", SQL: sql})
		if err != nil {
			t.Fatalf("create %s: %s", sql, validationMessage(err))
		}
		exprFindings = 0
		for _, f := range inv.Explain.Findings {
			if f.IndexAdvice != nil && f.IndexAdvice.CandidateDdl != nil && strings.Contains(*f.IndexAdvice.CandidateDdl, "_expr_") {
				exprFindings++
			}
		}
		ranked, err := svc.RankCandidates(reqCtx, &investigations.RankCandidatesPayload{ID: inv.ID})
		if err != nil {
			t.Fatalf("rank %s: %s", sql, validationMessage(err))
		}
		return ranked
	}
	exprCandidates := func(r *investigations.RankedCandidateList) []*investigations.RankedCandidate {
		var out []*investigations.RankedCandidate
		for _, c := range r.Candidates {
			if c.Ddl != nil && strings.Contains(*c.Ddl, "_expr_") {
				out = append(out, c)
			}
		}
		return out
	}

	ranked := rank(`SELECT id FROM ex.c WHERE lower(email) = 'u42@x.io'`)
	got := exprCandidates(ranked)
	if len(got) != 1 || !strings.Contains(*got[0].Ddl, "USING btree (lower(email))") {
		t.Fatalf("expression candidates: %+v", got)
	}
	c := got[0]
	if c.Rankable || c.ProjectionMethod == nil || *c.ProjectionMethod != queryrunner.IndexProjectionHypopg || !strings.Contains(c.Rationale, "Not ranked") {
		t.Fatalf("expression index must be hypopg-projected and unranked: %+v", c)
	}
	if ranked.Recommendation == nil || !strings.Contains(*ranked.Recommendation, "default selectivity") {
		t.Fatalf("recommendation: %v", ranked.Recommendation)
	}

	// The drafted DDL is real: PostgreSQL builds it and the planner uses it.
	stmt := queryrunner.ExtractCreateIndexSQL(*c.Ddl)
	name := strings.Fields(stmt)[2]
	if _, err := pool.Exec(ctx, stmt+"; ANALYZE ex.c"); err != nil {
		t.Fatalf("build %s: %v", stmt, err)
	}
	var plan string
	if err := pool.QueryRow(ctx, `EXPLAIN SELECT id FROM ex.c WHERE lower(email) = 'u42@x.io'`).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, name) {
		t.Fatalf("planner does not use %s: %s", name, plan)
	}
	if _, err := pool.Exec(ctx, "DROP INDEX ex."+name+"; ANALYZE ex.c"); err != nil {
		t.Fatal(err)
	}

	// extract(epoch FROM timestamptz) is not IMMUTABLE: PostgreSQL would
	// refuse the index, so no candidate (and no heuristic saving) is shown.
	if got := exprCandidates(rank(`SELECT count(*) FROM ex.c WHERE extract(epoch FROM ts) > 1746000000`)); len(got) != 0 {
		t.Fatalf("drafted an unbuildable index: %s", *got[0].Ddl)
	}
	// varchar compared with text shows as (region)::text in the plan, but the
	// plain index serves it: no expression index.
	if got := exprCandidates(rank(`SELECT count(*) FROM ex.c WHERE region = 'North' AND id > 0`)); len(got) != 0 {
		t.Fatalf("drafted an expression index for a no-op cast: %s", *got[0].Ddl)
	}
	// A partitioned table: one candidate, on the parent, even though every
	// partition was scanned. The filter never touches the partition key, so
	// enrichment also drops the partition-pruning finding, which must not
	// disturb the expression findings appended after it.
	got = exprCandidates(rank(`SELECT count(*) FROM ex.p WHERE upper(tag) = 'T42'`))
	if len(got) != 1 || !strings.Contains(*got[0].Ddl, "ON ex.p USING btree (upper(tag))") || strings.Contains(*got[0].Ddl, "INDEX CONCURRENTLY") {
		t.Fatalf("partitioned candidates: %+v", got)
	}
	if exprFindings != 1 {
		t.Fatalf("%d expression-index findings for one partitioned table, want 1", exprFindings)
	}
}

// Ranking with ANALYZE counts the rows an expression index's predicate
// matches. When no more match than the planner assumed (it has no statistics
// on the expression), the hypopg projection is a conservative bound and is
// ranked; when more match, it overstates the saving and stays unranked.
func TestRankCandidatesMeasuresExpressionSelectivity(t *testing.T) {
	pool, ctx := setupHypopgPool(t)
	if _, err := pool.Exec(ctx, `CREATE SCHEMA ms;
		CREATE TABLE ms.c (id int PRIMARY KEY, email text NOT NULL, region text NOT NULL);
		INSERT INTO ms.c SELECT g, 'u' || g || '@x.io', (ARRAY['North','South'])[1 + g % 2] FROM generate_series(1, 100000) g;
		CREATE TABLE ms.p (id int, d date NOT NULL, tag text) PARTITION BY RANGE (d);
		CREATE TABLE ms.p1 PARTITION OF ms.p FOR VALUES FROM ('2024-01-01') TO ('2024-07-01');
		CREATE TABLE ms.p2 PARTITION OF ms.p FOR VALUES FROM ('2024-07-01') TO ('2025-01-01');
		INSERT INTO ms.p SELECT g, date '2024-01-01' + (g % 360), 't' || (g % 1000) FROM generate_series(1, 100000) g;
		ANALYZE ms.c; ANALYZE ms.p;`); err != nil {
		t.Fatal(err)
	}
	svc, _, reqCtx := newRankService(t, pool, ctx, "ms", queryrunner.WithExplainAnalyze(true))
	expr := func(sql string, analyze bool) (*investigations.RankedCandidate, *investigations.RankedCandidateList) {
		t.Helper()
		inv, err := svc.Create(reqCtx, &investigations.CreateInvestigationPayload{Title: "measure", SQL: sql})
		if err != nil {
			t.Fatalf("create %s: %s", sql, validationMessage(err))
		}
		ranked, err := svc.RankCandidates(reqCtx, &investigations.RankCandidatesPayload{ID: inv.ID, Analyze: analyze})
		if err != nil {
			t.Fatalf("rank %s: %s", sql, validationMessage(err))
		}
		for _, c := range ranked.Candidates {
			if c.Ddl != nil && strings.Contains(*c.Ddl, "_expr_") {
				return c, ranked
			}
		}
		t.Fatalf("no expression candidate for %s", sql)
		return nil, nil
	}

	t.Run("selective predicate is ranked on the measured bound", func(t *testing.T) {
		c, _ := expr(`SELECT id FROM ms.c WHERE lower(email) = 'u42@x.io'`, true)
		if !c.Rankable || c.Rank == nil || *c.Rank != 1 || c.CostDelta == nil || *c.CostDelta >= 0 {
			t.Fatalf("want a ranked saving: %+v", c)
		}
		if !strings.Contains(c.Rationale, "Ranked on a measured bound: 1 rows match the indexed predicate") || !strings.Contains(c.Rationale, "assumed 500") {
			t.Fatalf("rationale: %s", c.Rationale)
		}
	})
	t.Run("without ANALYZE it stays unmeasured and unranked", func(t *testing.T) {
		c, ranked := expr(`SELECT id FROM ms.c WHERE lower(email) = 'u42@x.io'`, false)
		if c.Rankable || !strings.Contains(c.Rationale, "Rank with ANALYZE") {
			t.Fatalf("want unranked: %+v", c)
		}
		if ranked.Recommendation == nil || !strings.Contains(*ranked.Recommendation, "Rank with ANALYZE") {
			t.Fatalf("recommendation: %v", ranked.Recommendation)
		}
	})
	t.Run("predicate matching half the table stays unranked", func(t *testing.T) {
		c, ranked := expr(`SELECT count(*) FROM ms.c WHERE lower(region) = 'north'`, true)
		if c.Rankable || !strings.Contains(c.Rationale, "more than 500 rows match the indexed predicate") {
			t.Fatalf("want unranked with the measured overcount: %+v", c)
		}
		if ranked.Recommendation == nil || !strings.Contains(*ranked.Recommendation, "more rows match its predicate than the planner assumed") {
			t.Fatalf("recommendation: %v", ranked.Recommendation)
		}
	})
	// hypopg projects no saving for an index on a partitioned parent, so the
	// measured bound is stated but nothing is ranked.
	t.Run("partitioned table is measured on the scanned partition", func(t *testing.T) {
		c, _ := expr(`SELECT count(*) FROM ms.p WHERE upper(tag) = 'T42'`, true)
		if !c.Rankable || !strings.Contains(c.Rationale, "rows match the indexed predicate and the planner") || !strings.Contains(*c.Ddl, "ON ms.p USING btree (upper(tag))") {
			t.Fatalf("want a measured parent index: %+v", c)
		}
	})
}
