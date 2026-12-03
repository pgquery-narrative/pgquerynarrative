package design

import (
	. "goa.design/goa/v3/dsl"
)

var RunQueryPayload = Type("RunQueryPayload", func() {
	Attribute("sql", String, "SQL query to execute", func() {
		MinLength(1)
		MaxLength(10000)
		Pattern("^[^;]+;*\\s*$")
	})
	Attribute("limit", Int32, "Maximum number of rows to return", func() {
		Default(100)
		Minimum(1)
		Maximum(1000)
	})
	Attribute("connection_id", String, "Optional connection ID; defaults to server default connection")
	Required("sql")
})

var RunQueryResult = Type("RunQueryResult", func() {
	Attribute("columns", ArrayOf(ColumnInfo))
	Attribute("rows", ArrayOf(ArrayOf(Any)))
	Attribute("row_count", Int32)
	Attribute("execution_time_ms", Int64)
	Attribute("limit", Int32)
	Attribute("chart_suggestions", ArrayOf(ChartSuggestion), "Suggested chart types based on result shape")
	Attribute("period_comparison", ArrayOf(PeriodComparisonItem), "Period-over-period comparison when result has time + measure columns")
	Attribute("period_current_label", String, "Label for current period when period_comparison is present (e.g. date or month)")
	Attribute("period_previous_label", String, "Label for previous period")
	Required("columns", "rows", "row_count", "execution_time_ms", "limit")
})

// PeriodComparisonItem is one measure's current vs previous period (e.g. this month vs last month).
var PeriodComparisonItem = Type("PeriodComparisonItem", func() {
	Attribute("measure", String, "Measure column name")
	Attribute("current", Float64, "Current period value")
	Attribute("previous", Float64, "Previous period value")
	Attribute("change", Float64, "Absolute change (current - previous)")
	Attribute("change_percentage", Float64, "Percent change vs previous")
	Attribute("trend", String, "up, down, or flat")
	Required("measure", "current", "trend")
})

// ChartSuggestion describes a chart type suggested from the query result shape.
var ChartSuggestion = Type("ChartSuggestion", func() {
	Attribute("chart_type", String, "Chart type identifier: bar, line, pie, area, table")
	Attribute("label", String, "Human-readable label")
	Attribute("reason", String, "Why this chart fits the data")
	Required("chart_type", "label", "reason")
})

var ColumnInfo = Type("ColumnInfo", func() {
	Attribute("name", String)
	Attribute("type", String)
	Required("name", "type")
})

var ValidationError = Type("ValidationError", func() {
	Attribute("name", String)
	Attribute("message", String)
	Attribute("code", String)
	Required("name", "message")
})

var NotFoundError = Type("NotFoundError", func() {
	Attribute("name", String)
	Attribute("message", String)
	Attribute("code", String)
	Required("name", "message")
})

var SaveQueryPayload = Type("SaveQueryPayload", func() {
	Attribute("name", String, func() {
		MinLength(1)
		MaxLength(200)
	})
	Attribute("sql", String, func() {
		MinLength(1)
		MaxLength(10000)
	})
	Attribute("description", String, func() {
		MaxLength(500)
	})
	Attribute("tags", ArrayOf(String))
	Attribute("connection_id", String, "Optional connection ID; defaults to server default connection")
	Required("name", "sql")
})

var SavedQuery = Type("SavedQuery", func() {
	Attribute("id", String, func() {
		Format(FormatUUID)
	})
	Attribute("name", String)
	Attribute("sql", String)
	Attribute("description", String)
	Attribute("tags", ArrayOf(String))
	Attribute("connection_id", String)
	Attribute("created_at", String, func() {
		Format(FormatDateTime)
	})
	Attribute("updated_at", String, func() {
		Format(FormatDateTime)
	})
	Required("id", "name", "sql", "connection_id", "created_at", "updated_at")
})

var SavedQueryList = Type("SavedQueryList", func() {
	Attribute("items", ArrayOf(SavedQuery))
	Attribute("limit", Int32)
	Attribute("offset", Int32)
	Required("items", "limit", "offset")
})

var ExplainQueryPayload = Type("ExplainQueryPayload", func() {
	Attribute("sql", String, "Read-only SQL to explain (SELECT or WITH)", func() {
		MinLength(1)
		MaxLength(10000)
		Pattern("^[^;]+;*\\s*$")
	})
	Attribute("analyze", Boolean, "When true, run EXPLAIN (ANALYZE, FORMAT JSON) instead of estimate-only", func() {
		Default(false)
	})
	Attribute("connection_id", String, "Optional connection ID; defaults to server default connection")
	Required("sql")
})

var ExplainQueryResult = Type("ExplainQueryResult", func() {
	Attribute("sql", String, "The inner read-only SQL that was explained")
	Attribute("total_cost", Float64, "Estimated total cost from the root plan node")
	Attribute("plan", Any, "Raw EXPLAIN (FORMAT JSON) output")
	Attribute("findings", ArrayOf(PlanFinding), "Notable plan nodes (seq scans, high-cost operators)")
	Attribute("diagnosis", PlanDiagnosis, "Verdict-first rollup of findings into ranked causes")
	Attribute("generic_plan", Boolean, "True when the plan came from EXPLAIN (GENERIC_PLAN) because the query is parameterized ($1, $2, ...)")
	Attribute("request_wall_time_ms", Int64, "Wall-clock time this server spent issuing the EXPLAIN and parsing the plan — network + planning + (for ANALYZE) execution. NOT the query's execution time.")
	Attribute("planning_time_ms", Float64, "PostgreSQL's own Planning Time for the statement")
	Attribute("server_execution_time_ms", Float64, "PostgreSQL's own Execution Time — non-zero only when ANALYZE actually ran the query")
	Attribute("evidence_mode", String, "estimated (plan only) or observed (ANALYZE timings)", func() {
		Enum("estimated", "observed")
	})
	Required("sql", "total_cost", "plan", "findings", "request_wall_time_ms", "evidence_mode")
})

// PlanDiagnosisCause is one distinct, deduplicated reason a query is slow.
var PlanDiagnosisCause = Type("PlanDiagnosisCause", func() {
	Attribute("category", String, "Finding category, e.g. partition_pruning, sort_spill")
	Attribute("title", String, "Deduplicated, human headline for this cause")
	Attribute("detail", String, "One-line explanation")
	Attribute("fix", String, "Short imperative fix; empty when there is no generic fix")
	Attribute("severity", String, "blocker | contributing")
	Attribute("cost_share", Float64, "0..1 share of plan cost attributable to this cause")
	Attribute("occurrences", Int, "Raw findings that rolled into this cause")
	Attribute("node_types", ArrayOf(String), "Distinct plan node types involved")
	Attribute("evidence", ArrayOf(String), "Up to five sample raw finding messages")
	Required("category", "title", "severity")
})

// PlanDiagnosisIncidental is the collapsed line for schema-hygiene noise.
var PlanDiagnosisIncidental = Type("PlanDiagnosisIncidental", func() {
	Attribute("count", Int, "Raw findings rolled up")
	Attribute("summary", String, "One-line explanation of why these are set aside")
	Attribute("categories", ArrayOf(String), "Categories represented")
	Required("count", "summary")
})

// PlanDiagnosis collapses hundreds of repetitive findings into the small set of
// distinct, ranked causes a human would name.
var PlanDiagnosis = Type("PlanDiagnosis", func() {
	Attribute("headline", String, "Short root-cause label")
	Attribute("summary", String, "Two-to-three sentence verdict with concrete numbers")
	Attribute("root_cause", PlanDiagnosisCause, "The single highest-leverage cause")
	Attribute("causes", ArrayOf(PlanDiagnosisCause), "Ranked causes, root first (excludes incidental)")
	Attribute("incidental", PlanDiagnosisIncidental, "Rolled-up schema-hygiene noise")
	Attribute("raw_count", Int, "Number of findings before rollup")
	Required("raw_count")
})

// StatStatementRow is one entry from pg_stat_statements.
var StatStatementRow = Type("StatStatementRow", func() {
	Attribute("queryid", String, "Normalized query identifier when available")
	Attribute("query", String, "Query text (truncated)")
	Attribute("calls", Int64, "Number of times executed")
	Attribute("total_time_ms", Float64, "Total execution time in milliseconds")
	Attribute("mean_time_ms", Float64, "Mean execution time per call in milliseconds")
	Attribute("rows", Int64, "Total rows retrieved or affected")
	Required("query", "calls", "total_time_ms", "mean_time_ms", "rows")
})

// StatStatementsResult is a ranked list from pg_stat_statements.
var StatStatementsResult = Type("StatStatementsResult", func() {
	Attribute("items", ArrayOf(StatStatementRow))
	Attribute("order_by", String, "Sort key used: total_time, mean_time, or calls")
	Attribute("limit", Int32)
	Required("items", "order_by", "limit")
})

// IndexDefinition describes an existing index considered by the advisor.
var IndexDefinition = Type("IndexDefinition", func() {
	Attribute("name", String, "Index name")
	Attribute("definition", String, "pg_get_indexdef text")
	Attribute("key_columns", ArrayOf(String), "Key columns in position order")
	Attribute("include_columns", ArrayOf(String), "INCLUDE columns")
	Attribute("predicate", String, "Partial-index predicate when present")
	Attribute("is_unique", Boolean)
	Attribute("is_primary", Boolean)
	Attribute("is_valid", Boolean)
	Attribute("size_bytes", Int64)
	Attribute("index_scans", Int64)
	Attribute("tuples_read", Int64)
	Attribute("tuples_fetched", Int64)
	Required("name", "definition", "is_unique", "is_primary", "is_valid")
})

// IndexAdvice is structured index-recommendation evidence for a plan finding.
// CandidateDDL is for expert review only and is never auto-applied.
var IndexAdvice = Type("IndexAdvice", func() {
	Attribute("related_columns", ArrayOf(String), "Columns implicated by the finding")
	Attribute("related_indexes", ArrayOf(IndexDefinition), "Existing indexes evaluated")
	Attribute("issues", ArrayOf(String), "Issue codes (e.g. no_covering_index, already_covered)")
	Attribute("potential_benefit", String, "Plain-language benefit if advice is followed")
	Attribute("write_cost", String, "Write-amplification cost of the recommended change")
	Attribute("storage_cost", String, "On-disk storage cost of the recommended change")
	Attribute("candidate_ddl", String, "Draft DDL for expert review only; never auto-applied")
})

// PlanFinding highlights a notable node in an EXPLAIN plan.
var PlanFinding = Type("PlanFinding", func() {
	Attribute("node_type", String, "PostgreSQL plan node type (e.g. Seq Scan)")
	Attribute("schema", String, "Schema name when the node scans a relation")
	Attribute("relation", String, "Relation name when applicable")
	Attribute("estimated_cost", Float64, "Planner cost for this node")
	Attribute("is_seq_scan", Boolean, "True when the node is a sequential scan")
	Attribute("category", String, "Finding category (e.g. seq_scan, cardinality_misestimate, sort_spill)")
	Attribute("confidence", String, "Triage confidence: low, medium, or high")
	Attribute("message", String, "Human-readable summary and optional index hint")
	Attribute("evidence", ArrayOf(String), "Raw plan metrics backing this finding (e.g. Plan Rows=8000)")
	Attribute("related_columns", ArrayOf(String), "Filter/join/sort columns implicated by this finding")
	Attribute("index_advice", IndexAdvice, "Structured index advice when catalog enrichment produced it")
	Required("node_type", "is_seq_scan", "message")
})

// RewriteCandidate is a system-generated SQL rewrite suggestion.
var RewriteCandidate = Type("RewriteCandidate", func() {
	Attribute("sql", String, "Candidate rewrite SQL")
	Attribute("rationale", String, "Short explanation of the rewrite")
	Attribute("category", String, "Rewrite category (e.g. function_wrap)")
	Attribute("confidence", String, "Suggestion confidence: low, medium, or high")
	Required("sql", "rationale")
})

// RewriteSuggestionList is the result of suggest_rewrite.
var RewriteSuggestionList = Type("RewriteSuggestionList", func() {
	Attribute("candidates", ArrayOf(RewriteCandidate))
	Attribute("decline_reason", String, "Set when candidates is empty: why the rewriter found nothing to propose")
	Required("candidates")
})

// RankedCandidateBaseline is the original investigation plan metrics.
var RankedCandidateBaseline = Type("RankedCandidateBaseline", func() {
	Attribute("total_cost", Float64, "Baseline total cost")
	Attribute("partitions_scanned", Float64, "Baseline partitions scanned when known")
	Attribute("execution_time_ms", Float64, "Baseline execution time when ANALYZE was used")
})

// RankedCandidate is one scored rewrite or index-DDL suggestion (DDL may carry
// hypopg/heuristic projected cost when available).
var RankedCandidate = Type("RankedCandidate", func() {
	Attribute("kind", String, "sql_rewrite or index_ddl")
	Attribute("rank", Int32, "1-based rank among rankable candidates; 0 when not rankable")
	Attribute("rankable", Boolean, "True when dry-EXPLAIN or projected index metrics are available for ranking")
	Attribute("sql", String, "Candidate rewrite SQL (sql_rewrite). For index_ddl, the exact rewrite the index was projected together with; its cost assumes both are applied")
	Attribute("ddl", String, "Candidate DDL for expert review (index_ddl); never auto-applied")
	Attribute("rationale", String, "Short explanation")
	Attribute("category", String)
	Attribute("confidence", String)
	Attribute("total_cost", Float64, "After-plan or projected total cost")
	Attribute("cost_delta", Float64, "after/projected - baseline total cost (negative is better)")
	Attribute("partitions_scanned", Float64)
	Attribute("partitions_delta", Float64, "after - baseline partitions (negative is better)")
	Attribute("execution_time_ms", Float64, "After-plan timing when ANALYZE was used")
	Attribute("improved", ArrayOf(String), "Structural improvements vs baseline")
	Attribute("projection_method", String, "For index_ddl: hypopg, heuristic, or unavailable")
	Required("kind", "rankable", "rationale")
})

// RankedCandidateList is the result of rank_candidates.
var RankedCandidateList = Type("RankedCandidateList", func() {
	Attribute("baseline", RankedCandidateBaseline)
	Attribute("candidates", ArrayOf(RankedCandidate))
	Attribute("recommendation", String, "Set when no candidate is recommended (e.g. none improved on the baseline plan); empty when a Rank 1 candidate exists")
	Required("candidates")
})

// ComparePlansPayload compares before and after EXPLAIN plans.
var ComparePlansPayload = Type("ComparePlansPayload", func() {
	Attribute("before_sql", String, "Original SQL to explain", func() {
		MinLength(1)
		MaxLength(10000)
		Pattern("^[^;]+;*\\s*$")
	})
	Attribute("after_sql", String, "Candidate SQL to explain", func() {
		MinLength(1)
		MaxLength(10000)
		Pattern("^[^;]+;*\\s*$")
	})
	Attribute("analyze", Boolean, "Run EXPLAIN ANALYZE when enabled server-side", func() {
		Default(false)
	})
	Attribute("verify_results", Boolean, "Execute both queries to check result equivalence: an order-independent fingerprint over every row (count, then sum and XOR of two independent 64-bit per-row hashes: 128 bits), falling back to COUNT(*) plus a bounded deterministic sample when fingerprinting fails. This is verification, not proof: column names, types and ORDER BY are not part of the fingerprint. Requires the `query` permission on the connection; off by default so a compare only plans.", func() {
		Default(false)
	})
	Attribute("timing_runs", Int, "How many times to run each side under ANALYZE before reporting a duration. 1 (the default) reports a single sample; higher values report the median and the observed range, so a claimed speedup does not rest on one run. Ignored unless analyze is true, since only ANALYZE measures anything.", func() {
		Minimum(1)
		Maximum(5)
		Default(1)
	})
	Attribute("connection_id", String, "Optional connection ID")
	Attribute("binds", ArrayOf(String), "Sample bind values for parameterized before/after SQL ($1, $2, ...); substituted for the compare/equivalence run")
	Required("before_sql", "after_sql")
})

// PlanComparisonMetric is one row in a before/after comparison table.
var PlanComparisonMetric = Type("PlanComparisonMetric", func() {
	Attribute("evidence", String, "Metric name (e.g. Execution time)")
	Attribute("before", String, "Before value")
	Attribute("after", String, "After value")
	Attribute("change", String, "Change summary (e.g. −96.3%)")
	Attribute("caveat", String, "How to read this row when the number is easy to over-read (e.g. planner cost is an estimate in arbitrary units, not a time)")
	Required("evidence", "before", "after", "change")
})

// PlanComparisonDiff summarizes structural plan changes.
var PlanComparisonDiff = Type("PlanComparisonDiff", func() {
	Attribute("removed", ArrayOf(String), "Plan nodes removed")
	Attribute("added", ArrayOf(String), "Plan nodes added")
	Attribute("improved", ArrayOf(String), "Improvements detected")
})

// ComparePlansResult is the outcome of comparing two execution plans.
var ComparePlansResult = Type("ComparePlansResult", func() {
	Attribute("before", ExplainQueryResult)
	Attribute("after", ExplainQueryResult)
	Attribute("metrics", ArrayOf(PlanComparisonMetric))
	Attribute("diff", PlanComparisonDiff)
	Attribute("result_checksum_equal", Boolean, "True when results match; false when they differ; omitted/null when unverified")
	Attribute("result_equivalence_status", String, "How far result equivalence was checked", func() {
		Enum("VerifiedEqual", "SampleMatch", "Different", "Unverified", "NotRequested")
	})
	Attribute("result_equivalence_notes", String, "Human-readable equivalence caveats (COUNT(*), sample size, failures)")
	Attribute("result_before_row_count", Int64, "COUNT(*) of before SQL when computable")
	Attribute("result_after_row_count", Int64, "COUNT(*) of after SQL when computable")
	Attribute("result_sample_rows", Int32, "Rows compared in the multiset sample")
	Required("before", "after", "metrics", "diff")
})

// StatSnapshot captures pg_stat_statements context for an investigation.
var StatSnapshot = Type("StatSnapshot", func() {
	Attribute("queryid", String)
	Attribute("calls", Int64)
	Attribute("mean_time_ms", Float64)
	Attribute("total_time_ms", Float64)
	Attribute("rows", Int64)
})

// PostgRESTRequest is the sanitized provenance of the PostgREST read request an
// investigation was opened from. Only the method, path, database role and timings
// are kept: request headers, cookies and JWT claims are never stored.
var PostgRESTRequest = Type("PostgRESTRequest", func() {
	Attribute("method", String, "HTTP method of the captured request (GET or HEAD)")
	Attribute("endpoint", String, "Request path without query string, e.g. /orders_daily")
	Attribute("role", String, "Database role PostgREST executed the request as")
	Attribute("search_path", String, "search_path PostgREST set for the request")
	Attribute("query_id", String, "PostgreSQL query identifier, when the log line carried one")
	Attribute("http_duration_ms", Float64, "Client-measured HTTP request time (ms), as supplied at intake. Wire and PostgREST time, not database time.")
	Attribute("server_timing_transaction_ms", Float64, "PostgREST Server-Timing 'transaction' stage (ms): the whole database transaction, including role and settings setup")
	Attribute("statement_duration_ms", Float64, "PostgreSQL's logged duration for the main request statement's execute phase (ms). Excludes parse and bind, where a custom plan is planned.")
	Attribute("replay_limitations", ArrayOf(String), "What the replay does not reproduce. A non-empty list means endpoint equivalence is not claimed.")
	Attribute("session_context_missing", Boolean, "True when the log had no session-context statement for the request (slow-query-only logging): method, endpoint, role and search_path are then empty")
	Attribute("failure", String, "PostgreSQL's error when the request statement failed, e.g. canceling statement due to statement timeout")
	Attribute("prepared_statement", Boolean, "True when PostgREST ran the statement as a named prepared statement, which PostgreSQL may switch to a generic plan. Absent when a failed statement was recovered only from the error context, which does not record the statement's name.")
	Attribute("replay_role", String, "Role every replay of this investigation runs as (SET LOCAL ROLE); empty means the connection's own role")
	Attribute("replay_search_path", String, "search_path every replay applies: the captured schemas this connection allows, in captured order")
	Attribute("request_settings", MapOf(String, String), "Well-known settings the request set (Prefer: timezone, per-role settings); replays apply all but statement_timeout")
	Attribute("generic_plan_total_cost", Float64, "EXPLAIN (GENERIC_PLAN) total cost of the parameterized statement")
	Attribute("plan_cache_note", String, "Whether PostgreSQL is likely to run this statement with the custom plan the replay measured or with the generic plan")
	Required("method", "endpoint", "role", "replay_limitations")
})

// Investigation is a Query Investigation workflow artifact.
// InvestigationCandidate is one rewrite that was tested against the investigation.
var InvestigationCandidate = Type("InvestigationCandidate", func() {
	Attribute("id", String, func() {
		Format(FormatUUID)
	})
	Attribute("candidate_sql", String)
	Attribute("binds", ArrayOf(String), "Sample bind values used for the executed compare, when parameterized")
	Attribute("candidate_explain", ExplainQueryResult)
	Attribute("comparison", ComparePlansResult)
	Attribute("equivalence_status", String, "How far result equivalence was checked", func() {
		Enum("VerifiedEqual", "SampleMatch", "Different", "Unverified", "NotRequested")
	})
	Attribute("cost_delta", Float64, "after - before total cost (negative is better)")
	Attribute("source", String, "manual | suggested | ranked")
	Attribute("is_current", Boolean, "True for the candidate currently attached to the investigation")
	Attribute("created_at", String, func() {
		Format(FormatDateTime)
	})
	Required("id", "candidate_sql", "created_at")
})

var Investigation = Type("Investigation", func() {
	Attribute("id", String, func() {
		Format(FormatUUID)
	})
	Attribute("title", String)
	Attribute("status", String, "open, analyzing, comparing, or complete")
	Attribute("sql", String)
	Attribute("connection_id", String)
	Attribute("query_fingerprint", String)
	Attribute("stat_snapshot", StatSnapshot)
	Attribute("explain", ExplainQueryResult)
	Attribute("candidate_sql", String)
	Attribute("candidate_explain", ExplainQueryResult)
	Attribute("comparison", ComparePlansResult)
	Attribute("report_id", String)
	Attribute("candidates", ArrayOf(InvestigationCandidate), "Every candidate rewrite tested for this investigation, newest first")
	Attribute("binds", ArrayOf(String), "Captured bind values for a parameterized sql ($1, $2, ...); EXPLAIN and compare substitute them")
	Attribute("postgrest_request", PostgRESTRequest, "Set when the investigation was opened from a PostgREST request")
	Attribute("fix_status", String, "proposed | verified | applied | confirmed | regressed | abandoned")
	Attribute("fix_reference", String, "PR or ticket URL for the shipped fix")
	Attribute("fix_applied_at", String, func() {
		Format(FormatDateTime)
	})
	Attribute("fix_baseline_mean_ms", Float64, "Linked-query mean latency (ms) captured when the fix was marked applied")
	Attribute("fix_confirmed_mean_ms", Float64, "Linked-query mean latency (ms) at the most recent post-deploy re-measurement")
	Attribute("fix_measured_at", String, func() {
		Format(FormatDateTime)
	})
	Attribute("created_at", String, func() {
		Format(FormatDateTime)
	})
	Attribute("updated_at", String, func() {
		Format(FormatDateTime)
	})
	Required("id", "title", "status", "sql", "connection_id", "created_at", "updated_at")
})

// UpdateFixPayload advances an investigation's fix lifecycle.
var UpdateFixPayload = Type("UpdateFixPayload", func() {
	Attribute("id", String, func() {
		Format(FormatUUID)
	})
	// "confirmed" and "regressed" are deliberately NOT accepted here: they are
	// post-deployment *measurements* that the regression poller derives from
	// pg_stat_statements, and a hand-set value would be indistinguishable from a
	// measured one. Read them from the investigation's fix_status.
	Attribute("fix_status", String, "Target status: proposed | verified | applied | abandoned (or unchanged). confirmed/regressed are set by post-deploy measurement, not by this endpoint.", func() {
		Enum("proposed", "verified", "applied", "abandoned")
	})
	Attribute("fix_reference", String, "PR or ticket URL", func() {
		MaxLength(2000)
	})
	Required("id")
})

var InvestigationList = Type("InvestigationList", func() {
	Attribute("items", ArrayOf(Investigation))
	Attribute("limit", Int32)
	Attribute("offset", Int32)
	Required("items", "limit", "offset")
})

var CreateInvestigationPayload = Type("CreateInvestigationPayload", func() {
	Attribute("title", String, func() {
		MinLength(1)
		MaxLength(200)
	})
	Attribute("sql", String, func() {
		MinLength(1)
		MaxLength(10000)
		Pattern("^[^;]+;*\\s*$")
	})
	Attribute("connection_id", String)
	Attribute("analyze", Boolean, "Run EXPLAIN ANALYZE (executes the query) instead of an estimate-only plan", func() {
		Default(false)
	})
	Attribute("queryid", String, "Optional pg_stat_statements queryid for context")
	Attribute("calls", Int64)
	Attribute("mean_time_ms", Float64)
	Attribute("total_time_ms", Float64)
	Attribute("rows", Int64)
	Required("title", "sql")
})

// CreateFromPostgRESTPayload opens an investigation from captured PostgREST
// evidence. The log excerpt is parsed server-side and never stored verbatim.
var CreateFromPostgRESTPayload = Type("CreateFromPostgRESTPayload", func() {
	Attribute("title", String, func() {
		MaxLength(200)
	})
	Attribute("connection_id", String)
	Attribute("postgres_log", String, "PostgreSQL log excerpt (stderr, csvlog or jsonlog) for one PostgREST read request, including failed ones. Requires log_min_duration_statement=0 or log_statement=all and log_parameter_max_length=-1; a stderr log_line_prefix must contain the process id as [%p]. Request headers, cookies and JWT claims in the excerpt are discarded, never stored; the log is caller-supplied text with no verification it is authentic, so nothing in it that could impersonate a specific identity is trusted.", func() {
		MinLength(1)
		MaxLength(200000)
	})
	Attribute("server_timing", String, "Optional Server-Timing response header from the same request, e.g. jwt;dur=0.6, transaction;dur=54.8", func() {
		MaxLength(8192)
	})
	Attribute("http_duration_ms", Float64, "Optional client-measured HTTP request time in milliseconds", func() {
		Minimum(0)
	})
	Attribute("analyze", Boolean, "Run EXPLAIN ANALYZE on the captured bind values (executes the query)", func() {
		Default(false)
	})
	Required("postgres_log")
})

var AddCandidatePayload = Type("AddCandidatePayload", func() {
	Attribute("id", String, func() {
		Format(FormatUUID)
	})
	Attribute("candidate_sql", String, func() {
		MinLength(1)
		MaxLength(10000)
		Pattern("^[^;]+;*\\s*$")
	})
	Attribute("analyze", Boolean, func() {
		Default(false)
	})
	Attribute("verify_results", Boolean, "Execute the candidate and the original to check result equivalence. Requires the `query` permission on the connection.", func() {
		Default(false)
	})
	Attribute("binds", ArrayOf(String), "Sample bind values for a parameterized candidate ($1, $2, ...); used only for the compare/equivalence run, not stored")
	Attribute("timing_runs", Int, "How many times to run each side under ANALYZE before reporting a duration, as in a plan comparison. 1 (the default) reports a single sample; higher values report the median and the observed range. Ignored unless analyze is true.", func() {
		Minimum(1)
		Maximum(5)
		Default(1)
	})
	Required("id", "candidate_sql")
})

// WorkspaceOverview is PostgreSQL evidence for the landing dashboard.
var WorkspaceOverview = Type("WorkspaceOverview", func() {
	Attribute("queries_observed", Int64)
	Attribute("database_time_hours", Float64)
	Attribute("queries_attention", Int32)
	Attribute("largest_regression_pct", Float64)
	Attribute("temp_data_written_gb", Float64)
	Attribute("sequential_scans_detected", Int32)
	Attribute("investigations_open", Int32)
	Attribute("reports_generated", Int32)
	Required("queries_observed", "database_time_hours", "queries_attention",
		"largest_regression_pct", "temp_data_written_gb", "sequential_scans_detected",
		"investigations_open", "reports_generated")
})

// RegressionAlert is one entry in the regression inbox.
var RegressionAlert = Type("RegressionAlert", func() {
	Attribute("id", String, func() {
		Format(FormatUUID)
	})
	Attribute("title", String)
	Attribute("query", String)
	Attribute("change_type", String)
	Attribute("change_summary", String)
	Attribute("impact", String, "critical, high, medium, or low")
	Attribute("first_detected_at", String, func() {
		Format(FormatDateTime)
	})
	Attribute("acknowledged", Boolean)
	Attribute("connection_id", String)
	Attribute("queryid", String, "pg_stat_statements queryid when known")
	Attribute("source", String, "poller or demo")
	Attribute("investigation_id", String, "Linked investigation when opened from inbox", func() {
		Format(FormatUUID)
	})
	Attribute("calls", Int64)
	Attribute("mean_time_ms", Float64)
	Attribute("total_time_ms", Float64)
	Attribute("rows", Int64)
	Attribute("occurrences", Int, "How many consecutive polls this regression has been seen")
	Attribute("last_seen_at", String, "Most recent poll that still saw the regression", func() {
		Format(FormatDateTime)
	})
	Attribute("resolved_at", String, "Set when the query returned to baseline and the alert auto-resolved", func() {
		Format(FormatDateTime)
	})
	Attribute("previous_alert_id", String, "The prior alert for this query, when it regressed again after recovering", func() {
		Format(FormatUUID)
	})
	Required("id", "title", "query", "change_type", "change_summary", "impact", "first_detected_at", "acknowledged", "connection_id")
})

var RegressionInbox = Type("RegressionInbox", func() {
	Attribute("items", ArrayOf(RegressionAlert))
	Required("items")
})

// DemoScenario is a guided investigation scenario.
var DemoScenario = Type("DemoScenario", func() {
	Attribute("id", String)
	Attribute("title", String)
	Attribute("problem", String, "Short business problem")
	Attribute("sql", String, "Reproducible query")
	Attribute("candidate_sql", String, "Verified improvement query")
	Attribute("expected_improvement", String, "e.g. 8.4s → 310ms")
	Attribute("category", String, "e.g. function_wrap, partition_pruning, cardinality")
	Required("id", "title", "problem", "sql", "expected_improvement", "category")
})

var DemoScenarioList = Type("DemoScenarioList", func() {
	Attribute("items", ArrayOf(DemoScenario))
	Required("items")
})

// SecurityTrust documents the security posture. Every field reports the
// connection's actual configured/observed state — no substituting a friendlier
// value for a real one (e.g. sslmode=disable must show "disable", never "prefer").
var SecurityTrust = Type("SecurityTrust", func() {
	Attribute("connection_id", String, "The connection this posture reflects")
	Attribute("authentication", String)
	Attribute("connection_mode", String, "Human-readable connection mode, derived from the live read-only probe — never asserted independently of `readonly`")
	Attribute("readonly", Boolean, "Whether the connection's role is confirmed read-only by a live probe")
	Attribute("allowed_schemas", ArrayOf(String))
	Attribute("tenant_isolation", String, "Isolation actually verifiable for the metadata store (row-level security). Physical isolation of the analytical database is a deployment property this endpoint cannot observe and does not claim")
	Attribute("tls", String, "Raw sslmode this connection is configured with (disable/allow/prefer/require/verify-ca/verify-full), reported as-is")
	Attribute("audit_mode", String)
	Attribute("query_timeout_seconds", Int32, "Statement timeout in seconds; 0 means no timeout is enforced")
	Attribute("result_limit", Int32)
	Attribute("explain_analyze", String)
	Attribute("external_llm_data", String)
	Attribute("authorization_state", ArrayOf(String), "Actions the current caller is authorized for on this connection")
	Attribute("analyze_policy", String, "Effective EXPLAIN ANALYZE policy for the current caller on this connection")
	Attribute("last_security_verification", String, "Timestamp of the last recorded security verification, or absent if none has been recorded", func() {
		Format(FormatDateTime)
	})
	Required("connection_id", "authentication", "connection_mode", "readonly", "allowed_schemas", "tenant_isolation",
		"tls", "audit_mode", "query_timeout_seconds", "result_limit",
		"explain_analyze", "external_llm_data", "authorization_state", "analyze_policy")
})
