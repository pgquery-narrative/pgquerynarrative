package queryrunner

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/jackc/pgx/v5"

	apperrors "github.com/pgquerynarrative/pgquerynarrative/internal/errors"
)

// ExpressionSelectivity measures the predicate an expression index serves.
//
// The planner has no statistics on an expression until an index on it exists
// and is analyzed, so it prices the predicate with a default share of the rows
// (0.5% for =, a third for a range), both for the current plan and for a
// hypothetical index. When no more rows match than it assumed, the real plan
// with the index costs at most what hypopg projected: the projection is a
// conservative bound and can be ranked. When more rows match, it overstates
// the saving.
type ExpressionSelectivity struct {
	// AssumedRows is the planner's estimate of the rows matching the predicate.
	AssumedRows float64
	// MatchedRows counts the matching rows, but only up to AssumedRows+1: the
	// count stops as soon as the assumption is exceeded.
	MatchedRows int64
}

// Conservative reports whether no more rows match than the planner assumed.
func (s ExpressionSelectivity) Conservative() bool {
	return float64(s.MatchedRows) <= s.AssumedRows
}

// MeasureExpressionSelectivity compares the planner's row estimate for
// predicate on relation (schema-qualified, as pgx.Identifier parts) with the
// rows that actually match. It executes the predicate, so it is gated like
// EXPLAIN ANALYZE, and it runs in a read-only transaction under the replay
// context, like every other plan for the statement.
func (r *Runner) MeasureExpressionSelectivity(ctx context.Context, schema, relation, predicate string) (ExpressionSelectivity, error) {
	if !r.allowExplainAnalyze {
		return ExpressionSelectivity{}, apperrors.ErrExplainAnalyzeDisabled
	}
	from := pgx.Identifier{schema, relation}.Sanitize()
	if schema == "" {
		from = pgx.Identifier{relation}.Sanitize()
	}
	selectSQL := "SELECT 1 FROM " + from + " WHERE " + predicate
	if err := r.activeValidator(ctx).Validate(selectSQL); err != nil {
		return ExpressionSelectivity{}, fmt.Errorf("query validation failed: %w", err)
	}
	if _, _, err := ExtractReadOnlySQL(selectSQL); err != nil {
		return ExpressionSelectivity{}, fmt.Errorf("query validation failed: %w", err)
	}
	pool := r.activePool(ctx)
	if pool == nil {
		return ExpressionSelectivity{}, fmt.Errorf("%w: read-only pool unavailable", apperrors.ErrQueryExecutionFailed)
	}
	// Discarded afterwards for the same reason as every EXPLAIN (see
	// discardConn): evaluating the predicate can run a function's body.
	conn, err := r.acquireConn(ctx, pool)
	if err != nil {
		return ExpressionSelectivity{}, r.acquireFailed(err)
	}
	defer discardConn(conn)
	queryCtx, cancel := context.WithTimeout(ctx, r.queryLimit)
	defer cancel()
	tx, err := conn.BeginTx(queryCtx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return ExpressionSelectivity{}, executionFailed(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := r.applyReplay(queryCtx, tx); err != nil {
		return ExpressionSelectivity{}, executionFailed(err)
	}
	// A parallel plan reports rows per worker; a serial one reports the total.
	if _, err := tx.Exec(queryCtx, "SET LOCAL max_parallel_workers_per_gather = 0"); err != nil {
		return ExpressionSelectivity{}, executionFailed(err)
	}
	var planText string
	if err := tx.QueryRow(queryCtx, "EXPLAIN (FORMAT JSON) "+selectSQL).Scan(&planText); err != nil {
		return ExpressionSelectivity{}, executionFailed(err)
	}
	var plans []struct {
		Plan struct {
			Rows float64 `json:"Plan Rows"`
		}
	}
	if err := json.Unmarshal([]byte(planText), &plans); err != nil || len(plans) != 1 {
		return ExpressionSelectivity{}, fmt.Errorf("unreadable plan for the indexed predicate")
	}
	assumed := plans[0].Plan.Rows
	// The limit is inlined, not bound: a predicate from a generic plan can
	// hold its own $n, which must fail here rather than take this value.
	countSQL := fmt.Sprintf("SELECT count(*) FROM (%s LIMIT %d) s", selectSQL, int64(math.Floor(assumed))+1)
	var matched int64
	if err := tx.QueryRow(queryCtx, countSQL).Scan(&matched); err != nil {
		return ExpressionSelectivity{}, executionFailed(err)
	}
	return ExpressionSelectivity{AssumedRows: assumed, MatchedRows: matched}, nil
}
