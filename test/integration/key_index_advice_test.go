package integration

import (
	"slices"
	"strings"
	"testing"

	"github.com/pgquerynarrative/pgquerynarrative/api/gen/investigations"
	"github.com/pgquerynarrative/pgquerynarrative/internal/queryrunner"
)

// A seq-scanned join input and a sort read in full only for a LIMIT get an
// index on their key: hypopg-ranked (a plain column has real statistics), and
// real DDL the planner uses once built. A key an index already covers gets none.
func TestRankCandidatesDraftsJoinAndSortKeyIndexes(t *testing.T) {
	pool, ctx := setupHypopgPool(t)
	if _, err := pool.Exec(ctx, `CREATE SCHEMA jk;
		CREATE TABLE jk.customers (id int PRIMARY KEY, country text NOT NULL);
		INSERT INTO jk.customers SELECT g, (ARRAY['US','DE','PK'])[1 + g % 3] FROM generate_series(1, 100000) g;
		CREATE TABLE jk.orders (id bigint PRIMARY KEY, customer_id int NOT NULL, status text NOT NULL, amount numeric NOT NULL, created_at timestamp NOT NULL);
		INSERT INTO jk.orders SELECT g, 1 + ((g::bigint * 7919) % 100000)::int, (ARRAY['paid','shipped','done','cancelled'])[1 + g % 4], g % 997,
		  timestamp '2024-01-01' + g * interval '1 minute' FROM generate_series(1, 300000) g;
		ANALYZE jk.customers; ANALYZE jk.orders;`); err != nil {
		t.Fatal(err)
	}
	svc, _, reqCtx := newRankService(t, pool, ctx, "jk")
	rank := func(sql string) *investigations.RankedCandidateList {
		t.Helper()
		inv, err := svc.Create(reqCtx, &investigations.CreateInvestigationPayload{Title: "keys", SQL: sql})
		if err != nil {
			t.Fatalf("create %s: %s", sql, validationMessage(err))
		}
		ranked, err := svc.RankCandidates(reqCtx, &investigations.RankCandidatesPayload{ID: inv.ID})
		if err != nil {
			t.Fatalf("rank %s: %s", sql, validationMessage(err))
		}
		return ranked
	}
	withDDL := func(r *investigations.RankedCandidateList, cols string) *investigations.RankedCandidate {
		for _, c := range r.Candidates {
			if c.Ddl != nil && strings.Contains(*c.Ddl, `ON "jk"."orders" (`+cols+`);`) {
				return c
			}
		}
		return nil
	}

	for _, tc := range []struct{ name, sql, cols string }{
		{"join key", `SELECT c.id, sum(o.amount) FROM jk.customers c JOIN jk.orders o ON o.customer_id = c.id WHERE c.id BETWEEN 100 AND 120 GROUP BY c.id`, `"customer_id"`},
		{"top-N sort key", `SELECT id, amount FROM jk.orders ORDER BY amount DESC LIMIT 20`, `"amount"`},
		{"equality filter then sort key", `SELECT id FROM jk.orders WHERE status = 'paid' ORDER BY created_at DESC LIMIT 20`, `"status", "created_at"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := withDDL(rank(tc.sql), tc.cols)
			if c == nil {
				t.Fatalf("no index on (%s) drafted for %s", tc.cols, tc.sql)
			}
			if !c.Rankable || c.Rank == nil || *c.Rank != 1 || c.ProjectionMethod == nil || *c.ProjectionMethod != queryrunner.IndexProjectionHypopg || c.CostDelta == nil || *c.CostDelta >= 0 {
				t.Fatalf("want a hypopg-ranked rank-1 saving: %+v", c)
			}
			// Real DDL: built, the planner uses it.
			stmt := queryrunner.ExtractCreateIndexSQL(*c.Ddl)
			name := strings.Trim(strings.Fields(stmt)[2], `"`)
			if _, err := pool.Exec(ctx, stmt+"; ANALYZE jk.orders"); err != nil {
				t.Fatalf("build %s: %v", stmt, err)
			}
			defer func() { _, _ = pool.Exec(ctx, `DROP INDEX jk."`+name+`"; ANALYZE jk.orders`) }()
			var plan string
			rows, err := pool.Query(ctx, "EXPLAIN "+tc.sql)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var line string
				_ = rows.Scan(&line)
				plan += line + "\n"
			}
			rows.Close()
			if !strings.Contains(plan, name) {
				t.Fatalf("planner does not use %s:\n%s", name, plan)
			}
		})
	}

	// customers.id is the primary key: its join key is covered, so there is
	// neither DDL nor a join-key finding standing for it.
	const covered = `SELECT c.country, count(*) FROM jk.orders o JOIN jk.customers c ON c.id = o.customer_id GROUP BY c.country`
	for _, c := range rank(covered).Candidates {
		if c.Ddl != nil && strings.Contains(*c.Ddl, `ON "jk"."customers" ("id")`) {
			t.Fatalf("drafted an index the primary key already provides: %s", *c.Ddl)
		}
	}
	inv, err := svc.Create(reqCtx, &investigations.CreateInvestigationPayload{Title: "covered", SQL: covered})
	if err != nil {
		t.Fatal(validationMessage(err))
	}
	for _, f := range inv.Explain.Findings {
		if f.Relation != nil && *f.Relation == "customers" && slices.Contains(f.Evidence, "join_key=id") {
			t.Fatalf("a covered join key is still reported: %+v", f)
		}
	}
}
