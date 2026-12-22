package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pgquerynarrative/pgquerynarrative/api/gen/investigations"
	"github.com/pgquerynarrative/pgquerynarrative/api/gen/queries"
	"github.com/pgquerynarrative/pgquerynarrative/api/gen/reports"
	"github.com/pgquerynarrative/pgquerynarrative/internal/auth"
	"github.com/pgquerynarrative/pgquerynarrative/internal/db"
	"github.com/pgquerynarrative/pgquerynarrative/internal/queryrunner"
	"github.com/pgquerynarrative/pgquerynarrative/internal/requestlog"
	"github.com/pgquerynarrative/pgquerynarrative/internal/story"
)

// InvestigationsService handles Query Investigation workflows.
type InvestigationsService struct {
	appPool    db.DB
	queriesSvc *QueriesService
	reportsSvc *ReportsService
	// replayRoles are PostgREST roles an imported request may be replayed as.
	replayRoles map[string]bool
}

// NewInvestigationsService creates an investigations service.
func NewInvestigationsService(appPool db.DB, queriesSvc *QueriesService, reportsSvc *ReportsService) *InvestigationsService {
	return &InvestigationsService{appPool: appPool, queriesSvc: queriesSvc, reportsSvc: reportsSvc}
}

// Create starts a new investigation with automatic EXPLAIN evidence.
func (s *InvestigationsService) Create(ctx context.Context, payload *investigations.CreateInvestigationPayload) (*investigations.Investigation, error) {
	connID := "default"
	if payload.ConnectionID != nil && *payload.ConnectionID != "" {
		connID = *payload.ConnectionID
	}

	var statSnap *investigations.StatSnapshot
	if payload.Calls != nil || payload.MeanTimeMs != nil {
		statSnap = &investigations.StatSnapshot{}
		if payload.Queryid != nil {
			statSnap.Queryid = payload.Queryid
		}
		if payload.Calls != nil {
			statSnap.Calls = payload.Calls
		}
		if payload.MeanTimeMs != nil {
			statSnap.MeanTimeMs = payload.MeanTimeMs
		}
		if payload.TotalTimeMs != nil {
			statSnap.TotalTimeMs = payload.TotalTimeMs
		}
		if payload.Rows != nil {
			statSnap.Rows = payload.Rows
		}
	}

	return s.insertInvestigation(ctx, investigationDraft{
		Title:        payload.Title,
		SQL:          payload.SQL,
		ConnectionID: connID,
		Analyze:      payload.Analyze,
		StatSnapshot: statSnap,
	})
}

// investigationDraft is everything an investigation is created from. Binds and
// PostgREST provenance are set only by the PostgREST intake.
type investigationDraft struct {
	Title, SQL, ConnectionID string
	Analyze                  bool
	StatSnapshot             *investigations.StatSnapshot
	Binds                    []string
	PostgREST                *investigations.PostgRESTRequest
}

// insertInvestigation runs EXPLAIN and persists the investigation. With binds,
// EXPLAIN runs on the literal substitution, so the plan reflects the values the
// request actually used rather than a generic plan with unknown row counts.
func (s *InvestigationsService) insertInvestigation(ctx context.Context, d investigationDraft) (*investigations.Investigation, error) {
	p := auth.PrincipalFromContext(ctx)

	explainSQL, err := planSQL(d.SQL, d.Binds)
	if err != nil {
		return nil, &investigations.ValidationError{Name: "validation_error", Message: err.Error(), Code: strPtr("VALIDATION_ERROR")}
	}

	// Estimate-only EXPLAIN by default — creating an investigation must not run a
	// possibly-expensive production query. ANALYZE only when the caller opts in
	// (and then still fall back if it is disabled server-side).
	wantAnalyze := d.Analyze
	explainResult, err := s.queriesSvc.ExplainPlan(ctx, &queries.ExplainQueryPayload{
		SQL:          explainSQL,
		Analyze:      wantAnalyze,
		ConnectionID: &d.ConnectionID,
	})
	if err != nil && wantAnalyze {
		explainResult, err = s.queriesSvc.ExplainPlan(ctx, &queries.ExplainQueryPayload{
			SQL:          explainSQL,
			Analyze:      false,
			ConnectionID: &d.ConnectionID,
		})
	}
	if err != nil {
		return nil, normalizeInvestigationError(err)
	}

	if d.PostgREST != nil {
		s.modelPlanCache(ctx, d, explainResult)
	}

	// Plan and stat evidence is the product. A marshal failure must surface, not
	// persist an investigation whose evidence column silently reads "null".
	explainJSON, err := json.Marshal(explainResult)
	if err != nil {
		return nil, fmt.Errorf("marshal explain evidence: %w", err)
	}
	statJSON, err := json.Marshal(d.StatSnapshot)
	if err != nil {
		return nil, fmt.Errorf("marshal stat evidence: %w", err)
	}
	var bindsJSON, postgrestJSON []byte
	if len(d.Binds) > 0 {
		if bindsJSON, err = json.Marshal(d.Binds); err != nil {
			return nil, fmt.Errorf("marshal bind evidence: %w", err)
		}
	}
	if d.PostgREST != nil {
		if postgrestJSON, err = json.Marshal(d.PostgREST); err != nil {
			return nil, fmt.Errorf("marshal postgrest provenance: %w", err)
		}
	}
	fingerprint := sqlFingerprint(d.SQL)

	var id string
	err = s.appPool.QueryRow(ctx, `
		INSERT INTO app.investigations (
			organization_id, created_by, title, status, sql, connection_id,
			query_fingerprint, stat_snapshot, explain_result, binds, postgrest_request
		) VALUES ($1, $2, $3, 'analyzing', $4, $5, $6, $7, $8, $9, $10)
		RETURNING id
	`, p.OrgID, p.UserID, d.Title, d.SQL, d.ConnectionID, fingerprint, statJSON, explainJSON,
		bindsJSON, postgrestJSON).Scan(&id)
	if err != nil {
		return nil, err
	}

	// Mark as open after explain completes.
	_, _ = s.appPool.Exec(ctx, `UPDATE app.investigations SET status = 'open', updated_at = now() WHERE id = $1`, id)

	return s.Get(ctx, &investigations.GetPayload{ID: id})
}

// planSQL returns the statement to EXPLAIN or time: sql with its captured binds
// substituted as literals. Without binds it is sql unchanged. Substitution is
// fail-closed (see queryrunner.SubstituteParams); a missing bind is an error.
func planSQL(sql string, binds []string) (string, error) {
	if len(binds) == 0 {
		return sql, nil
	}
	return queryrunner.SubstituteCapturedParams(sql, binds)
}

// CreateFromRegression opens an investigation from a regression alert: loads full
// SQL (preferring the latest snapshot when the alert text was truncated), runs
// EXPLAIN via Create, and links the alert to the new investigation.
func (s *InvestigationsService) CreateFromRegression(ctx context.Context, payload *investigations.CreateFromRegressionPayload) (*investigations.Investigation, error) {
	org := orgID(ctx)
	row := s.appPool.QueryRow(ctx, `
		SELECT id, title, query_text, COALESCE(connection_id, 'default'),
		       queryid, investigation_id,
		       calls, mean_time_ms, total_time_ms, rows_count
		FROM app.regression_alerts
		WHERE id = $1 AND organization_id = $2
	`, payload.RegressionAlertID, org)

	var alertID, title, queryText, connID string
	var queryid, existingInv *string
	var calls, rowsCount *int64
	var meanMs, totalMs *float64
	if err := row.Scan(&alertID, &title, &queryText, &connID, &queryid, &existingInv, &calls, &meanMs, &totalMs, &rowsCount); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &investigations.NotFoundError{Name: "not_found", Message: "regression alert not found", Code: strPtr("NOT_FOUND")}
		}
		return nil, err
	}
	if existingInv != nil && *existingInv != "" {
		return s.Get(ctx, &investigations.GetPayload{ID: *existingInv})
	}

	sqlText := strings.TrimSpace(queryText)
	if queryid != nil && *queryid != "" {
		if better := s.latestSnapshotSQL(ctx, org, connID, *queryid); better != "" && len(better) >= len(sqlText) {
			sqlText = better
		}
	}
	if sqlText == "" || strings.HasSuffix(sqlText, "...") {
		return nil, &investigations.ValidationError{
			Name:    "validation_error",
			Message: "regression alert has incomplete SQL; open from Query Stats with a full statement, or wait for a fresh poller snapshot",
			Code:    strPtr("VALIDATION_ERROR"),
		}
	}
	// CreateInvestigation rejects semicolons.
	sqlText = strings.TrimSuffix(strings.TrimSpace(sqlText), ";")

	createPayload := &investigations.CreateInvestigationPayload{
		Title:        title,
		SQL:          sqlText,
		ConnectionID: &connID,
		Queryid:      queryid,
		Calls:        calls,
		MeanTimeMs:   meanMs,
		TotalTimeMs:  totalMs,
		Rows:         rowsCount,
	}
	inv, err := s.Create(ctx, createPayload)
	if err != nil {
		return nil, err
	}
	// Claim the alert with a compare-and-swap. Two concurrent callers can both
	// read investigation_id IS NULL above and both create an investigation; only
	// one UPDATE can win. The loser discards the investigation it just created
	// (nothing references it yet) and returns the winner's, so one alert never
	// ends up with two competing investigations.
	tag, linkErr := s.appPool.Exec(ctx, `
		UPDATE app.regression_alerts
		SET investigation_id = $1
		WHERE id = $2 AND organization_id = $3 AND investigation_id IS NULL
	`, inv.ID, alertID, org)
	if linkErr != nil {
		return nil, fmt.Errorf("link regression alert to investigation: %w", linkErr)
	}
	if tag.RowsAffected() == 0 {
		// Lost the race (or the alert vanished). Find the winner.
		var winner *string
		if err := s.appPool.QueryRow(ctx, `
			SELECT investigation_id FROM app.regression_alerts
			WHERE id = $1 AND organization_id = $2
		`, alertID, org).Scan(&winner); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// The alert was deleted while we worked. The investigation is
				// already committed and is legitimate work, so return it rather
				// than erroring — the caller would otherwise be handed a failure
				// for an investigation that exists, and a retry would create a
				// second one.
				return inv, nil
			}
			return nil, fmt.Errorf("resolve regression alert investigation link: %w", err)
		}
		if winner == nil || *winner == "" || *winner == inv.ID {
			// The alert still has no link and it is not ours — nothing sane to
			// return but our own investigation.
			return inv, nil
		}
		if _, delErr := s.appPool.Exec(ctx, `
			DELETE FROM app.investigations
			WHERE id = $1 AND organization_id = $2 AND report_id IS NULL
		`, inv.ID, org); delErr != nil {
			requestlog.ValidationError("investigations", "discard_duplicate_from_regression", delErr.Error())
		}
		return s.Get(ctx, &investigations.GetPayload{ID: *winner})
	}
	return inv, nil
}

// latestSnapshotSQL returns the newest full SQL text for a query. A queryid is
// only unique *within* a connection — two databases routinely hash the same
// statement to the same queryid — so the lookup must be keyed on
// (organization, connection, queryid) or connection A's investigation can be
// opened with connection B's SQL.
func (s *InvestigationsService) latestSnapshotSQL(ctx context.Context, orgID, connectionID, queryID string) string {
	var sqlText string
	err := s.appPool.QueryRow(ctx, `
		SELECT s.query_text
		FROM app.stat_statement_snapshots s
		JOIN app.stat_statement_polls p ON p.id = s.poll_id
		WHERE p.organization_id = $1 AND p.connection_id = $2 AND s.queryid = $3
		ORDER BY p.captured_at DESC
		LIMIT 1
	`, orgID, connectionID, queryID).Scan(&sqlText)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(sqlText)
}

// List returns investigations for the current organization.
func (s *InvestigationsService) List(ctx context.Context, payload *investigations.ListPayload) (*investigations.InvestigationList, error) {
	limit := int(payload.Limit)
	if limit == 0 {
		limit = 20
	}
	offset := int(payload.Offset)

	rows, err := s.appPool.Query(ctx, `
		SELECT id FROM app.investigations
		WHERE organization_id = $1
		ORDER BY updated_at DESC
		LIMIT $2 OFFSET $3
	`, orgID(ctx), limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := &investigations.InvestigationList{
		Items:  []*investigations.Investigation{},
		Limit:  int32(limit),
		Offset: int32(offset),
	}
	// Drain the ids before loading each investigation. Calling Get() inside
	// rows.Next() would hold this pool connection open while acquiring a second
	// (and a third, for candidate history) from the same pool for every row —
	// under concurrency with a bounded pool that deadlocks rather than merely
	// running slowly.
	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	for _, id := range ids {
		item, err := s.Get(ctx, &investigations.GetPayload{ID: id})
		if err != nil {
			// The row can disappear between the id scan above and this read —
			// CreateFromRegression deletes the investigation it created when it
			// loses the alert-claim race. A concurrently deleted row must not
			// turn a valid page into a 404; skip it and return the rest.
			var notFound *investigations.NotFoundError
			if errors.As(err, &notFound) {
				continue
			}
			return nil, err
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// Get returns one investigation by ID.
func (s *InvestigationsService) Get(ctx context.Context, payload *investigations.GetPayload) (*investigations.Investigation, error) {
	row := s.appPool.QueryRow(ctx, `
		SELECT id, title, status, sql, connection_id, query_fingerprint,
		       stat_snapshot, explain_result, candidate_sql, candidate_explain,
		       comparison, report_id, created_at, updated_at,
		       fix_status, fix_reference, fix_applied_at,
		       fix_baseline_mean_ms, fix_confirmed_mean_ms, fix_measured_at,
		       binds, postgrest_request
		FROM app.investigations
		WHERE id = $1 AND organization_id = $2
	`, payload.ID, orgID(ctx))

	var inv investigations.Investigation
	var statJSON, explainJSON, candidateExplainJSON, comparisonJSON, bindsJSON, postgrestJSON []byte
	var candidateSQL, reportID, fingerprint, fixReference *string
	var createdAt, updatedAt time.Time
	var fixStatus string
	var fixAppliedAt, fixMeasuredAt *time.Time
	var fixBaselineMean, fixConfirmedMean *float64

	err := row.Scan(
		&inv.ID, &inv.Title, &inv.Status, &inv.SQL, &inv.ConnectionID, &fingerprint,
		&statJSON, &explainJSON, &candidateSQL, &candidateExplainJSON,
		&comparisonJSON, &reportID, &createdAt, &updatedAt,
		&fixStatus, &fixReference, &fixAppliedAt,
		&fixBaselineMean, &fixConfirmedMean, &fixMeasuredAt,
		&bindsJSON, &postgrestJSON,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &investigations.NotFoundError{Name: "not_found", Message: "investigation not found", Code: strPtr("NOT_FOUND")}
		}
		return nil, err
	}
	inv.CreatedAt = createdAt.Format(time.RFC3339)
	inv.UpdatedAt = updatedAt.Format(time.RFC3339)
	if fingerprint != nil {
		inv.QueryFingerprint = fingerprint
	}
	if len(bindsJSON) > 0 && string(bindsJSON) != "null" {
		if err := json.Unmarshal(bindsJSON, &inv.Binds); err != nil {
			return nil, fmt.Errorf("decode captured bind evidence: %w", err)
		}
	}
	if len(postgrestJSON) > 0 && string(postgrestJSON) != "null" {
		var pr investigations.PostgRESTRequest
		if err := json.Unmarshal(postgrestJSON, &pr); err != nil {
			return nil, fmt.Errorf("decode PostgREST provenance: %w", err)
		}
		inv.PostgrestRequest = &pr
	}
	if candidateSQL != nil {
		inv.CandidateSQL = candidateSQL
	}
	if reportID != nil {
		inv.ReportID = reportID
	}
	if len(statJSON) > 0 && string(statJSON) != "null" {
		var snap investigations.StatSnapshot
		if json.Unmarshal(statJSON, &snap) == nil {
			inv.StatSnapshot = &snap
		}
	}
	if len(explainJSON) > 0 {
		var exp investigations.ExplainQueryResult
		if json.Unmarshal(explainJSON, &exp) == nil {
			attachDiagnosis(&exp)
			inv.Explain = &exp
		}
	}
	if len(candidateExplainJSON) > 0 {
		var exp investigations.ExplainQueryResult
		if json.Unmarshal(candidateExplainJSON, &exp) == nil {
			inv.CandidateExplain = &exp
		}
	}
	if len(comparisonJSON) > 0 {
		var cmp investigations.ComparePlansResult
		if json.Unmarshal(comparisonJSON, &cmp) == nil {
			inv.Comparison = &cmp
		}
	}
	if fixStatus != "" {
		fs := fixStatus
		inv.FixStatus = &fs
	}
	inv.FixReference = fixReference
	if fixAppliedAt != nil {
		v := fixAppliedAt.Format(time.RFC3339)
		inv.FixAppliedAt = &v
	}
	if fixMeasuredAt != nil {
		v := fixMeasuredAt.Format(time.RFC3339)
		inv.FixMeasuredAt = &v
	}
	inv.FixBaselineMeanMs = fixBaselineMean
	inv.FixConfirmedMeanMs = fixConfirmedMean
	inv.Candidates = s.loadInvestigationCandidates(ctx, inv.ID, inv.CandidateSQL)
	applyInvestigationVisibility(ctx, &inv)
	return &inv, nil
}

// applyInvestigationVisibility enforces role-gated access to raw investigation
// evidence, mirroring applySQLVisibility for reports.go's ReportsService (the
// parallel resource): a Viewer (or any role that is not admin or analyst)
// must not see the SQL that produced an investigation, its captured bind
// values, candidate SQL, or any literal value embedded in a plan finding, a
// rolled-up diagnosis cause, or a captured PostgreSQL failure. Called from
// Get, which List also calls once per row, so the two read paths can never
// drift apart. Every write path that returns an *investigations.Investigation
// (Create, CreateFromPostgrest, AddCandidate, RankCandidates, ...) does so by
// calling Get, so this is the single place that needs to apply it.
func applyInvestigationVisibility(ctx context.Context, inv *investigations.Investigation) {
	if inv == nil {
		return
	}
	role := strings.ToLower(strings.TrimSpace(auth.PrincipalFromContext(ctx).Role))
	if auth.IsAdminRole(role) || role == auth.RoleAnalyst {
		return
	}
	inv.SQL = ""
	// A hash of the literal-bearing SQL text is a guessing oracle for its literals.
	inv.QueryFingerprint = nil
	inv.Binds = nil
	inv.CandidateSQL = nil
	redactExplainEvidence(inv.Explain)
	redactExplainEvidence(inv.CandidateExplain)
	redactComparisonEvidence(inv.Comparison)
	if inv.PostgrestRequest != nil {
		pr := *inv.PostgrestRequest
		pr.Failure = nil
		inv.PostgrestRequest = &pr
	}
	for _, c := range inv.Candidates {
		if c == nil {
			continue
		}
		c.CandidateSQL = ""
		c.Binds = nil
		redactExplainEvidence(c.CandidateExplain)
		redactComparisonEvidence(c.Comparison)
	}
}

// redactExplainEvidence clears the explained SQL, the raw EXPLAIN plan JSON,
// and strips any literal EXPLAIN filter clause embedded in a finding's
// Message/Evidence or a rolled-up diagnosis cause's Evidence. Plan is
// PostgreSQL's own raw EXPLAIN (FORMAT JSON) output, which carries the same
// literal filter/join/sort text ("Filter", "Index Cond", "Hash Cond", ...) at
// arbitrary depth, in a shape too open-ended to scrub field by field; the
// query shape and literals it exposes are no less sensitive than SQL itself,
// so it is withheld outright rather than partially redacted. See
// story.RedactLiteralFilterText's doc comment for why a captured literal
// cannot be trusted to mark its own safe boundary.
func redactExplainEvidence(exp *investigations.ExplainQueryResult) {
	if exp == nil {
		return
	}
	// Re-derive the columns the stored plan actually proves before dropping
	// it: findings stored by an older extractor can carry string-literal
	// tokens as "columns" (and IndexAdvice built from them).
	planCols := queryrunner.PlanColumnNames(exp.Plan)
	exp.SQL = ""
	exp.Plan = nil
	for _, f := range exp.Findings {
		if f == nil {
			continue
		}
		f.Message = story.RedactLiteralFilterText(f.Message)
		f.Evidence = story.RedactFilterEvidence(f.Evidence)
		var kept []string
		for _, c := range f.RelatedColumns {
			if planCols[c] {
				kept = append(kept, c)
			}
		}
		f.RelatedColumns = kept
		if f.IndexAdvice != nil && slices.ContainsFunc(f.IndexAdvice.RelatedColumns, func(c string) bool { return !planCols[c] }) {
			f.IndexAdvice = nil
		}
		// An expression index quotes the predicate's expression, literals
		// included (payload->>'key'), in its DDL and benefit text.
		if f.IndexAdvice != nil && slices.Contains(f.IndexAdvice.Issues, "expression") {
			f.IndexAdvice = nil
		}
	}
	if exp.Diagnosis == nil {
		return
	}
	redactCauseEvidence := func(c *investigations.PlanDiagnosisCause) {
		if c == nil || len(c.Evidence) == 0 {
			return
		}
		out := make([]string, len(c.Evidence))
		for i, e := range c.Evidence {
			out[i] = story.RedactLiteralFilterText(e)
		}
		c.Evidence = out
	}
	redactCauseEvidence(exp.Diagnosis.RootCause)
	for _, c := range exp.Diagnosis.Causes {
		redactCauseEvidence(c)
	}
}

// redactComparisonEvidence applies redactExplainEvidence to both sides of a
// comparison, and withholds a free-text equivalence note that can quote a
// literal value from a failed comparison's error — only the Unverified
// status's Notes carries that risk (see story.RedactSQL's doc comment on
// EquivalenceValidation.Notes for why every other status is a fixed template
// over counts/booleans and is left alone).
func redactComparisonEvidence(cmp *investigations.ComparePlansResult) {
	if cmp == nil {
		return
	}
	redactExplainEvidence(cmp.Before)
	redactExplainEvidence(cmp.After)
	if cmp.ResultEquivalenceStatus != nil && *cmp.ResultEquivalenceStatus == "Unverified" && cmp.ResultEquivalenceNotes != nil {
		note := "Equivalence check could not be verified; details withheld because SQL access is restricted for this view."
		cmp.ResultEquivalenceNotes = &note
	}
}

// fixTransitions is the allowed fix_status graph for *user-driven* transitions.
// "abandoned" is reachable from any non-terminal state.
//
// "confirmed" and "regressed" are absent from every target list on purpose: they
// are post-deployment measurements written by the regression poller
// (reconcileAppliedFixes) from pg_stat_statements, and the whole point of the
// evidence model is that a measured state cannot be asserted by hand. They still
// appear as *source* states, because an operator may re-apply or abandon a fix
// after the poller has ruled on it.
var fixTransitions = map[string][]string{
	"proposed":  {"verified", "applied", "abandoned"},
	"verified":  {"applied", "proposed", "abandoned"},
	"applied":   {"verified", "abandoned"},
	"regressed": {"applied", "abandoned"},
	"confirmed": {"applied"},
	"abandoned": {"proposed"},
}

// systemOnlyFixStatuses are set by post-deploy measurement, never by an API
// caller. Rejected with a distinct message so the reason is obvious.
var systemOnlyFixStatuses = map[string]bool{
	"confirmed": true,
	"regressed": true,
}

// fixTransitionAllowed reports whether the fix_status graph permits moving from
// -> to. A no-op (from == to) is the caller's concern, not this function's.
func fixTransitionAllowed(from, to string) bool {
	for _, t := range fixTransitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// UpdateFix advances an investigation's fix lifecycle and records the PR/ticket
// reference. Marking "applied" snapshots the linked query's current mean latency
// so the poller can later re-measure and confirm the fix.
func (s *InvestigationsService) UpdateFix(ctx context.Context, payload *investigations.UpdateFixPayload) (*investigations.Investigation, error) {
	inv, err := s.Get(ctx, &investigations.GetPayload{ID: payload.ID})
	if err != nil {
		return nil, err
	}
	from := "proposed"
	if inv.FixStatus != nil && *inv.FixStatus != "" {
		from = *inv.FixStatus
	}
	to := from
	if payload.FixStatus != nil && *payload.FixStatus != "" {
		to = *payload.FixStatus
	}
	if to != from {
		if systemOnlyFixStatuses[to] {
			return nil, &investigations.ValidationError{
				Name:    "validation_error",
				Message: fmt.Sprintf("%q is set by post-deployment measurement, not by this endpoint; mark the fix \"applied\" and the regression poller will confirm or regress it from pg_stat_statements", to),
				Code:    strPtr("VALIDATION_ERROR"),
			}
		}
		if !fixTransitionAllowed(from, to) {
			return nil, &investigations.ValidationError{
				Name:    "validation_error",
				Message: fmt.Sprintf("cannot move fix status from %q to %q", from, to),
				Code:    strPtr("VALIDATION_ERROR"),
			}
		}
	}

	setApplied := to == "applied" && from != "applied"
	_, err = s.appPool.Exec(ctx, `
		UPDATE app.investigations SET
			fix_status = $3,
			fix_reference = COALESCE($4, fix_reference),
			fix_applied_at = CASE WHEN $5 THEN now() ELSE fix_applied_at END,
			fix_baseline_mean_ms = CASE
				WHEN $5 THEN COALESCE(
					-- latest *interval* mean latency for the linked query, to match
					-- what reconcileAppliedFixes re-measures against.
					-- Partitioned by (connection, queryid): the same queryid on two
					-- connections is two independent cumulative counter series, and
					-- interleaving them by captured_at produces meaningless deltas.
					(SELECT r.d_total / r.d_calls
					 FROM (
					   SELECT s.queryid,
					          s.total_time_ms - lag(s.total_time_ms) OVER w AS d_total,
					          s.calls         - lag(s.calls)         OVER w AS d_calls,
					          row_number() OVER (PARTITION BY p.connection_id, s.queryid
					                             ORDER BY p.captured_at DESC) AS rn
					   FROM app.stat_statement_snapshots s
					   JOIN app.stat_statement_polls p ON p.id = s.poll_id
					   JOIN app.regression_alerts ra ON ra.queryid = s.queryid
					     AND ra.connection_id = p.connection_id
					     AND ra.investigation_id = app.investigations.id
					   WHERE p.organization_id = $2
					   WINDOW w AS (PARTITION BY p.connection_id, s.queryid
					                ORDER BY p.captured_at)
					 ) r
					 WHERE r.rn = 1 AND r.d_calls > 0 AND r.d_total >= 0),
					(stat_snapshot->>'mean_time_ms')::float,
					fix_baseline_mean_ms)
				ELSE fix_baseline_mean_ms END,
			updated_at = now()
		WHERE id = $1 AND organization_id = $2
	`, payload.ID, orgID(ctx), to, payload.FixReference, setApplied)
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, &investigations.GetPayload{ID: payload.ID})
}

// columnTypeResolverFor returns a queryrunner.ColumnTypeResolver backed by
// the runner for connectionID, so a col::text/col::numeric cast can be
// dropped when the catalog proves it a no-op (see
// SuggestRewritesForInvestigationWithTypes). Returns nil — "no catalog
// access, decline every cast" — whenever that connection's runner cannot be
// resolved; this must never fail the caller's own request just because
// catalog-aware cast rewriting could not be attempted.
func (s *InvestigationsService) columnTypeResolverFor(connectionID string) queryrunner.ColumnTypeResolver {
	runner, err := s.queriesSvc.runnerFor(&connectionID)
	if err != nil || runner == nil {
		return nil
	}
	return runner.ResolveColumnType
}

// SuggestRewrite proposes AST-based candidate rewrites from the investigation
// SQL and stored plan findings. Does not require demo scenarios or a pasted rewrite.
func (s *InvestigationsService) SuggestRewrite(ctx context.Context, payload *investigations.SuggestRewritePayload) (*investigations.RewriteSuggestionList, error) {
	inv, err := s.Get(ctx, &investigations.GetPayload{ID: payload.ID})
	if err != nil {
		return nil, err
	}

	findings := queryrunnerFindingsFromInvestigation(inv.Explain)
	cands := queryrunner.SuggestRewritesForInvestigationWithTypes(ctx, inv.SQL, findings, inv.PostgrestRequest != nil, s.columnTypeResolverFor(inv.ConnectionID))
	out := &investigations.RewriteSuggestionList{
		Candidates: make([]*investigations.RewriteCandidate, 0, len(cands)),
	}
	for _, c := range cands {
		cand := &investigations.RewriteCandidate{
			SQL:       c.SQL,
			Rationale: c.Rationale,
		}
		if c.Category != "" {
			cat := c.Category
			cand.Category = &cat
		}
		if c.Confidence != "" {
			conf := c.Confidence
			cand.Confidence = &conf
		}
		out.Candidates = append(out.Candidates, cand)
	}
	if len(out.Candidates) == 0 {
		reason := queryrunner.DeclineReason
		if inv.PostgrestRequest != nil {
			reason = postgrestWrapperDeclineReason
		}
		out.DeclineReason = &reason
	}
	return out, nil
}

// postgrestWrapperDeclineReason explains why a PostgREST-generated statement gets
// no rewrite, and where the change belongs instead.
const postgrestWrapperDeclineReason = "No rewrite offered: this is PostgREST's generated response wrapper, so a rewrite here would not change the relation that costs time. " +
	"Apply the change to the relation the endpoint reads (a view or function definition), add an index, or change the request shape. The plan findings above still apply."

// attachDiagnosis derives the verdict-first rollup from the stored findings and
// plan and sets exp.Diagnosis. Computed at read time so it always reflects the
// current diagnosis logic and needs no backfill of historical rows.
func attachDiagnosis(exp *investigations.ExplainQueryResult) {
	if exp == nil || len(exp.Findings) == 0 {
		return
	}
	findings := queryrunnerFindingsFromInvestigation(exp)

	var metrics queryrunner.PlanMetrics
	if planBytes, err := json.Marshal(exp.Plan); err == nil {
		if !isExplainRootArray(planBytes) {
			if wrapped, werr := json.Marshal([]map[string]any{{"Plan": exp.Plan}}); werr == nil {
				planBytes = wrapped
			}
		}
		if m, merr := queryrunner.MetricsFromPlan(planBytes); merr == nil {
			metrics = m
		}
	}
	if metrics.TotalCost == 0 {
		metrics.TotalCost = exp.TotalCost
	}

	d := queryrunner.Diagnose(findings, metrics)
	if d == nil {
		return
	}
	exp.Diagnosis = planDiagnosisToAPI(d)
}

func planDiagnosisToAPI(d *queryrunner.Diagnosis) *investigations.PlanDiagnosis {
	out := &investigations.PlanDiagnosis{RawCount: d.RawCount}
	if d.Headline != "" {
		out.Headline = &d.Headline
	}
	if d.Summary != "" {
		out.Summary = &d.Summary
	}
	if d.RootCause != nil {
		out.RootCause = planCauseToAPI(*d.RootCause)
	}
	for _, c := range d.Causes {
		out.Causes = append(out.Causes, planCauseToAPI(c))
	}
	if d.Incidental != nil {
		out.Incidental = &investigations.PlanDiagnosisIncidental{
			Count:      d.Incidental.Count,
			Summary:    d.Incidental.Summary,
			Categories: d.Incidental.Categories,
		}
	}
	return out
}

func planCauseToAPI(c queryrunner.DiagnosisCause) *investigations.PlanDiagnosisCause {
	out := &investigations.PlanDiagnosisCause{
		Category:  c.Category,
		Title:     c.Title,
		Severity:  string(c.Severity),
		NodeTypes: c.NodeTypes,
		Evidence:  c.Evidence,
	}
	if c.Detail != "" {
		out.Detail = &c.Detail
	}
	if c.Fix != "" {
		out.Fix = &c.Fix
	}
	if c.CostShare > 0 {
		cs := c.CostShare
		out.CostShare = &cs
	}
	if c.Occurrences > 0 {
		occ := c.Occurrences
		out.Occurrences = &occ
	}
	return out
}

func queryrunnerFindingsFromInvestigation(exp *investigations.ExplainQueryResult) []queryrunner.PlanFinding {
	if exp == nil {
		return nil
	}
	out := make([]queryrunner.PlanFinding, 0, len(exp.Findings))
	for _, f := range exp.Findings {
		if f == nil {
			continue
		}
		pf := queryrunner.PlanFinding{
			NodeType:  f.NodeType,
			IsSeqScan: f.IsSeqScan,
			Message:   f.Message,
			Evidence:  f.Evidence,
		}
		if f.Category != nil {
			pf.Category = *f.Category
		}
		if f.Confidence != nil {
			pf.Confidence = *f.Confidence
		}
		if f.Schema != nil {
			pf.Schema = *f.Schema
		}
		if f.Relation != nil {
			pf.Relation = *f.Relation
		}
		if f.EstimatedCost != nil {
			pf.EstimatedCost = *f.EstimatedCost
		}
		if len(f.RelatedColumns) > 0 {
			pf.RelatedColumns = append([]string(nil), f.RelatedColumns...)
		}
		if f.IndexAdvice != nil {
			pf.IndexAdvice = indexAdviceFromAPI(f.IndexAdvice)
		}
		out = append(out, pf)
	}
	return out
}

func indexAdviceFromAPI(a *investigations.IndexAdvice) *queryrunner.IndexAdvice {
	if a == nil {
		return nil
	}
	out := &queryrunner.IndexAdvice{
		RelatedColumns: append([]string(nil), a.RelatedColumns...),
		Issues:         append([]string(nil), a.Issues...),
	}
	if a.PotentialBenefit != nil {
		out.PotentialBenefit = *a.PotentialBenefit
	}
	if a.WriteCost != nil {
		out.WriteCost = *a.WriteCost
	}
	if a.StorageCost != nil {
		out.StorageCost = *a.StorageCost
	}
	if a.CandidateDdl != nil {
		out.CandidateDDL = *a.CandidateDdl
	}
	return out
}

// RankCandidates generates rewrite + index-DDL candidates, dry-EXPLAINs rewrites,
// and ranks them by cost / partitions (and timing when analyze is requested).
func (s *InvestigationsService) RankCandidates(ctx context.Context, payload *investigations.RankCandidatesPayload) (*investigations.RankedCandidateList, error) {
	inv, err := s.Get(ctx, &investigations.GetPayload{ID: payload.ID})
	if err != nil {
		return nil, err
	}
	if ctx, err = s.postgrestReplayContext(ctx, inv); err != nil {
		return nil, err
	}

	baseSQL, err := planSQL(inv.SQL, inv.Binds)
	if err != nil {
		return nil, &investigations.ValidationError{Name: "validation_error", Message: err.Error(), Code: strPtr("VALIDATION_ERROR")}
	}
	analyze := payload.Analyze
	baselineAPI, err := s.queriesSvc.ExplainPlan(ctx, &queries.ExplainQueryPayload{
		SQL:          baseSQL,
		Analyze:      analyze,
		ConnectionID: &inv.ConnectionID,
	})
	if err != nil && analyze {
		baselineAPI, err = s.queriesSvc.ExplainPlan(ctx, &queries.ExplainQueryPayload{
			SQL:          baseSQL,
			Analyze:      false,
			ConnectionID: &inv.ConnectionID,
		})
		analyze = false
	}
	if err != nil {
		return nil, normalizeInvestigationError(err)
	}

	baselineMetrics, err := metricsFromExplainAPI(baselineAPI)
	if err != nil {
		return nil, &investigations.ValidationError{Name: "validation_error", Message: "could not read baseline plan metrics", Code: strPtr("VALIDATION_ERROR")}
	}

	// Prefer freshly explained findings (includes current IndexAdvice / DDL).
	// Stored investigation JSON may predate IndexAdvice shipping or lack catalog enrichment.
	findings := queryrunnerFindingsFromQueriesAPI(baselineAPI)
	if len(findings) == 0 {
		findings = queryrunnerFindingsFromInvestigation(inv.Explain)
	}

	wrapper := inv.PostgrestRequest != nil
	var scored []queryrunner.ScoredCandidate
	skippedCandidates := 0
	// Explained rewrites, so an index the original query cannot use can be
	// measured on the rewrite that makes it usable (see attributeIndexProjection).
	var explainedRewrites []explainedRewrite
	for _, rewrite := range queryrunner.SuggestRewritesForInvestigationWithTypes(ctx, inv.SQL, findings, wrapper, s.columnTypeResolverFor(inv.ConnectionID)) {
		rewriteSQL, sqlErr := planSQL(rewrite.SQL, inv.Binds)
		if sqlErr != nil {
			skippedCandidates++
			continue
		}
		afterAPI, explErr := s.queriesSvc.ExplainPlan(ctx, &queries.ExplainQueryPayload{
			SQL:          rewriteSQL,
			Analyze:      analyze,
			ConnectionID: &inv.ConnectionID,
		})
		if explErr != nil {
			skippedCandidates++
			continue
		}
		afterMetrics, mErr := metricsFromExplainAPI(afterAPI)
		if mErr != nil {
			skippedCandidates++
			continue
		}
		improved := []string{}
		if beforePlan, afterPlan, ok := planBytesPair(baselineAPI, afterAPI); ok {
			if cmp, cErr := queryrunner.ComparePlans(beforePlan, afterPlan); cErr == nil && cmp != nil {
				improved = cmp.Diff.Improved
			}
		}
		scored = append(scored, queryrunner.ScoreSQLRewrite(rewrite, baselineMetrics, afterMetrics, improved))
		explainedRewrites = append(explainedRewrites, explainedRewrite{sql: rewrite.SQL, planSQL: rewriteSQL, category: rewrite.Category, cost: afterMetrics.TotalCost})
	}
	for _, idxCand := range queryrunner.CollectIndexDDLCandidates(findings) {
		sc := s.attributeIndexProjection(ctx, inv.ConnectionID, baseSQL, baselineMetrics.TotalCost, idxCand, explainedRewrites, analyze)
		if sc.Unbuildable {
			continue
		}
		if wrapper && sc.NeedsPredicateRewrite {
			sc.Rationale += " " + postgrestIndexNeedsRewriteNote
		}
		scored = append(scored, sc)
	}
	scored = queryrunner.RankScoredCandidates(scored)

	out := &investigations.RankedCandidateList{
		Candidates: make([]*investigations.RankedCandidate, 0, len(scored)),
	}
	if rec := queryrunner.RankingRecommendation(scored, skippedCandidates); rec != "" {
		out.Recommendation = &rec
	}
	base := &investigations.RankedCandidateBaseline{
		TotalCost: &baselineMetrics.TotalCost,
	}
	parts := queryrunnerPartitionCount(baselineMetrics)
	base.PartitionsScanned = &parts
	if baselineMetrics.HasActualTiming {
		t := baselineMetrics.ExecutionTimeMs
		base.ExecutionTimeMs = &t
	}
	out.Baseline = base

	for _, c := range scored {
		out.Candidates = append(out.Candidates, scoredCandidateToAPI(c))
	}
	return out, nil
}

// explainedRewrite is a system rewrite whose plan was explained for ranking.
type explainedRewrite struct {
	sql      string // as suggested, with any $n placeholders (returned to the caller)
	planSQL  string // with captured binds substituted (what EXPLAIN and hypopg plan)
	category string
	cost     float64
}

// indexBenefitEpsilon is the planner-cost change below which a hypothetical
// index is treated as adding nothing.
const indexBenefitEpsilon = 0.01

// attributeIndexProjection projects an index DDL candidate with hypopg. A
// context (the original query, or one explained rewrite) qualifies only when
// the index itself lowers that context's planner cost. Among qualifying
// contexts the one with the cheapest final plan is kept, and its cost is
// reported against the common original baseline so every candidate ranks on
// the same scale. When that context is a rewrite, the candidate carries the
// rewrite's exact SQL: the index is recommended together with it, never on
// the rewrite's own savings. An index that qualifies nowhere keeps its
// projection on the original query, which ranking treats as no improvement.
//
// An expression index's projection rests on the planner's default selectivity
// for the expression. When ranking with ANALYZE, the rows its predicate
// matches are counted so ScoreIndexProjection can rank it on a measured bound.
func (s *InvestigationsService) attributeIndexProjection(ctx context.Context, connectionID, baseSQL string, baselineCost float64, idx queryrunner.ScoredCandidate, rewrites []explainedRewrite, analyze bool) queryrunner.ScoredCandidate {
	proj := s.queriesSvc.ProjectIndexCost(ctx, &connectionID, baseSQL, idx.DDL, baselineCost)
	if proj.Method != queryrunner.IndexProjectionHypopg || !proj.Available {
		return queryrunner.ScoreIndexProjection(idx, proj)
	}
	if idx.Expression && idx.Predicate != "" && analyze {
		sel, err := s.queriesSvc.MeasureExpressionSelectivity(ctx, &connectionID, idx.Schema, idx.Relation, idx.Predicate)
		if err == nil {
			idx.Selectivity = &sel
		} else {
			idx.Rationale += " Counting the rows its predicate matches failed, so it stays unmeasured."
		}
	}
	baseMarginal := proj.ProjectedCost - baselineCost
	bestCost := math.Inf(1)
	if baseMarginal < -indexBenefitEpsilon {
		bestCost = proj.ProjectedCost
	}
	var enabling *explainedRewrite
	var enabled queryrunner.IndexProjection
	for i := range rewrites {
		rw := &rewrites[i]
		p := s.queriesSvc.ProjectIndexCost(ctx, &connectionID, rw.planSQL, idx.DDL, rw.cost)
		if p.Method != queryrunner.IndexProjectionHypopg || !p.Available || p.ProjectedCost-rw.cost >= -indexBenefitEpsilon {
			continue
		}
		if p.ProjectedCost < bestCost-indexBenefitEpsilon {
			bestCost, enabling, enabled = p.ProjectedCost, rw, p
		}
	}
	if enabling == nil {
		sc := queryrunner.ScoreIndexProjection(idx, proj)
		if baseMarginal >= -indexBenefitEpsilon && len(rewrites) > 0 {
			sc.Rationale += " The hypothetical index lowers no planner cost, on the original query or on any generated rewrite."
		}
		return sc
	}
	marginal := enabled.ProjectedCost - enabling.cost
	enabled.BaselineCost = baselineCost
	enabled.CostDelta = enabled.ProjectedCost - baselineCost
	sc := queryrunner.ScoreIndexProjection(idx, enabled)
	sc.SQL = enabling.sql
	// An index that also lowers the original query's cost does not depend on
	// the rewrite; it is only cheapest paired with it. Say which.
	lead := fmt.Sprintf("Requires the %s rewrite shown with it", enabling.category)
	if baseMarginal < -indexBenefitEpsilon {
		lead = fmt.Sprintf("Paired with the %s rewrite shown with it, which it does not require (the index also lowers the original query's cost)", enabling.category)
	}
	sc.Rationale += fmt.Sprintf(" %s: projected together, that is the cheapest plan with this index (rewrite alone %.2f, with this index %.2f, so the index adds %.2f; on the original query the index adds %.2f).", lead, enabling.cost, enabled.ProjectedCost, marginal, baseMarginal)
	return sc
}

func scoredCandidateToAPI(c queryrunner.ScoredCandidate) *investigations.RankedCandidate {
	out := &investigations.RankedCandidate{
		Kind:      c.Kind,
		Rankable:  c.Rankable,
		Rationale: c.Rationale,
	}
	if c.Rank > 0 {
		r := int32(c.Rank)
		out.Rank = &r
	}
	if c.SQL != "" {
		out.SQL = &c.SQL
	}
	if c.DDL != "" {
		out.Ddl = &c.DDL
	}
	if c.Category != "" {
		out.Category = &c.Category
	}
	if c.Confidence != "" {
		out.Confidence = &c.Confidence
	}
	if c.Rankable {
		tc, cd := c.TotalCost, c.CostDelta
		ps, pd := c.PartitionsScanned, c.PartitionsDelta
		out.TotalCost = &tc
		out.CostDelta = &cd
		out.PartitionsScanned = &ps
		out.PartitionsDelta = &pd
		if c.HasTiming {
			t := c.ExecutionTimeMs
			out.ExecutionTimeMs = &t
		}
	}
	if len(c.Improved) > 0 {
		out.Improved = append([]string(nil), c.Improved...)
	}
	if c.ProjectionMethod != "" {
		m := c.ProjectionMethod
		out.ProjectionMethod = &m
	}
	return out
}

func metricsFromExplainAPI(exp *queries.ExplainQueryResult) (queryrunner.PlanMetrics, error) {
	if exp == nil {
		return queryrunner.PlanMetrics{}, errNoPlan
	}
	planBytes, err := json.Marshal(exp.Plan)
	if err != nil {
		return queryrunner.PlanMetrics{}, err
	}
	// Explain API returns the inner plan object; MetricsFromPlan expects the
	// top-level EXPLAIN JSON array wrapping {"Plan": ...}.
	if !isExplainRootArray(planBytes) {
		wrapped, _ := json.Marshal([]map[string]any{{"Plan": exp.Plan}})
		planBytes = wrapped
	}
	m, err := queryrunner.MetricsFromPlan(planBytes)
	if err != nil {
		return queryrunner.PlanMetrics{}, err
	}
	if m.TotalCost == 0 && exp.TotalCost > 0 {
		m.TotalCost = exp.TotalCost
	}
	// Only fold in the API's timing when it is an OBSERVED server execution time
	// (ANALYZE), never the request wall clock. MetricsFromPlan already reads
	// "Actual Total Time" from the same plan, so this is a belt-and-suspenders
	// fallback for a trimmed plan payload.
	if exp.EvidenceMode == queryrunner.EvidenceObserved && exp.ServerExecutionTimeMs != nil &&
		*exp.ServerExecutionTimeMs > 0 && !m.HasActualTiming {
		m.ExecutionTimeMs = *exp.ServerExecutionTimeMs
		m.HasActualTiming = true
	}
	return m, nil
}

var errNoPlan = errors.New("no plan")

func isExplainRootArray(b []byte) bool {
	for _, c := range b {
		if c == ' ' || c == '\n' || c == '\t' || c == '\r' {
			continue
		}
		return c == '['
	}
	return false
}

func planBytesPair(before, after *queries.ExplainQueryResult) (json.RawMessage, json.RawMessage, bool) {
	if before == nil || after == nil {
		return nil, nil, false
	}
	bb, err1 := json.Marshal([]map[string]any{{"Plan": before.Plan}})
	ab, err2 := json.Marshal([]map[string]any{{"Plan": after.Plan}})
	if err1 != nil || err2 != nil {
		return nil, nil, false
	}
	return bb, ab, true
}

func queryrunnerFindingsFromQueriesAPI(exp *queries.ExplainQueryResult) []queryrunner.PlanFinding {
	if exp == nil {
		return nil
	}
	out := make([]queryrunner.PlanFinding, 0, len(exp.Findings))
	for _, f := range exp.Findings {
		if f == nil {
			continue
		}
		pf := queryrunner.PlanFinding{
			NodeType:       f.NodeType,
			IsSeqScan:      f.IsSeqScan,
			Message:        f.Message,
			Evidence:       f.Evidence,
			RelatedColumns: append([]string(nil), f.RelatedColumns...),
		}
		if f.Category != nil {
			pf.Category = *f.Category
		}
		if f.Confidence != nil {
			pf.Confidence = *f.Confidence
		}
		if f.Schema != nil {
			pf.Schema = *f.Schema
		}
		if f.Relation != nil {
			pf.Relation = *f.Relation
		}
		if f.EstimatedCost != nil {
			pf.EstimatedCost = *f.EstimatedCost
		}
		if f.IndexAdvice != nil {
			pf.IndexAdvice = &queryrunner.IndexAdvice{
				RelatedColumns: append([]string(nil), f.IndexAdvice.RelatedColumns...),
				Issues:         append([]string(nil), f.IndexAdvice.Issues...),
			}
			if f.IndexAdvice.PotentialBenefit != nil {
				pf.IndexAdvice.PotentialBenefit = *f.IndexAdvice.PotentialBenefit
			}
			if f.IndexAdvice.WriteCost != nil {
				pf.IndexAdvice.WriteCost = *f.IndexAdvice.WriteCost
			}
			if f.IndexAdvice.StorageCost != nil {
				pf.IndexAdvice.StorageCost = *f.IndexAdvice.StorageCost
			}
			if f.IndexAdvice.CandidateDdl != nil {
				pf.IndexAdvice.CandidateDDL = *f.IndexAdvice.CandidateDdl
			}
		}
		out = append(out, pf)
	}
	return out
}

func queryrunnerPartitionCount(m queryrunner.PlanMetrics) float64 {
	if m.HasPartitionAppend {
		return m.PartitionsScanned
	}
	if m.PartitionsScanned > 0 {
		return m.PartitionsScanned
	}
	return 1
}

// AddCandidate adds a candidate rewrite and compares plans.
func (s *InvestigationsService) AddCandidate(ctx context.Context, payload *investigations.AddCandidatePayload) (*investigations.Investigation, error) {
	inv, err := s.Get(ctx, &investigations.GetPayload{ID: payload.ID})
	if err != nil {
		return nil, err
	}
	if ctx, err = s.postgrestReplayContext(ctx, inv); err != nil {
		return nil, err
	}
	beforeSQL, afterSQL, binds, err := investigationCompareSQL(inv, payload)
	if err != nil {
		return nil, &investigations.ValidationError{Name: "validation_error", Message: err.Error(), Code: strPtr("VALIDATION_ERROR")}
	}
	compareBinds := binds
	if inv.PostgrestRequest != nil {
		// Captured text has already been substituted without guessing its type.
		compareBinds = nil
	}

	// EXPLAIN ANALYZE only when the caller opts in (payload.analyze); estimate-only
	// otherwise. When ANALYZE was requested but is disabled server-side, fall back.
	wantAnalyze := payload.Analyze
	cmp, err := s.queriesSvc.ComparePlans(ctx, &queries.ComparePlansPayload{
		BeforeSQL:     beforeSQL,
		AfterSQL:      afterSQL,
		Analyze:       wantAnalyze,
		VerifyResults: payload.VerifyResults,
		ConnectionID:  &inv.ConnectionID,
		Binds:         compareBinds,
		TimingRuns:    payload.TimingRuns,
	})
	if err != nil && wantAnalyze {
		cmp, err = s.queriesSvc.ComparePlans(ctx, &queries.ComparePlansPayload{
			BeforeSQL:     beforeSQL,
			AfterSQL:      afterSQL,
			Analyze:       false,
			VerifyResults: payload.VerifyResults,
			ConnectionID:  &inv.ConnectionID,
			Binds:         compareBinds,
			TimingRuns:    payload.TimingRuns,
		})
	}
	if err != nil {
		return nil, normalizeInvestigationError(err)
	}

	cmpJSON, _ := json.Marshal(cmp)
	candidateExplainJSON, _ := json.Marshal(cmp.After)

	// Cost delta and equivalence, denormalized for listing the candidate history.
	var costDelta *float64
	if cmp.Before != nil && cmp.After != nil {
		d := cmp.After.TotalCost - cmp.Before.TotalCost
		costDelta = &d
	}
	var equivStatus *string
	if cmp.ResultEquivalenceStatus != nil && *cmp.ResultEquivalenceStatus != "" {
		equivStatus = cmp.ResultEquivalenceStatus
	}
	var bindsJSON []byte
	if len(binds) > 0 {
		bindsJSON, _ = json.Marshal(binds)
	}

	// Record this candidate in the history (one row per distinct SQL; a re-test
	// refreshes it) and point the investigation at it.
	if _, err := s.appPool.Exec(ctx, `
		INSERT INTO app.investigation_candidates (
			organization_id, investigation_id, candidate_sql, binds,
			candidate_explain, comparison, equivalence_status, cost_delta, source
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'manual')
		ON CONFLICT (investigation_id, md5(candidate_sql)) DO UPDATE SET
			binds = EXCLUDED.binds,
			candidate_explain = EXCLUDED.candidate_explain,
			comparison = EXCLUDED.comparison,
			equivalence_status = EXCLUDED.equivalence_status,
			cost_delta = EXCLUDED.cost_delta,
			updated_at = now()
	`, orgID(ctx), payload.ID, payload.CandidateSQL, bindsJSON,
		candidateExplainJSON, cmpJSON, equivStatus, costDelta); err != nil {
		return nil, err
	}

	_, err = s.appPool.Exec(ctx, `
		UPDATE app.investigations
		SET candidate_sql = $1, candidate_explain = $2, comparison = $3,
		    status = 'comparing', updated_at = now()
		WHERE id = $4 AND organization_id = $5
	`, payload.CandidateSQL, candidateExplainJSON, cmpJSON, payload.ID, orgID(ctx))
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, &investigations.GetPayload{ID: payload.ID})
}

// loadInvestigationCandidates returns the tested-candidate history, newest first,
// marking the one currently attached to the investigation.
func (s *InvestigationsService) loadInvestigationCandidates(ctx context.Context, invID string, currentSQL *string) []*investigations.InvestigationCandidate {
	rows, err := s.appPool.Query(ctx, `
		SELECT id::text, candidate_sql, binds, candidate_explain, comparison,
		       equivalence_status, cost_delta, source, created_at
		FROM app.investigation_candidates
		WHERE investigation_id = $1 AND organization_id = $2
		ORDER BY updated_at DESC
	`, invID, orgID(ctx))
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []*investigations.InvestigationCandidate
	for rows.Next() {
		var c investigations.InvestigationCandidate
		var bindsJSON, explainJSON, cmpJSON []byte
		var equiv, source *string
		var costDelta *float64
		var createdAt time.Time
		if err := rows.Scan(&c.ID, &c.CandidateSQL, &bindsJSON, &explainJSON, &cmpJSON,
			&equiv, &costDelta, &source, &createdAt); err != nil {
			return out
		}
		c.CreatedAt = createdAt.Format(time.RFC3339)
		c.EquivalenceStatus = equiv
		c.CostDelta = costDelta
		if source != nil {
			c.Source = source
		}
		if len(bindsJSON) > 0 && string(bindsJSON) != "null" {
			_ = json.Unmarshal(bindsJSON, &c.Binds)
		}
		if len(explainJSON) > 0 {
			var exp investigations.ExplainQueryResult
			if json.Unmarshal(explainJSON, &exp) == nil {
				c.CandidateExplain = &exp
			}
		}
		if len(cmpJSON) > 0 {
			var cmp investigations.ComparePlansResult
			if json.Unmarshal(cmpJSON, &cmp) == nil {
				c.Comparison = &cmp
			}
		}
		if currentSQL != nil && c.CandidateSQL == *currentSQL {
			cur := true
			c.IsCurrent = &cur
		}
		out = append(out, &c)
	}
	return out
}

// GenerateReport creates an engineering investigation report from collected evidence.
func (s *InvestigationsService) GenerateReport(ctx context.Context, payload *investigations.GenerateReportPayload) (*investigations.Investigation, error) {
	inv, err := s.Get(ctx, &investigations.GetPayload{ID: payload.ID})
	if err != nil {
		return nil, err
	}

	resultsSampled := false
	if inv.Comparison != nil {
		status := equivalenceStatusFromComparison(inv.Comparison)
		acceptSample := payload.AcceptSampleMatch != nil && *payload.AcceptSampleMatch
		// Recorded in the report's provenance so a reader can tell a report
		// shipped on full verification from one shipped on a bounded sample.
		resultsSampled = status == EquivalenceSampleMatch

		// SampleMatch is the fallback taken when full-result fingerprinting could
		// not run. It is supporting evidence, not verification, so it takes an
		// explicit human acknowledgement rather than being silently treated as
		// equivalent to VerifiedEqual.
		if status == EquivalenceSampleMatch && !acceptSample {
			return nil, &investigations.ValidationError{
				Name:    "validation_error",
				Message: "result equivalence is SampleMatch — a bounded sample matched but the full result was not verified. Re-run Compare plans until status is VerifiedEqual, or pass accept_sample_match=true; the report is then marked as resting on sampled evidence.",
				Code:    strPtr("EQUIVALENCE_SAMPLE_ONLY"),
			}
		}

		if !equivalenceIsShippable(status) {
			var notes *string
			if inv.Comparison != nil {
				notes = inv.Comparison.ResultEquivalenceNotes
			}
			return nil, &investigations.ValidationError{
				Name:    "validation_error",
				Message: equivalenceNotShippableMessage(status, notes),
				Code:    strPtr("EQUIVALENCE_NOT_EQUAL"),
			}
		}
	}

	var stat story.StatInput
	if inv.StatSnapshot != nil {
		stat = story.StatInput{
			MeanTimeMs:  inv.StatSnapshot.MeanTimeMs,
			TotalTimeMs: inv.StatSnapshot.TotalTimeMs,
			Calls:       inv.StatSnapshot.Calls,
		}
	}

	findings := planFindingsFromInvestigation(inv.Explain)
	var comparison *story.ComparisonInput
	if inv.Comparison != nil {
		metrics := make([]story.ComparisonMetricRow, 0, len(inv.Comparison.Metrics))
		for _, m := range inv.Comparison.Metrics {
			if m == nil {
				continue
			}
			row := story.ComparisonMetricRow{
				Evidence: m.Evidence,
				Before:   m.Before,
				After:    m.After,
				Change:   m.Change,
			}
			if m.Caveat != nil {
				row.Caveat = *m.Caveat
			}
			metrics = append(metrics, row)
		}
		improved := []string{}
		if inv.Comparison.Diff != nil {
			improved = inv.Comparison.Diff.Improved
		}
		comparison = &story.ComparisonInput{
			Metrics:                 metrics,
			Improved:                improved,
			ResultChecksumEqual:     inv.Comparison.ResultChecksumEqual,
			ResultEquivalenceStatus: ptrString(inv.Comparison.ResultEquivalenceStatus),
			ResultEquivalenceNotes:  ptrString(inv.Comparison.ResultEquivalenceNotes),
			ResultBeforeRowCount:    inv.Comparison.ResultBeforeRowCount,
			ResultAfterRowCount:     inv.Comparison.ResultAfterRowCount,
			ResultSampleRows:        inv.Comparison.ResultSampleRows,
		}
	}

	candidateSQL := ""
	if inv.CandidateSQL != nil {
		candidateSQL = *inv.CandidateSQL
	}
	fingerprint := ""
	if inv.QueryFingerprint != nil {
		fingerprint = *inv.QueryFingerprint
	}

	provenance := story.InvestigationProvenance{
		QueryFingerprint: fingerprint,
		GeneratedBy:      auth.PrincipalFromContext(ctx).UserID,
		ResultsSampled:   resultsSampled,
	}
	if inv.PostgrestRequest != nil {
		var plannerCost *float64
		if inv.Explain != nil {
			cost := inv.Explain.TotalCost
			plannerCost = &cost
		}
		provenance.PostgREST = postgrestEvidenceForReport(inv.PostgrestRequest, plannerCost, inv.SQL, inv.Binds)
	}
	invReport, narrative := story.BuildInvestigationReport(
		inv.Title, inv.SQL, candidateSQL, fingerprint, inv.ConnectionID,
		stat, findings, comparison, provenance,
	)

	// Persist the report and mark the investigation complete in one transaction.
	// Done separately, a failure between them leaves a stored report attached to
	// an investigation that still reports itself as incomplete.
	tx, err := s.appPool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	reportID, err := s.reportsSvc.InsertInvestigationReport(ctx, tx, inv, invReport, narrative)
	if err != nil {
		return nil, normalizeInvestigationError(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE app.investigations
		SET report_id = $1, status = 'complete', updated_at = now()
		WHERE id = $2 AND organization_id = $3
	`, reportID, payload.ID, orgID(ctx)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, &investigations.GetPayload{ID: payload.ID})
}

func planFindingsFromInvestigation(exp *investigations.ExplainQueryResult) []story.PlanFindingInput {
	if exp == nil {
		return nil
	}
	out := make([]story.PlanFindingInput, 0, len(exp.Findings))
	for _, f := range exp.Findings {
		if f == nil {
			continue
		}
		conf := ""
		if f.Confidence != nil {
			conf = *f.Confidence
		}
		cat := ""
		if f.Category != nil {
			cat = *f.Category
		}
		out = append(out, story.PlanFindingInput{
			NodeType:   f.NodeType,
			Category:   cat,
			Confidence: conf,
			Message:    f.Message,
			Evidence:   f.Evidence,
		})
	}
	return out
}

func sqlFingerprint(sql string) string {
	normalized := strings.Join(strings.Fields(strings.TrimSpace(strings.ToLower(sql))), " ")
	h := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(h[:8])
}

func equivalenceStatusFromComparison(cmp *investigations.ComparePlansResult) string {
	if cmp == nil {
		return EquivalenceUnverified
	}
	if cmp.ResultEquivalenceStatus != nil && *cmp.ResultEquivalenceStatus != "" {
		return normalizeEquivalenceStatus(*cmp.ResultEquivalenceStatus)
	}
	// Legacy comparisons stored before result_equivalence_status existed: derive
	// from the checksum flag, which was only ever set true for a full compare.
	if cmp.ResultChecksumEqual == nil {
		return EquivalenceUnverified
	}
	if *cmp.ResultChecksumEqual {
		return EquivalenceVerifiedEqual
	}
	return EquivalenceDifferent
}

// equivalenceIsShippable reports whether a report may be generated for this
// equivalence status.
//
// VerifiedEqual is full-result verification. SampleMatch is the fallback taken
// when full-result fingerprinting could not run, so it is listed here but the
// caller must additionally have supplied accept_sample_match: shipping on
// sampled evidence is a human decision, not a default.
func equivalenceIsShippable(status string) bool {
	return status == EquivalenceVerifiedEqual || status == EquivalenceSampleMatch
}

// equivalenceNotShippableMessage builds the report-generation error message
// for a non-shippable equivalence status. "Re-run Compare plans" is only
// useful advice when the cause is transient (nondeterministic sample
// ordering, a timeout) — a candidate that failed with a real Postgres error
// (division by zero, a type mismatch, a missing column) fails identically on
// every re-run, so an Unverified status whose notes say the *candidate*
// query hit one points at fixing the candidate SQL instead. compareResultEquivalence
// also produces a distinct "sample run failed on original SQL" note when the
// baseline fails instead — that's not the candidate's fault, and a combined
// "before_err=... after_err=..." note can't attribute the failure to either
// side, so both cases fall through to the generic retry advice rather than
// guessing which one to blame.
func equivalenceNotShippableMessage(status string, notes *string) string {
	switch status {
	case EquivalenceDifferent:
		return "result equivalence is Different — reconcile the candidate rewrite before generating a shippable report"
	case EquivalenceNotRequested:
		return "result equivalence was not checked — re-run Compare plans with result verification enabled before generating a shippable report"
	case EquivalenceUnverified:
		if notes != nil && strings.Contains(*notes, "candidate SQL") && strings.Contains(*notes, "ERROR:") {
			return "result equivalence could not be verified — the candidate SQL failed with a database error (see the comparison notes); fix the candidate, not just re-run the comparison, before generating a shippable report"
		}
	}
	return "result equivalence was not verified — re-run Compare plans with result verification until status is VerifiedEqual before generating a shippable report"
}

func normalizeInvestigationError(err error) error {
	if err == nil {
		return nil
	}
	var qv *queries.ValidationError
	if errors.As(err, &qv) {
		return &investigations.ValidationError{Name: qv.Name, Message: qv.Message, Code: qv.Code}
	}
	var rv *reports.ValidationError
	if errors.As(err, &rv) {
		return &investigations.ValidationError{Name: rv.Name, Message: rv.Message, Code: rv.Code}
	}
	return err
}

// Ensure InvestigationsService implements investigations.Service at compile time.
var _ investigations.Service = (*InvestigationsService)(nil)
