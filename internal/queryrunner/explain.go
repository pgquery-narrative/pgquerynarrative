package queryrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	apperrors "github.com/pgquerynarrative/pgquerynarrative/internal/errors"
)

// PlanFinding highlights a notable node in an EXPLAIN plan.
type PlanFinding struct {
	NodeType      string
	Schema        string
	Relation      string
	EstimatedCost float64
	IsSeqScan     bool
	Category      string
	Confidence    string
	Message       string
	Evidence      []string
	// RelatedColumns lists the filter/sort/join-condition columns implicated by
	// this plan node (normalized, unqualified names), used to relate the finding
	// to existing index definitions during catalog enrichment. Empty when the
	// node carries no analyzable predicate/sort/join condition.
	RelatedColumns []string
	// IndexAdvice carries structured index-recommendation evidence for this
	// finding, populated during catalog enrichment when the relation's index
	// definitions are available. Nil until enriched.
	IndexAdvice *IndexAdvice
	// PartitionsScanned is the Append/Merge Append child count for a
	// CategoryPartitionPruning finding (0 for every other category). EXPLAIN
	// never reports how many sibling partitions the planner pruned at plan
	// time, so catalog enrichment cross-checks this against the parent
	// table's true partition count before deciding the finding is real.
	PartitionsScanned int
	// FilterColumns is the union of columns referenced by every Append/
	// Merge Append child's Filter, for a CategoryPartitionPruning finding
	// only (nil for every other category — this is deliberately separate
	// from RelatedColumns, which would make buildIndexAdvice propose an
	// index from it). A child filtering on some other column (not the
	// partition key) still carries a Filter, so scanning every partition
	// without pruning does not by itself mean the partition-key predicate
	// is missing or non-sargable — catalog enrichment cross-checks this
	// against the parent's actual partition key columns before deciding
	// the finding is real.
	FilterColumns []string
	// Filter and Alias are the scan node's raw Filter text and range-table
	// alias, kept on seq scan findings only so catalog enrichment can draft
	// an expression index from the predicate (see expressionIndexFinding).
	// They are not part of any API response.
	Filter string
	Alias  string
	// IndexKeyFor is "join" or "sort" for a finding keyIndexFindings drafted
	// for a key on another plan node. Such a finding is a claim only an index
	// draft can back, so catalog enrichment drops it unless it yields DDL.
	IndexKeyFor string
}

// Plan finding categories.
const (
	CategorySeqScan          = "seq_scan"
	CategoryHighCost         = "high_cost"
	CategoryCardinality      = "cardinality_misestimate"
	CategorySelectivity      = "low_selectivity"
	CategorySortSpill        = "sort_spill"
	CategoryHashBatches      = "hash_batches"
	CategoryLoopInflation    = "loop_inflation"
	CategoryParallelShortage = "parallel_shortage"
	CategoryPartitionPruning = "partition_pruning"
	CategoryBufferPressure   = "buffer_pressure"
	CategoryStaleStats       = "stale_statistics"
	// CategoryIndexCandidate flags a finding where no existing index covers the
	// implicated columns and a new index is a plausible remedy.
	CategoryIndexCandidate = "index_candidate"
	// CategoryIndexHealth flags a problem with an *existing* index: invalid,
	// unused, a redundant prefix of another index, or overlapping coverage.
	CategoryIndexHealth = "index_health"
)

// IndexDefinition describes one index retrieved from the catalog: its column
// composition (key and INCLUDE columns, in position order), partial-index
// predicate, uniqueness/validity, on-disk size, and live usage counters from
// pg_stat_user_indexes. It is read-only evidence — never a mutation target.
type IndexDefinition struct {
	Name           string
	Definition     string
	KeyColumns     []string
	IncludeColumns []string
	Predicate      string
	IsUnique       bool
	IsPrimary      bool
	IsValid        bool
	SizeBytes      int64
	IndexScans     int64
	TuplesRead     int64
	TuplesFetched  int64
}

// IndexAdvice carries structured, evidence-backed index-recommendation detail
// for a finding: which existing indexes were considered, what issue (if any)
// was detected, the estimated potential benefit, and the write/storage cost of
// acting on the advice.
//
// CandidateDDL is a possible DDL statement FOR EXPERT REVIEW ONLY. Nothing in
// this package — or anywhere else in this codebase — executes it. A human must
// evaluate lock contention, replication lag, and disk headroom before running
// it themselves.
type IndexAdvice struct {
	// RelatedColumns echoes the finding's implicated columns for convenience.
	RelatedColumns []string
	// RelatedIndexes are the existing indexes this advice was evaluated against.
	RelatedIndexes []IndexDefinition
	// Issues classifies the advice, e.g. "no_covering_index", "already_covered",
	// "partial_coverage", "invalid", "low_use", "duplicate_prefix", "overlapping".
	Issues []string
	// PotentialBenefit describes, in plain language, what improves if the advice is followed.
	PotentialBenefit string
	// WriteCost describes the write-amplification cost of the recommended change.
	WriteCost string
	// StorageCost describes the on-disk storage cost (added or freed) of the recommended change.
	StorageCost string
	// CandidateDDL is a draft statement for expert review only; never auto-applied.
	CandidateDDL string
}

// ExplainOptions controls which EXPLAIN options the server emits.
type ExplainOptions struct {
	Analyze bool
	Buffers bool
	// Settings emits EXPLAIN (SETTINGS), which lists planner configuration that
	// differs from the built-in defaults. A plan is only interpretable next to
	// the settings that produced it: random_page_cost, work_mem or
	// enable_seqscan set locally will change the plan and the costs, and reading
	// the plan without them invites wrong conclusions. Free — it costs no extra
	// execution, and emits nothing when everything is default.
	Settings bool
	// GenericPlan emits EXPLAIN (GENERIC_PLAN) so a query carrying positional
	// parameters ($1, $2, ...) — the shape pg_stat_statements stores — can be
	// planned without bind values. Incompatible with Analyze (PostgreSQL 16+).
	GenericPlan bool
}

// ExplainResult is the outcome of EXPLAIN (FORMAT JSON) on a read-only query.
type ExplainResult struct {
	SQL       string
	TotalCost float64
	Plan      json.RawMessage
	Findings  []PlanFinding
	// RequestWallTimeMs is the wall-clock time this process spent issuing the
	// EXPLAIN and parsing the plan — network + planning + (for ANALYZE) execution.
	// It is NOT the query's execution time; see ServerExecutionTimeMs.
	RequestWallTimeMs int64
	// PlanningTimeMs is PostgreSQL's own "Planning Time" for the statement.
	PlanningTimeMs float64
	// ServerExecutionTimeMs is PostgreSQL's own "Execution Time" — non-zero only
	// when ANALYZE actually ran the query.
	ServerExecutionTimeMs float64
	// EvidenceMode is "observed" when ANALYZE produced real timings, else "estimated".
	EvidenceMode string
	// GenericPlan is true when the plan came from EXPLAIN (GENERIC_PLAN) because
	// the query is parameterized — costs and structure are real, but row counts
	// use planner defaults for the unbound params.
	GenericPlan bool
	// NonDefaultSettings lists planner configuration that differs from the
	// built-in defaults on the connection that produced this plan. A plan is only
	// interpretable next to these: random_page_cost or work_mem set locally
	// change both the chosen plan and every cost on screen, so a reader
	// comparing two plans needs to know they were produced under the same
	// settings. Empty when everything is default.
	NonDefaultSettings map[string]string
}

// EvidenceMode values.
const (
	EvidenceEstimated = "estimated"
	EvidenceObserved  = "observed"
)

// Explain runs EXPLAIN (FORMAT JSON) on a validated read-only query and analyzes the plan.
// When analyze is true, uses EXPLAIN (ANALYZE, FORMAT JSON) (executes the query; timeout-guarded).
func (r *Runner) Explain(ctx context.Context, sql string, analyze bool) (*ExplainResult, error) {
	if analyze && !r.allowExplainAnalyze {
		return nil, apperrors.ErrExplainAnalyzeDisabled
	}
	if err := r.activeValidator(ctx).Validate(sql); err != nil {
		return nil, fmt.Errorf("query validation failed: %w", err)
	}

	innerSQL, _, err := ExtractReadOnlySQL(sql)
	if err != nil {
		return nil, fmt.Errorf("query validation failed: %w", err)
	}

	// A parameterized query ($1, $2, ...) cannot be EXPLAINed with binds here, so
	// fall back to EXPLAIN (GENERIC_PLAN) — which also rules out ANALYZE.
	genericPlan := queryHasPositionalParams(innerSQL)
	if genericPlan {
		analyze = false
	}

	// BUFFERS requires ANALYZE; enable it whenever ANALYZE runs so plans carry I/O evidence.
	explainSQL := buildExplainSQL(innerSQL, ExplainOptions{
		Analyze: analyze, Buffers: analyze, GenericPlan: genericPlan, Settings: true,
	})

	start := time.Now()
	pool := r.activePool(ctx)
	if pool == nil {
		return nil, fmt.Errorf("%w: read-only pool unavailable", apperrors.ErrQueryExecutionFailed)
	}
	// queryCtx is assigned differently per branch below, and
	// enrichExplainFindings after this block reuses whichever one ran.
	var queryCtx context.Context
	var planText string
	if genericPlan {
		// A parameterized EXPLAIN (GENERIC_PLAN) has to reach Postgres verbatim
		// over the simple query protocol — pgx's normal path parses $1 as a bind
		// placeholder and fails with "insufficient arguments" before it is sent.
		text, qctx, cancel, gerr := r.runGenericPlanExplain(ctx, pool, explainSQL)
		queryCtx = qctx
		if cancel != nil {
			defer cancel()
		}
		if gerr != nil {
			if errors.Is(gerr, context.DeadlineExceeded) || (queryCtx != nil && errors.Is(queryCtx.Err(), context.DeadlineExceeded)) {
				return nil, fmt.Errorf("%s: explain exceeded timeout of %v", apperrors.ErrQueryTimeout, r.queryLimit)
			}
			return nil, executionFailed(gerr)
		}
		planText = text
	} else {
		// EXPLAIN — analyzed or not — can run the statement's actual code:
		// PostgreSQL's planner evaluates an IMMUTABLE-declared function at its
		// declared volatility's word, with no further check, and will
		// constant-fold a call with all-constant arguments during planning
		// alone, with no ANALYZE and no row ever fetched. Confirmed against a
		// real PostgreSQL 16: a plain EXPLAIN of a query calling an
		// IMMUTABLE-declared function that itself ran set_config left that
		// setting on the session afterward, with ANALYZE never requested. So
		// every EXPLAIN here, analyzed or not, discards its connection
		// afterward — see discardConn's doc comment in runner.go — never the
		// shared pooled path a "plain EXPLAIN only plans" assumption would
		// otherwise justify.
		conn, err := r.acquireConn(ctx, pool)
		if err != nil {
			return nil, r.acquireFailed(err)
		}
		// The statement's own r.queryLimit clock starts only once the
		// connection is in hand, not from when this call began — see
		// acquireConn's doc comment for why the wait is bounded separately,
		// and discardConn's doc comment for why reusing one window for both
		// would fail the statement for a reason that has nothing to do with
		// the statement.
		var cancel context.CancelFunc
		queryCtx, cancel = context.WithTimeout(ctx, r.queryLimit)
		defer cancel()
		tx, err := conn.BeginTx(queryCtx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			discardConn(conn)
			return nil, executionFailed(err)
		}
		// A closure, not discardConn(conn) directly: a plain call's argument
		// is evaluated immediately at the defer statement, which would miss
		// the conn = nil below. Reading the variable lazily means this
		// no-ops on the success path once that has already discarded it
		// itself, and still catches every early-return error path below.
		defer func() { discardConn(conn) }()
		defer func() { _ = tx.Rollback(queryCtx) }()
		if err := r.applyReplay(queryCtx, tx); err != nil {
			return nil, executionFailed(err)
		}
		if err := tx.QueryRow(queryCtx, explainSQL).Scan(&planText); err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(queryCtx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("%s: explain exceeded timeout of %v", apperrors.ErrQueryTimeout, r.queryLimit)
			}
			// Only statement-caused errors carry PostgreSQL detail (see executionFailed).
			return nil, executionFailed(err)
		}
		if err := tx.Commit(queryCtx); err != nil {
			return nil, apperrors.ErrQueryExecutionFailed
		}
		// The statement is done; discard this connection now, before
		// enrichExplainFindings below acquires its own connections from this
		// same pool. Holding this one through that call would needlessly
		// serialize unrelated work behind a connection that is already done
		// being used, and can self-deadlock a small pool: enrichment would
		// wait for the one connection this call is still holding itself.
		discardConn(conn)
		conn = nil
	}

	elapsed := time.Since(start).Milliseconds()
	parsed, err := parseExplainJSON([]byte(planText))
	if err != nil {
		return nil, apperrors.ErrQueryExecutionFailed
	}

	evidence := EvidenceEstimated
	if analyze && parsed.ServerExecutionTimeMs > 0 {
		evidence = EvidenceObserved
	}

	return &ExplainResult{
		SQL:                   strings.TrimSpace(innerSQL),
		TotalCost:             parsed.TotalCost,
		Plan:                  parsed.PlanJSON,
		Findings:              r.enrichExplainFindings(queryCtx, parsed.Findings),
		RequestWallTimeMs:     elapsed,
		PlanningTimeMs:        parsed.PlanningTimeMs,
		ServerExecutionTimeMs: parsed.ServerExecutionTimeMs,
		EvidenceMode:          evidence,
		GenericPlan:           genericPlan,
		NonDefaultSettings:    parsed.NonDefaultSettings,
	}, nil
}

func buildExplainSQL(innerSQL string, opts ExplainOptions) string {
	parts := make([]string, 0, 5)
	if opts.Analyze {
		parts = append(parts, "ANALYZE")
		if opts.Buffers {
			parts = append(parts, "BUFFERS")
		}
	} else if opts.GenericPlan {
		parts = append(parts, "GENERIC_PLAN")
	}
	if opts.Settings {
		parts = append(parts, "SETTINGS")
	}
	// VERBOSE includes the scanned relation's schema. Resolving a bare name
	// from the allowlist can confuse an API view with its underlying table.
	parts = append(parts, "VERBOSE", "FORMAT JSON")
	return fmt.Sprintf("EXPLAIN (%s) %s", strings.Join(parts, ", "), innerSQL)
}

// runGenericPlanExplain runs a parameterized EXPLAIN (GENERIC_PLAN) statement
// over the simple query protocol so $1/$2/... are seen by the EXPLAIN parser
// as literal SQL text rather than driver bind placeholders. GENERIC_PLAN
// never executes the query itself, but planning its all-constant
// sub-expressions can still run an IMMUTABLE-declared function's body (see
// the comment in Explain and discardConn's doc comment in runner.go), so
// this connection is discarded afterward like every other EXPLAIN path —
// never released back to the pool.
//
// Returns the context the batch ran under (bound by r.queryLimit from once
// the connection was acquired, independent of how long acquiring itself
// took) and its cancel func, which the caller must invoke — reused for
// enrichExplainFindings's own pool work, which must not start until this
// call's connection has already been discarded.
func (r *Runner) runGenericPlanExplain(ctx context.Context, pool *pgxpool.Pool, explainSQL string) (planText string, queryCtx context.Context, cancel context.CancelFunc, err error) {
	conn, err := r.acquireConn(ctx, pool)
	if err != nil {
		return "", nil, nil, r.acquireFailed(err)
	}
	defer discardConn(conn)
	queryCtx, cancel = context.WithTimeout(ctx, r.queryLimit)

	pgConn := conn.Conn().PgConn()
	batch := "BEGIN TRANSACTION READ ONLY;\n" + r.replayBatchSQL(queryCtx) + explainSQL + ";\nROLLBACK;"
	results, berr := pgConn.Exec(queryCtx, batch).ReadAll()
	if berr != nil {
		return "", queryCtx, cancel, berr
	}
	for _, res := range results {
		if res.Err != nil {
			return "", queryCtx, cancel, res.Err
		}
	}
	// The EXPLAIN is the last statement that returns rows; replay set_config
	// calls before it return rows too.
	for i := len(results) - 1; i >= 0; i-- {
		if res := results[i]; len(res.Rows) > 0 && len(res.Rows[0]) > 0 {
			return string(res.Rows[0][0]), queryCtx, cancel, nil
		}
	}
	return "", queryCtx, cancel, fmt.Errorf("%w: generic-plan explain returned no rows", apperrors.ErrQueryExecutionFailed)
}

var positionalParamRe = regexp.MustCompile(`\$\d`)

// queryHasPositionalParams reports whether sql uses $1/$2/... parameters. A fast
// lexical screen backed by an AST confirmation so dollar-quoted bodies ($tag$...)
// don't false-positive.
func queryHasPositionalParams(sql string) bool {
	if !positionalParamRe.MatchString(sql) {
		return false
	}
	if _, sel, ok := parseSingleSelect(sql); ok {
		return selectTreeContainsParamRef(sel)
	}
	// Non-SELECT shouldn't reach Explain, but if the AST screen is inconclusive,
	// trust the lexical hit and use GENERIC_PLAN (a bound query is unaffected).
	return true
}

type explainRoot []struct {
	Plan map[string]interface{} `json:"Plan"`
	// Planning Time is present on every EXPLAIN; Execution Time only under ANALYZE.
	PlanningTime  *float64 `json:"Planning Time"`
	ExecutionTime *float64 `json:"Execution Time"`
	// Settings holds planner configuration that differs from the built-in
	// defaults, emitted by EXPLAIN (SETTINGS). Absent when everything is default.
	Settings map[string]string `json:"Settings"`
}

// explainParse is the structured outcome of parsing EXPLAIN (FORMAT JSON).
type explainParse struct {
	TotalCost             float64
	PlanningTimeMs        float64
	ServerExecutionTimeMs float64 // 0 unless ANALYZE ran
	Findings              []PlanFinding
	PlanJSON              json.RawMessage
	NonDefaultSettings    map[string]string
}

// parseExplainJSON extracts total cost, planning/execution time, raw plan JSON,
// and findings from PostgreSQL EXPLAIN (FORMAT JSON) output.
func parseExplainJSON(planBytes []byte) (*explainParse, error) {
	planBytes = json.RawMessage(bytesTrimSpace(planBytes))
	if len(planBytes) == 0 {
		return nil, fmt.Errorf("empty explain output")
	}

	var roots explainRoot
	if err := json.Unmarshal(planBytes, &roots); err != nil {
		return nil, fmt.Errorf("invalid explain json: %w", err)
	}
	if len(roots) == 0 || roots[0].Plan == nil {
		return nil, fmt.Errorf("explain json has no plan")
	}

	root := roots[0].Plan
	out := &explainParse{
		PlanJSON: json.RawMessage(planBytes),
		Findings: collectPlanFindings(root),
	}
	out.TotalCost, _ = asFloat64(root["Total Cost"])
	if roots[0].PlanningTime != nil {
		out.PlanningTimeMs = *roots[0].PlanningTime
	}
	if roots[0].ExecutionTime != nil {
		out.ServerExecutionTimeMs = *roots[0].ExecutionTime
	}
	if len(roots[0].Settings) > 0 {
		out.NonDefaultSettings = roots[0].Settings
	}
	return out, nil
}

func collectPlanFindings(node map[string]interface{}) []PlanFinding {
	var findings []PlanFinding
	rootCost, _ := asFloat64(node["Total Cost"])
	walkPlanNode(node, rootCost, true, &findings)
	return append(findings, keyIndexFindings(node)...)
}

func walkPlanNode(node map[string]interface{}, rootCost float64, isRoot bool, findings *[]PlanFinding) {
	nodeType, _ := node["Node Type"].(string)
	totalCost, _ := asFloat64(node["Total Cost"])
	schema, _ := node["Schema"].(string)
	relation, _ := node["Relation Name"].(string)
	filter, _ := node["Filter"].(string)

	isSeqScan := nodeType == "Seq Scan"
	isHighCost := !isRoot && rootCost > 0 && totalCost >= rootCost*0.5

	actualRows, hasActual := asFloat64(node["Actual Rows"])
	planRows, hasPlan := asFloat64(node["Plan Rows"])
	if hasActual && hasPlan && planRows > 0 {
		ratio := actualRows / planRows
		if ratio >= 10 || ratio <= 0.1 {
			msg := fmt.Sprintf("Cardinality misestimate on %s: planned ~%.0f rows, actual ~%.0f rows (ratio %.1fx)",
				relationOrNode(nodeType, schema, relation), planRows, actualRows, ratio)
			confidence := "medium"
			if ratio >= 100 || ratio <= 0.01 {
				confidence = "high"
			}
			*findings = append(*findings, PlanFinding{
				NodeType:      nodeType,
				Schema:        schema,
				Relation:      relation,
				EstimatedCost: totalCost,
				Category:      CategoryCardinality,
				Confidence:    confidence,
				Message:       msg + " — consider ANALYZE or reviewing predicate selectivity",
				Evidence: []string{
					fmt.Sprintf("Plan Rows=%.0f", planRows),
					fmt.Sprintf("Actual Rows=%.0f", actualRows),
					fmt.Sprintf("ratio=%.1fx", ratio),
				},
				RelatedColumns: relatedColumnsForNode(node),
			})
		}
	}

	if isSeqScan || isHighCost {
		msg, confidence := planFindingMessage(nodeType, schema, relation, filter, totalCost, isSeqScan, node)
		category := CategoryHighCost
		if isSeqScan {
			category = CategorySeqScan
		}
		finding := PlanFinding{
			NodeType:       nodeType,
			Schema:         schema,
			Relation:       relation,
			EstimatedCost:  totalCost,
			IsSeqScan:      isSeqScan,
			Category:       category,
			Confidence:     confidence,
			Message:        msg,
			Evidence:       seqScanEvidence(node, filter),
			RelatedColumns: relatedColumnsForNode(node),
		}
		if isSeqScan {
			finding.Filter = filter
			finding.Alias, _ = node["Alias"].(string)
		}
		*findings = append(*findings, finding)
	}

	*findings = append(*findings, detectPlanSignals(node, nodeType, schema, relation, totalCost)...)

	children, _ := node["Plans"].([]interface{})
	for _, child := range children {
		childMap, ok := child.(map[string]interface{})
		if !ok {
			continue
		}
		walkPlanNode(childMap, rootCost, false, findings)
	}
}

func planFindingMessage(nodeType, schema, relation, filter string, cost float64, isSeqScan bool, node map[string]interface{}) (string, string) {
	target := relation
	if schema != "" && relation != "" {
		target = schema + "." + relation
	} else if target == "" {
		target = "unknown relation"
	}

	if isSeqScan {
		filterLower := strings.ToLower(filter)
		confidence := "medium"
		msg := fmt.Sprintf("Sequential scan on %s (estimated cost %.2f)", target, cost)
		// The literal filter clause is deliberately never embedded in this
		// guidance sentence: Message is trusted, generated text with no
		// caller-controlled content, so a restricted viewer's report can
		// show it without redaction. The filter clause itself — which can
		// contain anything a WHERE predicate can, including this
		// function's own "—" guidance separator — is carried only in
		// Evidence's "Filter="+filter entry (see seqScanEvidence), a
		// separate value that a restricted view drops outright rather than
		// needing to parse apart from safe text.
		switch {
		case strings.Contains(filterLower, "date_trunc") ||
			strings.Contains(filterLower, "extract(") ||
			strings.Contains(filterLower, "date_part(") ||
			strings.Contains(filterLower, "to_char(") ||
			strings.Contains(filterLower, "coalesce(") ||
			columnDateCastRe.MatchString(filterLower):
			confidence = "high"
			msg += " — function-wrapped partition/index key blocks pruning and index use; rewrite as a sargable range predicate"
		case columnTextCastRe.MatchString(filterLower):
			confidence = "high"
			msg += " — casting the column to text blocks index use; compare the column to a typed literal instead"
		case filter == "":
			confidence = "low"
			msg += " — likely acceptable for small or unfiltered scans"
		default:
			if planRows, ok := asFloat64(node["Plan Rows"]); ok && planRows > 0 && planRows < 1000 {
				confidence = "low"
				msg += " — likely acceptable for small or unfiltered scans"
			} else {
				msg += " — consider a btree index on filtered or joined columns"
			}
		}
		return msg, confidence
	}

	return fmt.Sprintf("High-cost %s on %s (estimated cost %.2f, ≥50%% of plan total)", nodeType, target, cost), "high"
}

func relationOrNode(nodeType, schema, relation string) string {
	if relation != "" {
		if schema != "" {
			return schema + "." + relation
		}
		return relation
	}
	return nodeType
}

func asFloat64(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

var (
	// columnDateCastRe matches col::date, (col)::date — how EXPLAIN prints a
	// cast of a column — and the date(col) call, not '2025-01-01'::date.
	columnDateCastRe = regexp.MustCompile(`(?i)(?:^|[^'\w])(?:[a-z_][a-z0-9_.]*\)?::date\b|date\()`)
	// columnTextCastRe matches col::text and (col)::text, not 'North'::text.
	columnTextCastRe = regexp.MustCompile(`(?i)(?:^|[^'\w])[a-z_][a-z0-9_.]*\)?::(?:text|varchar|character|bpchar)\b`)
	// typeCastRe strips PostgreSQL "::type" casts (e.g. "'North'::text") so the
	// column regex below isn't confused by the cast suffix. Multi-word type
	// names must be consumed whole: leaving the tail of
	// "(date)::timestamp with time zone" behind makes "zone" look like the
	// column operand of the following comparison. The optional length modifier
	// can precede the tail, as in "::timestamp(3) with time zone".
	// planStringLiteralRe matches a single-quoted SQL string constant as
	// EXPLAIN deparses it (quotes doubled, optional E/B/X/U& prefix), and an
	// unterminated tail of one, so its contents are never read as identifiers.
	planStringLiteralRe = regexp.MustCompile(`(?i)(?:\b(?:u&|[ebx]))?'(?:[^']|'')*(?:'|$)`)
	typeCastRe          = regexp.MustCompile(`(?i)::[a-z_][a-z0-9_]*(?:\([0-9,\s]+\))?` +
		`(?:\s+(?:with|without)\s+time\s+zone|\s+precision|\s+varying(?:\([0-9,\s]+\))?)?`)
	// filterColumnRe captures identifiers (optionally alias-qualified) adjacent
	// to a comparison operator in a flattened filter expression (parentheses
	// already replaced with spaces): group 1 is the left operand of a symbol
	// operator, group 2 its optional right operand (present for join
	// conditions like "a.id = b.a_id", absent when the right side is a
	// literal), and group 3 the operand of a word operator (IS/LIKE/IN/...)
	// which conventionally has no meaningful right-hand column.
	filterColumnRe = regexp.MustCompile(
		`(?i)\b([a-zA-Z_][a-zA-Z0-9_]*(?:\.[a-zA-Z_][a-zA-Z0-9_]*)?)\s*(?:=|<>|!=|<=|>=|<|>|~~\*?|!~~\*?)\s*([a-zA-Z_][a-zA-Z0-9_]*(?:\.[a-zA-Z_][a-zA-Z0-9_]*)?)?` +
			`|\b([a-zA-Z_][a-zA-Z0-9_]*(?:\.[a-zA-Z_][a-zA-Z0-9_]*)?)\s*(?:IS\b|LIKE\b|ILIKE\b|IN\b|BETWEEN\b)`,
	)
)

// sqlFilterStopwords excludes SQL keywords/literals that can be mistaken for
// column names by filterColumnRe (e.g. "true = false" or chained "IS NOT NULL").
var sqlFilterStopwords = map[string]bool{
	"and": true, "or": true, "not": true, "null": true, "true": true, "false": true,
	"any": true, "all": true, "some": true, "is": true, "in": true, "like": true,
	"ilike": true, "between": true, "exists": true,
}

// extractFilterColumns pulls candidate column names out of a PostgreSQL EXPLAIN
// "Filter"/"Index Cond"/"Recheck Cond"/join-condition expression, e.g.
// "(region = 'North'::text)" -> ["region"]. It is a best-effort heuristic over
// the textual plan representation (Postgres does not emit structured filter
// ASTs in EXPLAIN JSON), so it favors precision over completeness: unmatched
// or ambiguous expressions simply yield no columns rather than a bad guess.
func extractFilterColumns(filter string) []string {
	if strings.TrimSpace(filter) == "" {
		return nil
	}
	// Literals first: their contents are caller data, not columns, and must
	// not leak into RelatedColumns (and from there IndexAdvice and responses
	// shown to viewers without SQL access).
	cleaned := planStringLiteralRe.ReplaceAllString(filter, " ? ")
	cleaned = typeCastRe.ReplaceAllString(cleaned, "")
	cleaned = strings.NewReplacer("(", " ", ")", " ").Replace(cleaned)

	var out []string
	seen := map[string]bool{}
	add := func(raw string) {
		name := normalizeColumnName(raw)
		if name == "" || sqlFilterStopwords[name] {
			return
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, m := range filterColumnRe.FindAllStringSubmatch(cleaned, -1) {
		add(m[1])
		add(m[2])
		add(m[3])
	}
	return out
}

// extractSortColumns reads the "Sort Key" array EXPLAIN JSON emits for Sort
// and incremental-sort nodes, normalizing each entry (stripping ASC/DESC/NULLS
// FIRST/LAST and table qualifiers).
func extractSortColumns(node map[string]interface{}) []string {
	raw, _ := node["Sort Key"].([]interface{})
	var out []string
	for _, v := range raw {
		s, _ := v.(string)
		if name := normalizeColumnName(s); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// extractJoinColumns pulls column names out of a join node's condition fields
// ("Hash Cond", "Merge Cond", "Join Filter"), which use the same textual form
// as "Filter" (e.g. "(a.id = b.a_id)").
func extractJoinColumns(node map[string]interface{}) []string {
	var out []string
	for _, key := range []string{"Hash Cond", "Merge Cond", "Join Filter"} {
		if v, ok := node[key].(string); ok && v != "" {
			out = append(out, extractFilterColumns(v)...)
		}
	}
	return out
}

// relatedColumnsForNode combines filter, index/recheck condition, sort, and
// join columns for a single plan node into one de-duplicated, normalized list.
// This is the set of columns a candidate index for this node would need to cover.
func relatedColumnsForNode(node map[string]interface{}) []string {
	var out []string
	seen := map[string]bool{}
	add := func(cols []string) {
		for _, c := range cols {
			if c != "" && !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	if f, ok := node["Filter"].(string); ok {
		add(extractFilterColumns(f))
	}
	if f, ok := node["Index Cond"].(string); ok {
		add(extractFilterColumns(f))
	}
	if f, ok := node["Recheck Cond"].(string); ok {
		add(extractFilterColumns(f))
	}
	add(extractSortColumns(node))
	add(extractJoinColumns(node))
	return out
}

// normalizeColumnName canonicalizes a column reference extracted from plan
// text: trims whitespace/quotes, strips ASC/DESC/NULLS FIRST/LAST sort
// modifiers, drops a leading table/alias qualifier, and lower-cases the result
// so it can be compared against catalog column names.
func normalizeColumnName(c string) string {
	c = strings.TrimSpace(c)
	for _, suffix := range []string{" NULLS FIRST", " NULLS LAST", " nulls first", " nulls last"} {
		c = strings.TrimSuffix(c, suffix)
	}
	c = strings.TrimSpace(c)
	for _, suffix := range []string{" DESC", " ASC", " desc", " asc"} {
		c = strings.TrimSuffix(c, suffix)
	}
	c = strings.TrimSpace(c)
	c = strings.Trim(c, `"`)
	if idx := strings.LastIndex(c, "."); idx >= 0 && idx < len(c)-1 {
		c = c[idx+1:]
	}
	c = strings.Trim(c, `"`)
	c = strings.ToLower(strings.TrimSpace(c))
	if c == "" {
		return ""
	}
	for _, r := range c {
		if !(r == '_' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return ""
		}
	}
	return c
}

// isColumnPrefix reports whether cols matches (as a set, order-insensitive —
// equality predicates can appear in any order within the same leftmost prefix)
// the leading len(cols) entries of keyColumns. Used both to check whether an
// existing index covers a finding's implicated columns, and to detect one
// index being a redundant leftmost prefix of another.
func isColumnPrefix(cols, keyColumns []string) bool {
	if len(cols) == 0 || len(cols) > len(keyColumns) {
		return false
	}
	want := make(map[string]bool, len(cols))
	for _, c := range cols {
		want[c] = true
	}
	got := make(map[string]bool, len(cols))
	for _, c := range keyColumns[:len(cols)] {
		got[c] = true
	}
	if len(want) != len(got) {
		return false
	}
	for k := range want {
		if !got[k] {
			return false
		}
	}
	return true
}

// sameColumnSet reports whether a and b contain exactly the same columns,
// regardless of order.
func sameColumnSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, c := range a {
		set[c] = true
	}
	for _, c := range b {
		if !set[c] {
			return false
		}
	}
	return true
}

// inferSingleTableRelation finds the schema/relation of the sole underlying
// table scan beneath a node that carries no "Relation Name" of its own (e.g.
// a Sort or Gather Merge directly above a scan). Returns ("", "") when the
// subtree touches zero or more than one base table, since a filter/sort
// finding can only be attributed to a table when there is exactly one.
func inferSingleTableRelation(node map[string]interface{}) (schema, relation string) {
	type relKey struct{ schema, relation string }
	seen := map[relKey]bool{}
	var order []relKey
	var walk func(n map[string]interface{})
	walk = func(n map[string]interface{}) {
		if r, _ := n["Relation Name"].(string); r != "" {
			s, _ := n["Schema"].(string)
			k := relKey{s, r}
			if !seen[k] {
				seen[k] = true
				order = append(order, k)
			}
		}
		children, _ := n["Plans"].([]interface{})
		for _, c := range children {
			if cm, ok := c.(map[string]interface{}); ok {
				walk(cm)
			}
		}
	}
	walk(node)
	if len(order) != 1 {
		return "", ""
	}
	return order[0].schema, order[0].relation
}

// PlanColumnNames returns every filter/sort/join column the current
// extractor finds in a decoded EXPLAIN (FORMAT JSON) document, walking any
// nesting of objects and arrays. Callers use it to re-validate stored
// RelatedColumns that an older extractor may have polluted with string
// literal tokens.
func PlanColumnNames(plan any) map[string]bool {
	out := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch n := v.(type) {
		case map[string]any:
			if _, ok := n["Node Type"]; ok {
				for _, c := range relatedColumnsForNode(n) {
					out[c] = true
				}
			}
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, child := range n {
				walk(child)
			}
		}
	}
	walk(plan)
	return out
}
