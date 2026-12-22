package queryrunner

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Candidate kinds returned by ranked-candidate collection.
const (
	CandidateKindSQLRewrite = "sql_rewrite"
	CandidateKindIndexDDL   = "index_ddl"
)

// ScoredCandidate is a rewrite or DDL suggestion with optional dry-EXPLAIN or
// projected-index metrics relative to a baseline plan.
type ScoredCandidate struct {
	Kind              string
	Rankable          bool
	Rank              int
	SQL               string
	DDL               string
	Rationale         string
	Category          string
	Confidence        string
	TotalCost         float64
	CostDelta         float64
	PartitionsScanned float64
	PartitionsDelta   float64
	ExecutionTimeMs   float64
	HasTiming         bool
	Improved          []string
	ProjectionMethod  string // hypopg | heuristic | unavailable (index_ddl)
	// NeedsPredicateRewrite: the index only helps once a function-wrapped
	// predicate is rewritten onto the bare column.
	NeedsPredicateRewrite bool
	// Expression: the DDL indexes an expression (lower(email), payload->>'k').
	// hypopg has no statistics for it, so its projection is priced with the
	// planner's default selectivity: it is ranked only once Selectivity shows
	// that selectivity does not undercount the matching rows.
	Expression bool
	// Schema, Relation and Predicate locate what an expression index serves:
	// the scanned relation and the conjuncts the index would answer.
	Schema, Relation, Predicate string
	// Selectivity is set when Predicate was measured (ranking with ANALYZE).
	Selectivity *ExpressionSelectivity
	// Unbuildable: PostgreSQL would refuse this DDL (an index expression that
	// is not IMMUTABLE), so it is not a candidate at all.
	Unbuildable bool
}

// CollectIndexDDLCandidates returns unique CREATE/DROP index DDL suggestions
// from plan findings. Without a cost projection they remain review-only.
func CollectIndexDDLCandidates(findings []PlanFinding) []ScoredCandidate {
	seen := map[string]struct{}{}
	var out []ScoredCandidate
	for _, f := range findings {
		if f.IndexAdvice == nil {
			continue
		}
		ddl := strings.TrimSpace(f.IndexAdvice.CandidateDDL)
		if ddl == "" {
			continue
		}
		// Prefer actionable "add index" advice; still surface other DDL once.
		key := ddl
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}

		rationale := f.IndexAdvice.PotentialBenefit
		if rationale == "" {
			rationale = "Index advice from catalog enrichment (expert review only; never auto-applied)"
		}
		issues := strings.Join(f.IndexAdvice.Issues, ", ")
		if issues != "" {
			rationale = rationale + " [" + issues + "]"
		}
		category := CategoryIndexCandidate
		if f.Category == CategoryIndexHealth {
			category = CategoryIndexHealth
		}
		expression := slices.Contains(f.IndexAdvice.Issues, "expression")
		var predicate string
		if expression {
			for _, e := range f.Evidence {
				if p, ok := strings.CutPrefix(e, "Filter="); ok {
					predicate = p
				}
			}
		}
		out = append(out, ScoredCandidate{
			Kind:             CandidateKindIndexDDL,
			Rankable:         false,
			DDL:              ddl,
			Rationale:        rationale,
			Category:         category,
			Confidence:       f.Confidence,
			ProjectionMethod: IndexProjectionNone,
			Expression:       expression,
			Schema:           f.Schema,
			Relation:         f.Relation,
			Predicate:        predicate,
			NeedsPredicateRewrite: isFunctionWrapFinding(f) &&
				slices.Contains(f.IndexAdvice.Issues, "no_covering_index") &&
				!slices.Contains(f.IndexAdvice.Issues, "expression"),
		})
	}
	return out
}

// ScoreIndexProjection attaches hypopg/heuristic projected cost so an index DDL
// candidate can participate in ranking. Heuristic projections are never treated
// as planner-backed: they stay review-only (Rankable=false) so they cannot look
// identical to hypopg in ranked lists. hypopg projections are rankable.
func ScoreIndexProjection(base ScoredCandidate, proj IndexProjection) ScoredCandidate {
	sc := base
	sc.ProjectionMethod = proj.Method
	rationale := base.Rationale
	if proj.Rationale != "" {
		rationale = strings.TrimSpace(rationale + " — " + proj.Rationale)
	}
	if proj.FailureReason != "" && proj.Method != IndexProjectionHypopg {
		rationale = strings.TrimSpace(rationale + " [hypopg_failure=" + proj.FailureReason + "]")
	}
	sc.Rationale = rationale
	sc.Unbuildable = proj.FailureReason == IndexFailureNotImmutable
	if !proj.Available {
		sc.Rankable = false
		if sc.ProjectionMethod == "" {
			sc.ProjectionMethod = IndexProjectionNone
		}
		return sc
	}
	sc.TotalCost = proj.ProjectedCost
	sc.CostDelta = proj.CostDelta
	// Only planner-backed hypopg estimates participate in numeric ranking.
	sc.Rankable = proj.Method == IndexProjectionHypopg
	if sc.Rankable && sc.Expression {
		// The planner has no statistics on a hypothetical index's expression
		// and assumes a default share of matching rows (0.5% for =).
		// coalesce(status, '') = 'shipped' matches a fifth of a table and
		// still projects as a large win, so the projection is ranked only
		// when a measurement shows no more rows match than were assumed.
		sel := sc.Selectivity
		switch {
		case sel == nil:
			sc.Rankable = false
			sc.Rationale += " Not ranked: the planner has no statistics on this expression until the index exists, so it prices the predicate with a default selectivity. Rank with ANALYZE to count the rows that match, or build it on a replica and ANALYZE to measure the saving."
		case sel.Conservative() && sc.CostDelta < 0:
			sc.Rationale += fmt.Sprintf(" Ranked on a measured bound: %s rows match the indexed predicate and the planner, with no statistics on the expression, assumed %s, so the real plan with this index costs at most this projection.", formatRowCount(sel.MatchedRows), formatRowCount(int64(sel.AssumedRows)))
		case sel.Conservative():
			sc.Rationale += fmt.Sprintf(" Measured: %s rows match the indexed predicate and the planner, with no statistics on the expression, assumed %s, so this projection of no saving understates the index: build it on a replica and ANALYZE to measure the saving.", formatRowCount(sel.MatchedRows), formatRowCount(int64(sel.AssumedRows)))
		default:
			sc.Rankable = false
			sc.Rationale += fmt.Sprintf(" Not ranked: more than %s rows match the indexed predicate, which the planner, with no statistics on the expression, priced at %s, so this projection overstates the saving.", formatRowCount(int64(sel.AssumedRows)), formatRowCount(int64(sel.AssumedRows)))
		}
	}
	return sc
}

// ScoreSQLRewrite attaches dry-EXPLAIN metrics for a rewrite relative to baseline.
func ScoreSQLRewrite(c RewriteCandidate, baseline, after PlanMetrics, improved []string) ScoredCandidate {
	partBefore := partitionCountForRanking(baseline)
	partAfter := partitionCountForRanking(after)
	sc := ScoredCandidate{
		Kind:              CandidateKindSQLRewrite,
		Rankable:          true,
		SQL:               c.SQL,
		Rationale:         c.Rationale,
		Category:          c.Category,
		Confidence:        c.Confidence,
		TotalCost:         after.TotalCost,
		CostDelta:         after.TotalCost - baseline.TotalCost,
		PartitionsScanned: partAfter,
		PartitionsDelta:   partAfter - partBefore,
		Improved:          append([]string(nil), improved...),
	}
	if after.HasActualTiming {
		sc.ExecutionTimeMs = after.ExecutionTimeMs
		sc.HasTiming = true
	}
	return sc
}

// candidateImproves reports whether c measurably beats the baseline plan on a
// tracked metric — lower total cost, fewer partitions scanned, or a detected
// structural improvement. A candidate that only ties the baseline is not an
// improvement.
func (c ScoredCandidate) candidateImproves() bool {
	return c.CostDelta < 0 || c.PartitionsDelta < 0 || len(c.Improved) > 0
}

// RankScoredCandidates assigns Rank 1..n to the planner-backed candidates that
// actually improve on the baseline, best first (cost delta, then partitions
// delta, then execution time). A rankable candidate that does not beat the
// baseline keeps Rank 0, is appended after the ranked ones with a
// "not recommended" note, and never displaces a real improvement. Review-only
// (non-rankable) candidates keep Rank 0 and come last, unchanged.
func RankScoredCandidates(cands []ScoredCandidate) []ScoredCandidate {
	if len(cands) == 0 {
		return nil
	}
	improving := make([]ScoredCandidate, 0, len(cands))
	notImproving := make([]ScoredCandidate, 0, len(cands))
	other := make([]ScoredCandidate, 0, len(cands))
	for _, c := range cands {
		switch {
		case c.Rankable && c.candidateImproves():
			improving = append(improving, c)
		case c.Rankable:
			c.Rationale = strings.TrimSpace(c.Rationale + " — not recommended: no measured improvement over the baseline plan")
			notImproving = append(notImproving, c)
		default:
			other = append(other, c)
		}
	}
	sort.SliceStable(improving, func(i, j int) bool {
		a, b := improving[i], improving[j]
		if a.CostDelta != b.CostDelta {
			return a.CostDelta < b.CostDelta
		}
		if a.PartitionsDelta != b.PartitionsDelta {
			return a.PartitionsDelta < b.PartitionsDelta
		}
		if a.HasTiming && b.HasTiming && a.ExecutionTimeMs != b.ExecutionTimeMs {
			return a.ExecutionTimeMs < b.ExecutionTimeMs
		}
		return a.SQL < b.SQL
	})
	for i := range improving {
		improving[i].Rank = i + 1
	}
	out := make([]ScoredCandidate, 0, len(cands))
	out = append(out, improving...)
	out = append(out, notImproving...)
	out = append(out, other...)
	return out
}

// RankingRecommendation is a one-line verdict for a ranked candidate list: empty
// when there is a recommended (Rank 1) candidate, otherwise an explanation.
// RankingRecommendation summarizes the ranking outcome. skipped is the number
// of generated candidates dropped before scoring because their dry-EXPLAIN (or
// metrics extraction) failed — surfaced here rather than discarded silently,
// so a systematic rewriter regression (SQL the connection's own EXPLAIN
// rejects) is distinguishable from "the rewriter found nothing to try."
func RankingRecommendation(ranked []ScoredCandidate, skipped int) string {
	skippedNote := ""
	if skipped > 0 {
		plural := ""
		if skipped != 1 {
			plural = "s"
		}
		skippedNote = fmt.Sprintf(" %d candidate%s could not be dry-EXPLAINed against the connection and were skipped from ranking.", skipped, plural)
	}
	for _, c := range ranked {
		if c.Rank == 1 {
			return strings.TrimSpace(skippedNote)
		}
	}
	testedRewrite := false
	for _, c := range ranked {
		if c.Kind == CandidateKindSQLRewrite {
			testedRewrite = true
			break
		}
	}
	if testedRewrite {
		return strings.TrimSpace("No improving candidate found — every tested rewrite scored equal to or worse than the baseline plan. Not recommended." + skippedNote)
	}
	for _, c := range ranked {
		if c.Expression && c.ProjectionMethod == IndexProjectionHypopg && c.CostDelta < 0 {
			if c.Selectivity != nil {
				return strings.TrimSpace("No ranked candidate — hypopg shows the planner would use the expression index, but more rows match its predicate than the planner assumed, so the projected saving is overstated: build it on a replica and measure." + skippedNote)
			}
			return strings.TrimSpace("No ranked candidate — hypopg shows the planner would use the expression index, but its projected saving rests on default selectivity, so it is review-only. Rank with ANALYZE to count the rows its predicate matches." + skippedNote)
		}
	}
	return strings.TrimSpace("No planner-backed candidate to rank — the suggestions are review-only." + skippedNote)
}

func partitionCountForRanking(m PlanMetrics) float64 {
	if m.HasPartitionAppend {
		return m.PartitionsScanned
	}
	// Fully pruned plans often drop Append; treat as a single partition scanned.
	if m.PartitionsScanned > 0 {
		return m.PartitionsScanned
	}
	return 1
}
