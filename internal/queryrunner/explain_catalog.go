package queryrunner

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// partitionKeyIdentRe extracts bare identifier tokens from a
// pg_get_partkeydef() column list, e.g. "date" out of "RANGE (date)".
var partitionKeyIdentRe = regexp.MustCompile(`[a-zA-Z_][a-zA-Z0-9_]*`)

type tableCatalogStats struct {
	EstimatedRows   int64
	TotalBytes      int64
	IndexCount      int
	IndexNames      []string
	Indexes         []IndexDefinition
	LastAnalyze     *time.Time
	LastAutoanalyze *time.Time
	// TotalPartitions is the sibling count of this relation's partition parent
	// (0 when the relation is not itself a partition). Used to tell a
	// partition_pruning finding's PartitionsScanned apart from a table that
	// simply has few partitions — see enrichExplainFindings.
	TotalPartitions int
	// PartitionKeyColumns are the parent's partition key column names
	// (normalized, unqualified; empty when the relation is not a partition).
	// A partition_pruning finding is only real when at least one of the
	// scanned leaves' FilterColumns is one of these — a filter on some other
	// column still scans every partition, but there was never a predicate on
	// the partition key to prune with.
	PartitionKeyColumns []string
	// ParentSchema/ParentRelation name this relation's partition parent (empty
	// when the relation is not itself a partition). buildIndexAdvice drafts
	// CREATE INDEX DDL against the parent rather than one physical partition —
	// a parent-level index propagates to every partition, which is what an
	// engineer would actually run instead of one near-duplicate DDL per
	// partition scanned by the query.
	ParentSchema   string
	ParentRelation string
}

// smallTableRowThreshold is the row count below which index recommendations
// are downgraded: sequential scans over small tables are usually optimal.
const smallTableRowThreshold = 1000

// smallTableBytesThreshold treats tiny on-disk relations as small when
// reltuples is missing/zero (common on partitioned parents before ANALYZE
// propagates), so we do not draft CREATE INDEX DDL for empty/demo-sized tables.
const smallTableBytesThreshold int64 = 2 << 20 // 2 MiB

// maxIndexesPerTable bounds how many index definitions are pulled per relation
// so a pathologically over-indexed table can't blow up analysis time.
const maxIndexesPerTable = 25

// lowUseIndexScanThreshold is the pg_stat_user_indexes.idx_scan count at or
// below which a non-unique, non-primary index is flagged as low-use.
const lowUseIndexScanThreshold = 0

// enrichExplainFindings adds table-size, index, and statistics-freshness
// context from the catalog, and suppresses low-value index recommendations.
func (r *Runner) enrichExplainFindings(ctx context.Context, findings []PlanFinding) []PlanFinding {
	if len(findings) == 0 {
		return withoutKeyFindings(findings)
	}
	pool := r.activePool(ctx)
	if pool == nil {
		return withoutKeyFindings(findings)
	}

	type relKey struct {
		schema string
		name   string
	}
	keys := make(map[relKey]struct{})
	resolvedSchemas := make(map[string]string) // relation → schema when EXPLAIN omitted Schema
	for _, f := range findings {
		if f.Relation == "" {
			continue
		}
		schema := f.Schema
		if schema == "" {
			resolved, ok := r.resolveRelationSchema(ctx, pool, f.Relation)
			if !ok {
				continue
			}
			schema = resolved
			resolvedSchemas[f.Relation] = schema
		}
		keys[relKey{schema: schema, name: f.Relation}] = struct{}{}
	}
	if len(keys) == 0 {
		return withoutKeyFindings(findings)
	}

	stats := make(map[relKey]tableCatalogStats, len(keys))
	for k := range keys {
		var row tableCatalogStats
		var partKeyDef *string
		err := pool.QueryRow(ctx, `
			SELECT COALESCE(
			         NULLIF((
			           SELECT SUM(child.reltuples)::bigint
			           FROM pg_inherits i
			           JOIN pg_class child ON child.oid = i.inhrelid
			           WHERE i.inhparent = c.oid
			         ), 0),
			         NULLIF(c.reltuples::bigint, 0),
			         0
			       ),
			       COALESCE(pg_total_relation_size(c.oid), 0),
			       (SELECT COUNT(*)::int FROM pg_index i WHERE i.indrelid = c.oid AND i.indisvalid),
			       s.last_analyze,
			       s.last_autoanalyze,
			       COALESCE((
			         SELECT COUNT(*)::int FROM pg_inherits sib
			         WHERE sib.inhparent = (SELECT self.inhparent FROM pg_inherits self WHERE self.inhrelid = c.oid)
			       ), 0),
			       (SELECT pg_get_partkeydef(self.inhparent) FROM pg_inherits self WHERE self.inhrelid = c.oid),
			       COALESCE((
			         SELECT pn.nspname FROM pg_inherits pi
			         JOIN pg_class pc ON pc.oid = pi.inhparent
			         JOIN pg_namespace pn ON pn.oid = pc.relnamespace
			         WHERE pi.inhrelid = c.oid AND pc.relkind = 'p'
			       ), ''),
			       COALESCE((
			         SELECT pc.relname FROM pg_inherits pi
			         JOIN pg_class pc ON pc.oid = pi.inhparent
			         WHERE pi.inhrelid = c.oid AND pc.relkind = 'p'
			       ), '')
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			LEFT JOIN pg_stat_user_tables s ON s.relid = c.oid
			WHERE n.nspname = $1 AND c.relname = $2
		`, k.schema, k.name).Scan(&row.EstimatedRows, &row.TotalBytes, &row.IndexCount, &row.LastAnalyze, &row.LastAutoanalyze,
			&row.TotalPartitions, &partKeyDef, &row.ParentSchema, &row.ParentRelation)
		if err != nil {
			continue
		}
		if partKeyDef != nil {
			row.PartitionKeyColumns = parsePartitionKeyColumns(*partKeyDef)
		}
		indexes, err := fetchIndexDefinitions(ctx, pool, k.schema, k.name)
		if err == nil {
			row.Indexes = indexes
			for _, idx := range indexes {
				row.IndexNames = append(row.IndexNames, idx.Name)
			}
		}
		stats[k] = row
	}

	out := make([]PlanFinding, len(findings))
	copy(out, findings)
	drop := make([]bool, len(out))
	var exprFindings []PlanFinding
	exprDDL := map[string]bool{}
	for i := range out {
		if out[i].Relation == "" {
			continue
		}
		schema := out[i].Schema
		if schema == "" {
			schema = resolvedSchemas[out[i].Relation]
			if schema != "" {
				out[i].Schema = schema
			}
		}
		st, ok := stats[relKey{schema: schema, name: out[i].Relation}]
		if !ok {
			continue
		}
		if out[i].Category == CategoryPartitionPruning && partitionPruningAlreadyWorked(out[i], st) {
			drop[i] = true
			continue
		}
		out[i] = applyCatalogContext(out[i], st)
		out[i].IndexAdvice = buildIndexAdvice(out[i], st)
		out[i] = promoteIndexCandidateFinding(out[i])
		noOp := func(col, typ string) bool {
			return castIsNoOpInCatalog(ctx, pool, schema, out[i].Relation, col, typ)
		}
		// Every scanned partition yields the same parent-level DDL: keep one.
		if ef, ok := expressionIndexFinding(out[i], st, noOp); ok && !exprDDL[ef.IndexAdvice.CandidateDDL] {
			exprDDL[ef.IndexAdvice.CandidateDDL] = true
			if a := out[i].IndexAdvice; a != nil && hasIndexIssue(a.Issues, "already_covered") && len(a.RelatedIndexes) > 0 {
				a.PotentialBenefit = fmt.Sprintf(
					"existing index %s is on the bare column(s) (%s), but the predicate wraps them in an expression that a plain index cannot serve — see the expression index candidate",
					a.RelatedIndexes[0].Name, strings.Join(a.RelatedColumns, ", "),
				)
			}
			exprFindings = append(exprFindings, ef)
		}
	}
	if anyDropped(drop) {
		kept := out[:0]
		for i, f := range out {
			if !drop[i] {
				kept = append(kept, f)
			}
		}
		out = kept
	}
	out = append(out, exprFindings...)
	// A key finding stands only on the index it drafts.
	kept := out[:0]
	for _, f := range out {
		if f.IndexKeyFor == "" || (f.IndexAdvice != nil && f.IndexAdvice.CandidateDDL != "") {
			kept = append(kept, f)
		}
	}
	out = kept

	// Beyond per-node enrichment, surface health issues with the *existing*
	// indexes on every relation touched by this plan (duplicate prefixes,
	// overlapping coverage, invalid indexes, low-use indexes) — these are
	// evidence-backed but independent of any single plan node.
	reportedTables := make(map[relKey]bool, len(stats))
	for k, st := range stats {
		if reportedTables[k] || len(st.Indexes) == 0 {
			continue
		}
		reportedTables[k] = true
		out = append(out, detectIndexIssues(k.schema, k.name, st.Indexes)...)
	}
	return out
}

// withoutKeyFindings drops the join- and sort-key findings, for a path that
// cannot enrich them into index DDL.
func withoutKeyFindings(findings []PlanFinding) []PlanFinding {
	out := make([]PlanFinding, 0, len(findings))
	for _, f := range findings {
		if f.IndexKeyFor == "" {
			out = append(out, f)
		}
	}
	return out
}

// resolveRelationSchema finds the schema for a relation when EXPLAIN omitted
// the Schema field (common for partition children). Prefers the validator
// allowlist, then any non-system schema.
func (r *Runner) resolveRelationSchema(ctx context.Context, pool *pgxpool.Pool, relation string) (string, bool) {
	if pool == nil || relation == "" {
		return "", false
	}
	preferred := r.allowedSchemaList()
	var schema string
	err := pool.QueryRow(ctx, `
		SELECT n.nspname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
		  AND n.nspname NOT LIKE 'pg_temp_%'
		  AND n.nspname NOT LIKE 'pg_toast_temp_%'
		ORDER BY CASE
			WHEN cardinality($2::text[]) > 0 AND n.nspname = ANY($2::text[]) THEN 0
			ELSE 1
		END, n.nspname
		LIMIT 1
	`, relation, preferred).Scan(&schema)
	if err != nil || schema == "" {
		return "", false
	}
	return schema, true
}

// ResolveColumnType satisfies ColumnTypeResolver: it reports whether
// relation.column's declared type is exactly castType, resolving the relation
// with to_regclass and the type with to_regtype under this runner's replay
// context, so both follow the same search_path the rewritten query will run under
// (never a guess among allowed schemas). Type identity is by OID: a domain
// over a built-in type, or a same-named type in another schema, never
// matches. A column's typmod is irrelevant — casting to the bare type is a
// no-op either way. ok is false when anything cannot be resolved or there is
// no pool.
func (r *Runner) ResolveColumnType(ctx context.Context, relation, column, castType string) (same, ok bool) {
	if r == nil || relation == "" || column == "" || castType == "" {
		return false, false
	}
	pool := r.activePool(ctx)
	if pool == nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, r.queryLimit)
	defer cancel()
	var catalog interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	} = pool
	if replayContextFrom(ctx) != nil {
		conn, err := r.acquireConn(ctx, pool)
		if err != nil {
			return false, false
		}
		// Replay settings include custom GUCs, whose session placeholders
		// survive rollback. Keep the same isolation as query execution.
		defer discardConn(conn)
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return false, false
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := r.applyReplay(ctx, tx); err != nil {
			return false, false
		}
		catalog = tx
	}
	var eq *bool
	err := catalog.QueryRow(ctx, `
		SELECT a.atttypid = pg_catalog.to_regtype($3)
		FROM pg_catalog.pg_attribute a
		WHERE a.attrelid = pg_catalog.to_regclass($1) AND a.attname = $2
		  AND a.attnum > 0 AND NOT a.attisdropped
	`, relation, column, castType).Scan(&eq)
	if err != nil || eq == nil {
		return false, false
	}
	return *eq, true
}

func (r *Runner) allowedSchemaList() []string {
	if r == nil || r.validator == nil {
		return nil
	}
	out := make([]string, 0, len(r.validator.allowedSchemas))
	for s := range r.validator.allowedSchemas {
		out = append(out, s)
	}
	return out
}

// fetchIndexDefinitions retrieves full index metadata for one relation: index
// name and definition, key/INCLUDE columns in position order (via
// pg_get_indexdef per column), the partial-index predicate (if any),
// uniqueness/primary/validity flags, on-disk size, and live usage counters
// from pg_stat_user_indexes. Returns at most maxIndexesPerTable rows.
func fetchIndexDefinitions(ctx context.Context, pool *pgxpool.Pool, schema, table string) ([]IndexDefinition, error) {
	if pool == nil {
		return nil, nil
	}
	rows, err := pool.Query(ctx, `
		SELECT
			ic.relname,
			pg_get_indexdef(i.indexrelid),
			i.indisunique,
			i.indisprimary,
			i.indisvalid,
			COALESCE(pg_relation_size(i.indexrelid), 0),
			COALESCE(s.idx_scan, 0),
			COALESCE(s.idx_tup_read, 0),
			COALESCE(s.idx_tup_fetch, 0),
			COALESCE(pg_get_expr(i.indpred, i.indrelid), ''),
			ARRAY(
				SELECT pg_get_indexdef(i.indexrelid, gs, false)
				FROM generate_series(1, i.indnkeyatts::int) AS gs
			),
			ARRAY(
				SELECT pg_get_indexdef(i.indexrelid, gs, false)
				FROM generate_series(i.indnkeyatts::int + 1, i.indnatts::int) AS gs
			)
		FROM pg_index i
		JOIN pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_class tc ON tc.oid = i.indrelid
		JOIN pg_namespace n ON n.oid = tc.relnamespace
		LEFT JOIN pg_stat_user_indexes s ON s.indexrelid = i.indexrelid
		WHERE n.nspname = $1 AND tc.relname = $2
		ORDER BY ic.relname
		LIMIT $3
	`, schema, table, maxIndexesPerTable)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []IndexDefinition
	for rows.Next() {
		var d IndexDefinition
		if err := rows.Scan(
			&d.Name, &d.Definition, &d.IsUnique, &d.IsPrimary, &d.IsValid,
			&d.SizeBytes, &d.IndexScans, &d.TuplesRead, &d.TuplesFetched, &d.Predicate,
			&d.KeyColumns, &d.IncludeColumns,
		); err != nil {
			return nil, err
		}
		for i, c := range d.KeyColumns {
			d.KeyColumns[i] = normalizeColumnName(c)
		}
		for i, c := range d.IncludeColumns {
			d.IncludeColumns[i] = normalizeColumnName(c)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// castIsNoOpInCatalog reports whether casting schema.relation's column col to
// typ is the same type or binary-coercible (castmethod 'b', e.g. varchar to
// text): a cast EXPLAIN prints, as (col)::text, but that a plain index on col
// still serves. Any lookup failure answers true, so no expression index is
// drafted on a guess.
func castIsNoOpInCatalog(ctx context.Context, pool *pgxpool.Pool, schema, relation, col, typ string) bool {
	if pool == nil || typ == "" {
		return true
	}
	var noOp *bool
	err := pool.QueryRow(ctx, `
		SELECT a.atttypid = t.oid OR EXISTS (
		         SELECT 1 FROM pg_catalog.pg_cast c
		         WHERE c.castsource = a.atttypid AND c.casttarget = t.oid AND c.castmethod = 'b')
		FROM pg_catalog.pg_attribute a, (SELECT pg_catalog.to_regtype($3)::oid AS oid) t
		WHERE a.attrelid = pg_catalog.to_regclass($1) AND a.attname = $2 AND a.attnum > 0 AND NOT a.attisdropped
	`, pgx.Identifier{schema, relation}.Sanitize(), col, typ).Scan(&noOp)
	return err != nil || noOp == nil || *noOp
}

// partitionPruningAlreadyWorked reports whether a CategoryPartitionPruning
// finding is a false positive, for either of two independent reasons:
//
//  1. No leaf's Filter touched the partition key at all. A filter on some
//     other column still scans every partition (nothing else could prune
//     it), but that is not a partition-key predicate failing to prune —
//     there was never a partition-key predicate to begin with.
//  2. The Append's child count is close enough to the table's true
//     partition count that plan-time pruning already cut the scan down
//     (e.g. 3 of 50 partitions) — EXPLAIN itself has no way to report
//     plan-time pruning (see the comment on the finding in
//     plan_analysis.go). A scanned count at or below half the true total is
//     treated as real pruning; anything higher (up to and including
//     "scanned every partition") is a genuine failure.
func partitionPruningAlreadyWorked(f PlanFinding, st tableCatalogStats) bool {
	if len(st.PartitionKeyColumns) > 0 && !anyColumnMatches(f.FilterColumns, st.PartitionKeyColumns) {
		return true
	}
	if f.PartitionsScanned <= 0 || st.TotalPartitions <= 0 {
		return false
	}
	return f.PartitionsScanned*2 <= st.TotalPartitions
}

func anyColumnMatches(cols, targets []string) bool {
	want := make(map[string]bool, len(targets))
	for _, t := range targets {
		want[t] = true
	}
	for _, c := range cols {
		if want[c] {
			return true
		}
	}
	return false
}

// partitionKeyStrategyWords are the partition strategies pg_get_partkeydef
// prefixes its column list with (e.g. "RANGE (date)") — excluded from the
// extracted column set alongside the general SQL stopwords.
var partitionKeyStrategyWords = map[string]bool{"range": true, "list": true, "hash": true}

// parsePartitionKeyColumns extracts column names from a pg_get_partkeydef
// result such as "RANGE (date)" or "RANGE (date, region)". Best-effort for
// an expression partition key (e.g. "RANGE (date_trunc('month', date))"): it
// pulls every identifier out of the parenthesized list rather than resolving
// the expression, which only risks under-dropping a rare expression-key
// false positive, never mis-flagging a real one — the intersection check in
// partitionPruningAlreadyWorked only needs one shared name to keep a finding.
func parsePartitionKeyColumns(def string) []string {
	open := strings.Index(def, "(")
	close := strings.LastIndex(def, ")")
	if open < 0 || close < 0 || close <= open {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, m := range partitionKeyIdentRe.FindAllString(def[open+1:close], -1) {
		name := strings.ToLower(m)
		if name == "" || sqlFilterStopwords[name] || partitionKeyStrategyWords[name] {
			continue
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func anyDropped(drop []bool) bool {
	for _, d := range drop {
		if d {
			return true
		}
	}
	return false
}

func applyCatalogContext(f PlanFinding, st tableCatalogStats) PlanFinding {
	parts := []string{f.Message}
	if st.EstimatedRows > 0 {
		parts = append(parts, fmt.Sprintf("catalog estimates ~%s rows (~%s on disk)", formatRowCount(st.EstimatedRows), formatBytes(st.TotalBytes)))
		f.Evidence = append(f.Evidence, fmt.Sprintf("catalog reltuples=%d", st.EstimatedRows), fmt.Sprintf("pg_total_relation_size=%d", st.TotalBytes))
	}

	// Small tables: sequential scans are usually optimal; suppress index advice.
	if f.IsSeqScan && isSmallTable(st) {
		f.Confidence = "low"
		parts = append(parts, fmt.Sprintf("table is small (<%d rows or <%s on disk); an index is unlikely to help", smallTableRowThreshold, formatBytes(smallTableBytesThreshold)))
		f.Message = strings.Join(parts, " — ")
		return f
	}

	switch {
	case st.IndexCount == 0:
		parts = append(parts, "no indexes found on this relation")
		if f.IsSeqScan && f.Confidence != "high" {
			f.Confidence = "high"
		}
		if f.IsSeqScan && st.TotalBytes > 0 {
			parts = append(parts, fmt.Sprintf("note: a new btree index typically adds ~%s of storage and slows writes on this table", formatBytes(estimateIndexSizeBytes(st))))
		}
	case len(st.IndexNames) > 0:
		parts = append(parts, fmt.Sprintf("existing indexes: %s — verify they cover the filter columns before adding another", strings.Join(st.IndexNames, ", ")))
		if f.IsSeqScan && st.EstimatedRows > 1_000_000 && f.Confidence == "medium" {
			f.Confidence = "high"
		}
	default:
		parts = append(parts, fmt.Sprintf("%d indexes on relation", st.IndexCount))
	}

	// Stale statistics: cardinality misestimates on never/rarely analyzed tables.
	if f.Category == CategoryCardinality || f.IsSeqScan {
		if note := staleStatsNote(st); note != "" {
			parts = append(parts, note)
			f.Evidence = append(f.Evidence, "stats: "+note)
		}
	}

	f.Message = strings.Join(parts, " — ")
	return f
}

// staleStatsNote flags relations whose statistics were never collected or are old.
func staleStatsNote(st tableCatalogStats) string {
	last := st.LastAnalyze
	if st.LastAutoanalyze != nil && (last == nil || st.LastAutoanalyze.After(*last)) {
		last = st.LastAutoanalyze
	}
	if last == nil {
		if st.EstimatedRows <= 0 {
			return "statistics never collected (run ANALYZE)"
		}
		return ""
	}
	if age := time.Since(*last); age > 7*24*time.Hour {
		return fmt.Sprintf("statistics last collected %s ago (consider ANALYZE)", formatDurationDays(age))
	}
	return ""
}

// estimateIndexSizeBytes gives a rough single-column btree size estimate for
// storage-cost messaging only (never used for automated DDL).
func estimateIndexSizeBytes(st tableCatalogStats) int64 {
	const bytesPerEntry = 24 // key + tuple pointer + page overhead, rough average
	est := st.EstimatedRows * bytesPerEntry
	if st.TotalBytes > 0 && est > st.TotalBytes {
		est = st.TotalBytes
	}
	return est
}

func formatDurationDays(d time.Duration) string {
	days := int64(d.Hours() / 24)
	if days < 1 {
		return "under a day"
	}
	return fmt.Sprintf("%dd", days)
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f kB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func formatRowCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

type indexCoverage int

const (
	coverageNone indexCoverage = iota
	coveragePartial
	coverageFull
)

// indexColumnCoverage classifies how well idx covers cols: coverageFull means
// cols matches idx's leftmost key-column prefix (as a set); coveragePartial
// means some but not all of cols appear anywhere in idx's key or INCLUDE
// columns; coverageNone means no overlap at all.
func indexColumnCoverage(idx IndexDefinition, cols []string) indexCoverage {
	if len(cols) == 0 || len(idx.KeyColumns) == 0 {
		return coverageNone
	}
	if isColumnPrefix(cols, idx.KeyColumns) {
		return coverageFull
	}
	present := make(map[string]bool, len(idx.KeyColumns)+len(idx.IncludeColumns))
	for _, c := range idx.KeyColumns {
		present[c] = true
	}
	for _, c := range idx.IncludeColumns {
		present[c] = true
	}
	for _, c := range cols {
		if present[c] {
			return coveragePartial
		}
	}
	return coverageNone
}

// buildIndexAdvice relates a finding's implicated columns (RelatedColumns) to
// its relation's existing index definitions. When an index already covers the
// columns as a leftmost prefix, advice explains that adding another index is
// unlikely to help. When no index covers them, advice estimates the potential
// benefit and write/storage cost of a new index and drafts a candidate DDL
// statement FOR EXPERT REVIEW ONLY — this function never causes any DDL to
// execute, here or anywhere downstream.
func buildIndexAdvice(f PlanFinding, st tableCatalogStats) *IndexAdvice {
	if len(f.RelatedColumns) == 0 {
		return nil
	}
	cols := indexAdviceColumns(f)
	advice := &IndexAdvice{RelatedColumns: cols}

	// Small tables: sequential scans are usually optimal; do not draft DDL.
	if f.IsSeqScan && isSmallTable(st) {
		advice.Issues = []string{"small_table"}
		if st.EstimatedRows > 0 {
			advice.PotentialBenefit = fmt.Sprintf(
				"table has ~%s rows (<%d); sequential scan is usually optimal — skip new index DDL unless steady-state traffic proves otherwise",
				formatRowCount(st.EstimatedRows), smallTableRowThreshold,
			)
		} else {
			advice.PotentialBenefit = fmt.Sprintf(
				"relation is small on disk (~%s, <%s) or lacks row estimates; sequential scan is usually optimal — skip new index DDL until ANALYZE shows a large table",
				formatBytes(st.TotalBytes), formatBytes(smallTableBytesThreshold),
			)
		}
		advice.WriteCost = "n/a — index not recommended on small tables"
		advice.StorageCost = "n/a"
		return advice
	}

	var covering *IndexDefinition
	var partial []IndexDefinition
	for i := range st.Indexes {
		switch indexColumnCoverage(st.Indexes[i], cols) {
		case coverageFull:
			if covering == nil {
				covering = &st.Indexes[i]
			}
		case coveragePartial:
			partial = append(partial, st.Indexes[i])
		}
	}

	switch {
	case covering != nil:
		advice.RelatedIndexes = []IndexDefinition{*covering}
		advice.Issues = []string{"already_covered"}
		advice.PotentialBenefit = fmt.Sprintf(
			"existing index %s already covers (%s) as a leftmost prefix — investigate stale statistics, low selectivity, or a type/collation mismatch before adding another index",
			covering.Name, strings.Join(cols, ", "),
		)
		return advice
	case len(partial) > 0:
		names := make([]string, len(partial))
		for i, idx := range partial {
			names[i] = idx.Name
		}
		advice.RelatedIndexes = partial
		advice.Issues = []string{"partial_coverage"}
		advice.PotentialBenefit = fmt.Sprintf(
			"%s reference some of (%s) but not as a leftmost prefix — extending or reordering an existing index may avoid creating a new one",
			strings.Join(names, ", "), strings.Join(cols, ", "),
		)
	default:
		advice.Issues = []string{"no_covering_index"}
		if isFunctionWrapFinding(f) {
			if st.EstimatedRows > 0 {
				advice.PotentialBenefit = fmt.Sprintf(
					"after rewriting the function-wrapped predicate, a btree index on the bare column(s) (%s) — not on the wrapped expression — could let the planner scan ~%s rows via index instead of seq scan",
					strings.Join(cols, ", "), formatRowCount(st.EstimatedRows),
				)
			} else {
				advice.PotentialBenefit = fmt.Sprintf(
					"after rewriting the function-wrapped predicate, a btree index on the bare column(s) (%s) — not on the wrapped expression — could avoid scanning the full table",
					strings.Join(cols, ", "),
				)
			}
		} else if st.EstimatedRows > 0 {
			advice.PotentialBenefit = fmt.Sprintf(
				"a new index on (%s) could let the planner use an index scan instead of scanning ~%s rows",
				strings.Join(cols, ", "), formatRowCount(st.EstimatedRows),
			)
		} else {
			advice.PotentialBenefit = fmt.Sprintf(
				"a new index on (%s) could avoid scanning the full table for this predicate",
				strings.Join(cols, ", "),
			)
		}
	}

	advice.WriteCost = "adds one index entry maintained on every INSERT/UPDATE/DELETE touching these columns"
	if st.EstimatedRows > 0 {
		advice.StorageCost = fmt.Sprintf("~%s", formatBytes(estimateIndexSizeBytes(st)))
	} else {
		advice.StorageCost = "unknown (no catalog row-count estimate available)"
	}
	// A partitioned table's index goes on the parent — CREATE INDEX there
	// propagates to every partition — not on one physical partition the
	// query happened to scan. Drafting per-partition DDL (one identical
	// suggestion per partition scanned) is both wrong advice and, before
	// CollectIndexDDLCandidates' exact-string dedup, a wall of near-duplicate
	// candidates for a partitioned table.
	ddlSchema, ddlRelation := f.Schema, f.Relation
	isPartitionParent := st.ParentRelation != ""
	if isPartitionParent {
		ddlSchema, ddlRelation = st.ParentSchema, st.ParentRelation
	}
	advice.CandidateDDL = draftCandidateDDL(ddlSchema, ddlRelation, cols, isPartitionParent)
	return advice
}

// indexAdviceColumns returns RelatedColumns ordered for a candidate btree:
// equality-filter columns first (higher selectivity / leftmost prefix), then
// the remaining columns in their original order. Ordering is a heuristic from
// the finding message text — not planner selectivity estimates.
func isSmallTable(st tableCatalogStats) bool {
	if st.EstimatedRows > 0 && st.EstimatedRows < smallTableRowThreshold {
		return true
	}
	// Partitioned parents often report reltuples=0 even after child ANALYZE.
	// Fall back to on-disk size so we do not recommend indexes on tiny relations.
	if st.EstimatedRows <= 0 && st.TotalBytes > 0 && st.TotalBytes < smallTableBytesThreshold {
		return true
	}
	return false
}

func indexAdviceColumns(f PlanFinding) []string {
	cols := append([]string(nil), f.RelatedColumns...)
	if len(cols) < 2 {
		return cols
	}
	blob := strings.ToLower(f.Message + " " + strings.Join(f.Evidence, " "))
	eqFirst := make([]string, 0, len(cols))
	rest := make([]string, 0, len(cols))
	for _, c := range cols {
		if columnLooksEqualityFiltered(c, blob) {
			eqFirst = append(eqFirst, c)
		} else {
			rest = append(rest, c)
		}
	}
	return append(eqFirst, rest...)
}

func columnLooksEqualityFiltered(col, blob string) bool {
	if col == "" || blob == "" {
		return false
	}
	c := strings.ToLower(col)
	// Scan for equality uses of col, allowing optional )::type cast wrappers from EXPLAIN text.
	for i := 0; i < len(blob); {
		idx := strings.Index(blob[i:], c)
		if idx < 0 {
			return false
		}
		pos := i + idx
		// Word boundary before the column name.
		if pos > 0 {
			prev := blob[pos-1]
			if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || prev == '_' {
				i = pos + 1
				continue
			}
		}
		rest := blob[pos+len(c):]
		rest = strings.TrimLeft(rest, " \t")
		// Optional ")::type" wrapper from EXPLAIN: (region)::text =
		if strings.HasPrefix(rest, ")") {
			rest = strings.TrimPrefix(rest, ")")
			rest = strings.TrimLeft(rest, " \t")
			if strings.HasPrefix(rest, "::") {
				rest = rest[2:]
				// skip type name
				j := 0
				for j < len(rest) {
					ch := rest[j]
					if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' {
						j++
						continue
					}
					break
				}
				rest = strings.TrimLeft(rest[j:], " \t")
			}
		}
		if strings.HasPrefix(rest, "=") && !strings.HasPrefix(rest, "==") {
			return true
		}
		i = pos + 1
	}
	return false
}

func isFunctionWrapFinding(f PlanFinding) bool {
	blob := strings.ToLower(f.Message + " " + strings.Join(f.Evidence, " "))
	return strings.Contains(blob, "function-wrapped") ||
		strings.Contains(blob, "function wrap") ||
		strings.Contains(blob, "date_trunc") ||
		strings.Contains(blob, "extract(") ||
		strings.Contains(blob, "date_part(") ||
		strings.Contains(blob, "to_char(") ||
		strings.Contains(blob, "coalesce(") ||
		columnDateCastRe.MatchString(blob)
}

// hasExpressionColumn reports whether cols contains an entry that couldn't be
// normalized to a plain identifier (e.g. an expression/functional-index
// column), which makes prefix/overlap comparisons unreliable.
func hasExpressionColumn(cols []string) bool {
	for _, c := range cols {
		if c == "" {
			return true
		}
	}
	return false
}

// detectIndexIssues inspects one relation's existing index definitions and
// reports evidence-backed health findings: invalid indexes, low-use indexes,
// one index being a redundant leftmost prefix of another, and indexes that
// overlap (same column set, or same leading column with diverging tails)
// without being a clean prefix relationship. All CandidateDDL in the returned
// findings is FOR EXPERT REVIEW ONLY and is never executed by this codebase.
func detectIndexIssues(schema, relation string, indexes []IndexDefinition) []PlanFinding {
	var out []PlanFinding
	target := relationOrNode("", schema, relation)

	for _, idx := range indexes {
		if idx.IsValid {
			continue
		}
		out = append(out, PlanFinding{
			Schema:     schema,
			Relation:   relation,
			Category:   CategoryIndexHealth,
			Confidence: "high",
			Message: fmt.Sprintf(
				"Index %s on %s is INVALID (typically a failed CREATE INDEX CONCURRENTLY or REINDEX) — the planner never uses it, but it still costs storage and write overhead",
				idx.Name, target,
			),
			Evidence: []string{"indisvalid=false", "index=" + idx.Name, fmt.Sprintf("size_bytes=%d", idx.SizeBytes)},
			IndexAdvice: &IndexAdvice{
				RelatedIndexes:   []IndexDefinition{idx},
				Issues:           []string{"invalid"},
				PotentialBenefit: "removes dead storage and write overhead from an index the planner ignores",
				WriteCost:        "none — dropping an invalid index only reduces write cost",
				StorageCost:      fmt.Sprintf("frees ~%s", formatBytes(idx.SizeBytes)),
				CandidateDDL:     draftDropDDL(idx.Name, "invalid — never used by the planner; recreate with CREATE INDEX CONCURRENTLY if the index is still needed"),
			},
		})
	}

	for _, idx := range indexes {
		if !idx.IsValid || idx.IsPrimary || idx.IndexScans > lowUseIndexScanThreshold {
			continue
		}
		confidence := "medium"
		benefit := "removes write overhead and storage for an index the planner never used in this session's statistics window"
		if idx.IsUnique {
			// Still enforces a constraint; dropping changes correctness, not just performance.
			confidence = "low"
			benefit = "consider whether the uniqueness constraint is still required before dropping — this index has zero recorded scans but also enforces uniqueness"
		}
		out = append(out, PlanFinding{
			Schema:     schema,
			Relation:   relation,
			Category:   CategoryIndexHealth,
			Confidence: confidence,
			Message: fmt.Sprintf(
				"Index %s on %s has %d recorded scans (pg_stat_user_indexes.idx_scan) — a strong candidate for removal if this reflects steady-state traffic",
				idx.Name, target, idx.IndexScans,
			),
			Evidence: []string{fmt.Sprintf("idx_scan=%d", idx.IndexScans), "index=" + idx.Name, fmt.Sprintf("size_bytes=%d", idx.SizeBytes)},
			IndexAdvice: &IndexAdvice{
				RelatedIndexes:   []IndexDefinition{idx},
				Issues:           []string{"low_use"},
				PotentialBenefit: benefit,
				WriteCost:        "none — dropping an unused index only reduces write cost",
				StorageCost:      fmt.Sprintf("frees ~%s", formatBytes(idx.SizeBytes)),
				CandidateDDL:     draftDropDDL(idx.Name, "low use — confirm against a full traffic cycle (idx_scan resets on stats reset/restart) before dropping"),
			},
		})
	}

	for i := range indexes {
		for j := range indexes {
			if i == j {
				continue
			}
			a, b := indexes[i], indexes[j]
			if !a.IsValid || !b.IsValid || a.Predicate != b.Predicate {
				continue
			}
			if hasExpressionColumn(a.KeyColumns) || hasExpressionColumn(b.KeyColumns) {
				continue
			}
			switch {
			case len(a.KeyColumns) < len(b.KeyColumns) && isColumnPrefix(a.KeyColumns, b.KeyColumns):
				if a.IsUnique && !b.IsUnique {
					// Dropping a would lose a uniqueness guarantee b doesn't provide.
					continue
				}
				out = append(out, PlanFinding{
					Schema:     schema,
					Relation:   relation,
					Category:   CategoryIndexHealth,
					Confidence: "high",
					Message: fmt.Sprintf(
						"Index %s (%s) on %s is a redundant leftmost prefix of %s (%s) — every query %s can serve, %s can also serve",
						a.Name, strings.Join(a.KeyColumns, ", "), target, b.Name, strings.Join(b.KeyColumns, ", "), a.Name, b.Name,
					),
					Evidence: []string{"index=" + a.Name, "superseded_by=" + b.Name, fmt.Sprintf("size_bytes=%d", a.SizeBytes)},
					IndexAdvice: &IndexAdvice{
						RelatedIndexes:   []IndexDefinition{a, b},
						Issues:           []string{"duplicate_prefix"},
						PotentialBenefit: fmt.Sprintf("removes a redundant index; %s already serves every query %s could", b.Name, a.Name),
						WriteCost:        "none — dropping the redundant index only reduces write cost",
						StorageCost:      fmt.Sprintf("frees ~%s", formatBytes(a.SizeBytes)),
						CandidateDDL:     draftDropDDL(a.Name, fmt.Sprintf("redundant leftmost prefix of %s", b.Name)),
					},
				})
			case a.Name < b.Name && sameColumnSet(a.KeyColumns, b.KeyColumns):
				out = append(out, PlanFinding{
					Schema:     schema,
					Relation:   relation,
					Category:   CategoryIndexHealth,
					Confidence: "medium",
					Message: fmt.Sprintf(
						"Indexes %s and %s on %s cover the same columns (%s) in different order — likely redundant; keep whichever ordering matches real query sort/filter patterns",
						a.Name, b.Name, target, strings.Join(a.KeyColumns, ", "),
					),
					Evidence: []string{"index=" + a.Name, "overlaps_with=" + b.Name},
					IndexAdvice: &IndexAdvice{
						RelatedIndexes:   []IndexDefinition{a, b},
						Issues:           []string{"overlapping"},
						PotentialBenefit: "consolidating to one index reduces write amplification and storage without losing coverage",
						WriteCost:        "none — dropping one of the pair only reduces write cost",
						StorageCost:      fmt.Sprintf("frees ~%s (whichever is dropped)", formatBytes(minInt64(a.SizeBytes, b.SizeBytes))),
					},
				})
			case a.Name < b.Name && len(a.KeyColumns) > 0 && len(b.KeyColumns) > 0 && a.KeyColumns[0] == b.KeyColumns[0] &&
				!isColumnPrefix(a.KeyColumns, b.KeyColumns) && !isColumnPrefix(b.KeyColumns, a.KeyColumns):
				out = append(out, PlanFinding{
					Schema:     schema,
					Relation:   relation,
					Category:   CategoryIndexHealth,
					Confidence: "low",
					Message: fmt.Sprintf(
						"Indexes %s (%s) and %s (%s) on %s share leading column %q but diverge afterward — consider consolidating into one multi-column index if both access patterns are common",
						a.Name, strings.Join(a.KeyColumns, ", "), b.Name, strings.Join(b.KeyColumns, ", "), target, a.KeyColumns[0],
					),
					Evidence: []string{"index=" + a.Name, "shares_leading_column_with=" + b.Name},
					IndexAdvice: &IndexAdvice{
						RelatedIndexes:   []IndexDefinition{a, b},
						Issues:           []string{"overlapping_leading_column"},
						PotentialBenefit: "a single multi-column index covering both access patterns can reduce total index count and write cost",
					},
				})
			}
		}
	}
	return out
}

// draftDropDDL builds a DROP INDEX CONCURRENTLY statement for expert review
// only, annotated with the reason it was flagged. It is never executed by
// this codebase.
func draftDropDDL(indexName, reason string) string {
	return fmt.Sprintf(
		"-- CANDIDATE for expert review only — do not auto-apply. Reason: %s.\nDROP INDEX CONCURRENTLY IF EXISTS %s;",
		reason, quoteIdent(indexName),
	)
}

// draftCandidateDDL builds a CREATE INDEX CONCURRENTLY statement for expert
// review only, covering cols on schema.relation. It is never executed by this
// codebase — callers must treat it as a suggestion requiring human judgment
// about lock contention, replication lag, and available disk headroom.
// draftCandidateDDL drafts a CREATE INDEX statement for expert review.
// PostgreSQL rejects CREATE INDEX CONCURRENTLY directly on a partitioned
// table ("cannot create index on partitioned table ... concurrently") —
// confirmed live. isPartitionParent drops CONCURRENTLY in that case; plain
// CREATE INDEX on a partitioned table still builds (and attaches) an index
// on every partition, it just does so non-concurrently, one partition at a
// time — real, runnable DDL, just with the usual non-concurrent locking
// caveat the comment below already calls out for review.
func draftCandidateDDL(schema, relation string, cols []string, isPartitionParent bool) string {
	if relation == "" || hasExpressionColumn(cols) || len(cols) == 0 {
		return ""
	}
	quotedCols := make([]string, len(cols))
	for i, c := range cols {
		quotedCols[i] = quoteIdent(c)
	}
	table := quoteIdent(relation)
	if schema != "" {
		table = quoteIdent(schema) + "." + table
	}
	idxName := "idx_" + relation + "_" + strings.Join(cols, "_")
	concurrently := "CONCURRENTLY "
	note := "Verify on staging/a replica, check for lock contention, and confirm write/storage cost first."
	if isPartitionParent {
		concurrently = ""
		note = "This builds the index on every partition, one at a time (PostgreSQL does not support CONCURRENTLY on a partitioned table) — each partition briefly locks while its index builds. Verify on staging/a replica and confirm write/storage cost first."
	}
	return fmt.Sprintf(
		"-- CANDIDATE for expert review only — do not auto-apply. %s\nCREATE INDEX %s%s ON %s (%s);",
		note, concurrently, quoteIdent(idxName), table, strings.Join(quotedCols, ", "),
	)
}

func hasIndexIssue(issues []string, want string) bool {
	for _, i := range issues {
		if i == want {
			return true
		}
	}
	return false
}

// promoteIndexCandidateFinding upgrades a seq_scan finding to index_candidate when
// catalog enrichment produced actionable no_covering_index advice.
func promoteIndexCandidateFinding(f PlanFinding) PlanFinding {
	if f.IndexAdvice != nil &&
		f.Category == CategorySeqScan &&
		hasIndexIssue(f.IndexAdvice.Issues, "no_covering_index") &&
		!hasIndexIssue(f.IndexAdvice.Issues, "small_table") {
		f.Category = CategoryIndexCandidate
	}
	return f
}

// quoteIdent double-quotes a PostgreSQL identifier for safe inclusion in a
// candidate (never-executed) DDL statement.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
