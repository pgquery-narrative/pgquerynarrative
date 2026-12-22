package queryrunner

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

func neverNoOp(string, string) bool { return false }

func TestExpressionIndexKeys(t *testing.T) {
	cases := []struct {
		filter, alias string
		want          []string // key texts, in order; nil = no expression index
		pattern       bool     // last key gets text_pattern_ops
	}{
		{filter: `(lower(email) = 'a@b.c'::text)`, want: []string{"lower(email)"}},
		{filter: `(lower(c.email) = 'a@b.c'::text)`, alias: "c", want: []string{"lower(email)"}},
		{filter: `('a@b.c'::text = lower(email))`, want: []string{"lower(email)"}},
		{filter: `(lower(email) = ANY ('{a,b}'::text[]))`, want: []string{"lower(email)"}},
		{filter: `((payload ->> 'ref'::text) = 'ad'::text) AND ((payload ->> 'page'::text) = '/p/42'::text)`, want: []string{"payload ->> 'ref'::text", "payload ->> 'page'::text"}},
		{filter: `(((name || ' '::text) || country) = 'x'::text)`, want: []string{"(name || ' '::text) || country"}},
		{filter: `((code)::integer = 42)`, want: []string{"code::int"}},
		{filter: `((id)::text ~~ '4242%'::text)`, want: []string{"id::text"}, pattern: true},
		{filter: `(upper(name) ~~ 'AB%'::text)`, want: []string{"upper(name)"}, pattern: true},
		{filter: `(abs(balance) > '990'::numeric)`, want: []string{"abs(balance)"}},
		// Equality keys lead; one range key may follow.
		{filter: `((amount * 1.2) > 5::numeric) AND (lower(email) = 'x'::text)`, want: []string{"lower(email)", "amount * 1.2"}},
		{filter: `(lower(email) = $1)`, want: []string{"lower(email)"}},

		// Declined.
		{filter: `(email = 'x'::text)`},                         // bare column: a plain index serves it
		{filter: `(upper(name) ~~ '%AB'::text)`},                // leading wildcard
		{filter: `(upper(name) ~~* 'ab%'::text)`},               // ILIKE
		{filter: `(lower(email) = lower(c.other))`, alias: "o"}, // no constant side
		{filter: `(lower(c.email) = 'x'::text)`, alias: "o"},    // another relation's column
		{filter: `((lower(email) || $1) = 'x'::text)`},          // parameter inside the expression
		{filter: `(hashed SubPlan 1)`},                          // plan text, not SQL
		{filter: `(amount > (InitPlan 1).col1)`},                // plan text, not SQL
		{filter: `((lower(email) = 'x'::text) OR (id = 1))`},    // OR: no single index key
		{filter: `(lower(email) IS NULL)`},                      // not a comparison
		{filter: `(lower(email) <> 'x'::text)`},                 // <> is not a btree search operator
		{filter: `((ctid)::text = 'x'::text)`},                  // system column
	}
	for _, c := range cases {
		keys := expressionIndexKeys(c.filter, c.alias, neverNoOp)
		var got []string
		for _, k := range keys {
			got = append(got, k.text)
		}
		if strings.Join(got, " | ") != strings.Join(c.want, " | ") {
			t.Errorf("%s: keys %q, want %q", c.filter, got, c.want)
			continue
		}
		if len(keys) > 0 && keys[len(keys)-1].pattern != c.pattern {
			t.Errorf("%s: pattern=%v, want %v", c.filter, keys[len(keys)-1].pattern, c.pattern)
		}
	}
}

// Each key records its whole conjunct, unqualified: the predicate ranking
// executes to count matching rows.
func TestExpressionIndexKeyPredicates(t *testing.T) {
	for filter, want := range map[string]string{
		`(lower(c.email) = 'a@b.c'::text)`:         "lower(email) = 'a@b.c'::text",
		`('a@b.c'::text = lower(c.email))`:         "'a@b.c'::text = lower(email)",
		`(lower(c.email) = ANY ('{a,b}'::text[]))`: "lower(email) = ANY('{a,b}'::text[])",
		`((c.id)::text ~~ '4242%'::text)`:          "id::text ~~ '4242%'::text",
		`((c.payload ->> 'ref'::text) = 'ad'::text) AND ((c.payload ->> 'page'::text) = '/p/42'::text)`: "(payload ->> 'ref'::text) = 'ad'::text AND (payload ->> 'page'::text) = '/p/42'::text",
		// Both bounds of a range are index conditions; another column's is not.
		`(((c.ts)::date >= '2024-03-01'::date) AND ((c.ts)::date <= '2024-03-07'::date) AND (c.id > 5))`: "ts::date >= '2024-03-01'::date AND ts::date <= '2024-03-07'::date",
	} {
		f := PlanFinding{NodeType: "Seq Scan", Schema: "w", Relation: "t", Alias: "c", IsSeqScan: true, Category: CategorySeqScan, Filter: filter}
		got, ok := expressionIndexFinding(f, tableCatalogStats{EstimatedRows: 200000, TotalBytes: 50 << 20}, neverNoOp)
		if !ok || !slices.Contains(got.Evidence, "Filter="+want) {
			t.Errorf("%s: evidence %q, want Filter=%s", filter, got.Evidence, want)
		}
	}
}

// A cast the planner sees through (varchar to text) is a bare column for
// index purposes; a real conversion (bigint to text) is an expression.
func TestExpressionIndexKeysNoOpCast(t *testing.T) {
	noOp := func(col, typ string) bool { return col == "region" && typ == "text" }
	if keys := expressionIndexKeys(`((region)::text = 'North'::text)`, "", noOp); len(keys) != 0 {
		t.Fatalf("no-op cast drafted %q", keys[0].text)
	}
	if keys := expressionIndexKeys(`((id)::text = '42'::text)`, "", noOp); len(keys) != 1 || keys[0].text != "id::text" {
		t.Fatalf("real cast: %+v", keys)
	}
}

func TestExpressionIndexFinding(t *testing.T) {
	big := tableCatalogStats{EstimatedRows: 200000, TotalBytes: 50 << 20}
	f := PlanFinding{NodeType: "Seq Scan", Schema: "w", Relation: "customers", Alias: "customers", IsSeqScan: true,
		Category: CategorySeqScan, Filter: `(lower(email) = 'a@b.c'::text)`, RelatedColumns: []string{"email"}}

	got, ok := expressionIndexFinding(f, big, neverNoOp)
	if !ok {
		t.Fatal("no expression finding")
	}
	ddl := got.IndexAdvice.CandidateDDL
	if !regexp.MustCompile(`\nCREATE INDEX CONCURRENTLY idx_customers_email_expr_[0-9a-f]{8} ON w\.customers USING btree \(lower\(email\)\);$`).MatchString(ddl) {
		t.Fatalf("ddl: %s", ddl)
	}
	if !regexp.MustCompile(`^CREATE INDEX idx_customers_email_expr_[0-9a-f]{8} ON w\.customers USING btree \(lower\(email\)\)$`).MatchString(ExtractCreateIndexSQL(ddl)) {
		t.Fatalf("hypopg statement: %q", ExtractCreateIndexSQL(ddl))
	}
	// Another expression over the same column gets another name.
	other := f
	other.Filter = `(upper(email) = 'A@B.C'::text)`
	o, _ := expressionIndexFinding(other, big, neverNoOp)
	if indexName(o.IndexAdvice.CandidateDDL) == indexName(ddl) {
		t.Fatalf("two expressions share index name %s", indexName(ddl))
	}
	if strings.Contains(got.Message, "'") || strings.Contains(got.Message, "lower") {
		t.Fatalf("message quotes the expression, which SQL redaction would not withhold: %s", got.Message)
	}
	if got.Category != CategoryIndexCandidate || !hasIndexIssue(got.IndexAdvice.Issues, "expression") {
		t.Fatalf("finding: %+v", got)
	}
	cands := CollectIndexDDLCandidates([]PlanFinding{got})
	if len(cands) != 1 || cands[0].NeedsPredicateRewrite || !cands[0].Expression {
		t.Fatalf("candidate: %+v", cands)
	}
	// The candidate carries the predicate the index serves, unqualified, for
	// ranking to measure.
	if c := cands[0]; c.Schema != "w" || c.Relation != "customers" || c.Predicate != "lower(email) = 'a@b.c'::text" {
		t.Fatalf("measured predicate: %q.%q %q", c.Schema, c.Relation, c.Predicate)
	}
	// An unmeasured hypopg projection of an expression index is shown, not ranked.
	proj := IndexProjection{Method: IndexProjectionHypopg, Available: true, BaselineCost: 100, ProjectedCost: 10, CostDelta: -90}
	sc := ScoreIndexProjection(cands[0], proj)
	if sc.Rankable || sc.CostDelta != -90 || !strings.Contains(sc.Rationale, "Not ranked") {
		t.Fatalf("scored: %+v", sc)
	}
	if rec := RankingRecommendation(RankScoredCandidates([]ScoredCandidate{sc}), 0); !strings.Contains(rec, "default selectivity") {
		t.Fatalf("recommendation: %q", rec)
	}
	// Measured: ranked only when no more rows match than the planner assumed.
	for _, tc := range []struct {
		sel  ExpressionSelectivity
		rank bool
		say  string
	}{
		{ExpressionSelectivity{AssumedRows: 1000, MatchedRows: 3}, true, "Ranked on a measured bound: 3 rows match the indexed predicate and the planner, with no statistics on the expression, assumed 1.0K"},
		{ExpressionSelectivity{AssumedRows: 1000, MatchedRows: 1000}, true, "Ranked on a measured bound"},
		{ExpressionSelectivity{AssumedRows: 1000, MatchedRows: 3}, true, "this projection of no saving understates the index"},
		{ExpressionSelectivity{AssumedRows: 1000, MatchedRows: 1001}, false, "Not ranked: more than 1.0K rows match"},
		{ExpressionSelectivity{AssumedRows: 0.4, MatchedRows: 1}, false, "Not ranked: more than 0 rows match"},
	} {
		c, p := cands[0], proj
		c.Selectivity = &tc.sel
		if strings.Contains(tc.say, "no saving") {
			p.ProjectedCost, p.CostDelta = 100, 0
		}
		sc := ScoreIndexProjection(c, p)
		if sc.Rankable != tc.rank || !strings.Contains(sc.Rationale, tc.say) {
			t.Errorf("%+v: rankable=%v %s", tc.sel, sc.Rankable, sc.Rationale)
		}
	}

	// Pattern keys get text_pattern_ops; a partitioned parent gets no CONCURRENTLY.
	p := f
	p.Filter = `(upper(name) ~~ 'AB%'::text)`
	part := big
	part.ParentSchema, part.ParentRelation = "w", "customers_parent"
	got, ok = expressionIndexFinding(p, part, neverNoOp)
	if !ok || !regexp.MustCompile(`\nCREATE INDEX idx_customers_parent_name_expr_[0-9a-f]{8} ON w\.customers_parent USING btree \(upper\(name\) text_pattern_ops\);$`).MatchString(got.IndexAdvice.CandidateDDL) {
		t.Fatalf("pattern/partition ddl: %+v", got.IndexAdvice)
	}
	if !strings.Contains(got.IndexAdvice.PotentialBenefit, "default selectivity") {
		t.Fatalf("range/pattern key should carry the hypopg statistics caveat: %s", got.IndexAdvice.PotentialBenefit)
	}

	// An existing index on the same expression: nothing to draft.
	withIdx := big
	withIdx.Indexes = []IndexDefinition{{Name: "customers_lower_email", IsValid: true,
		Definition: `CREATE INDEX customers_lower_email ON w.customers USING btree (lower(email))`}}
	if _, ok := expressionIndexFinding(f, withIdx, neverNoOp); ok {
		t.Fatal("drafted a duplicate of an existing expression index")
	}
	castIdx := big
	castIdx.Indexes = []IndexDefinition{{Name: "orders_code_int", IsValid: true,
		Definition: `CREATE INDEX orders_code_int ON w.customers USING btree (((code)::integer))`}}
	c := f
	c.Filter = `((code)::integer = 42)`
	if _, ok := expressionIndexFinding(c, castIdx, neverNoOp); ok {
		t.Fatal("drafted a duplicate of an existing cast expression index")
	}

	// Small tables, non-seq-scan nodes and a literal ';' are declined.
	if _, ok := expressionIndexFinding(f, tableCatalogStats{EstimatedRows: 10}, neverNoOp); ok {
		t.Fatal("small table")
	}
	ns := f
	ns.IsSeqScan = false
	if _, ok := expressionIndexFinding(ns, big, neverNoOp); ok {
		t.Fatal("not a seq scan")
	}
	semi := f
	semi.Filter = `((payload ->> 'a;b'::text) = 'x'::text)`
	if _, ok := expressionIndexFinding(semi, big, neverNoOp); ok {
		t.Fatal("drafted DDL that ExtractCreateIndexSQL would cut at ';'")
	}
}

func TestClassifyHypopgFailureNotImmutable(t *testing.T) {
	err := errString("ERROR: hypopg: functions in index expression must be marked IMMUTABLE (SQLSTATE 42P17)")
	if got := classifyHypopgFailure(err); got != IndexFailureNotImmutable {
		t.Fatalf("got %q", got)
	}
	sc := ScoreIndexProjection(ScoredCandidate{Kind: CandidateKindIndexDDL}, IndexProjection{FailureReason: IndexFailureNotImmutable})
	if !sc.Unbuildable || sc.Rankable {
		t.Fatalf("scored: %+v", sc)
	}
}

func indexName(ddl string) string {
	f := strings.Fields(ddl[strings.Index(ddl, "CREATE INDEX"):])
	return f[3]
}

type errString string

func (e errString) Error() string { return string(e) }
