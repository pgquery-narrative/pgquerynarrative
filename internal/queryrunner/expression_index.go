package queryrunner

import (
	"fmt"
	"hash/fnv"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// maxExpressionIndexKeys caps the keys of a drafted expression index: btree
// serves leading equality keys plus at most one trailing range key.
const maxExpressionIndexKeys = 3

// exprIndexKey is one key of a drafted expression index, taken from one
// conjunct of a scan's Filter that compares an expression over the scanned
// table's columns with a constant.
type exprIndexKey struct {
	expr     *pg_query.Node // unqualified column references
	text     string         // expr deparsed, for dedup and matching existing indexes
	pred     string         // every conjunct on expr, unqualified: what the index serves
	cols     []string
	equality bool
	pattern  bool // LIKE prefix: needs text_pattern_ops under a non-C collation
}

// castIsNoOp reports whether casting column col to type typ is a no-op the
// planner sees through (same type or binary-coercible, e.g. varchar to text),
// so a plain index on col already serves the predicate. A false answer must
// be certain: report true when in doubt.
type castIsNoOp func(col, typ string) bool

// expressionIndexFinding drafts an index_candidate finding for an expression
// index from a seq scan finding whose Filter compares an expression over the
// scanned table's columns (lower(email), payload->>'k', code::int, a || b,
// ...) with a constant. A plain index on those columns cannot serve such a
// predicate; only an index on the same expression can. The DDL is for expert
// review only and is never executed: RankCandidates projects it with hypopg,
// which also refuses an expression PostgreSQL could not index (one that is
// not IMMUTABLE).
func expressionIndexFinding(f PlanFinding, st tableCatalogStats, noOp castIsNoOp) (PlanFinding, bool) {
	if !f.IsSeqScan || f.Filter == "" || f.Relation == "" || isSmallTable(st) {
		return PlanFinding{}, false
	}
	keys := expressionIndexKeys(f.Filter, f.Alias, noOp)
	if len(keys) == 0 {
		return PlanFinding{}, false
	}
	if existing := existingExpressionIndex(st.Indexes, keys[0].text); existing != "" {
		return PlanFinding{}, false
	}
	ddlSchema, ddlRelation := f.Schema, f.Relation
	isPartitionParent := st.ParentRelation != ""
	if isPartitionParent {
		ddlSchema, ddlRelation = st.ParentSchema, st.ParentRelation
	}
	ddl := draftExpressionIndexDDL(ddlSchema, ddlRelation, keys, isPartitionParent)
	if ddl == "" {
		return PlanFinding{}, false
	}

	var cols, exprs, preds []string
	seen := map[string]bool{}
	for _, k := range keys {
		exprs = append(exprs, k.text)
		preds = append(preds, k.pred)
		for _, c := range k.cols {
			if !seen[c] {
				seen[c] = true
				cols = append(cols, c)
			}
		}
	}
	benefit := fmt.Sprintf(
		"the predicate filters on %s, which a plain index on (%s) cannot serve; an index on the same expression can",
		strings.Join(exprs, ", "), strings.Join(cols, ", "),
	)
	if !keys[0].equality {
		benefit += ". A hypothetical index has no statistics for its expression, so the planner estimates a range or pattern predicate on it with default selectivity: a projection showing no gain is not evidence the index would not help — build it on a replica and ANALYZE to measure"
	}
	advice := &IndexAdvice{
		RelatedColumns:   cols,
		Issues:           []string{"no_covering_index", "expression"},
		PotentialBenefit: benefit,
		WriteCost:        "adds one index entry, computed from the expression, on every INSERT and on every UPDATE touching these columns",
		CandidateDDL:     ddl,
	}
	if st.EstimatedRows > 0 {
		advice.StorageCost = fmt.Sprintf("~%s", formatBytes(estimateIndexSizeBytes(st)))
	} else {
		advice.StorageCost = "unknown (no catalog row-count estimate available)"
	}
	return PlanFinding{
		NodeType:      f.NodeType,
		Schema:        f.Schema,
		Relation:      f.Relation,
		EstimatedCost: f.EstimatedCost,
		IsSeqScan:     true,
		Category:      CategoryIndexCandidate,
		Confidence:    "medium",
		// Columns only: the expression can quote a literal (payload->>'key'),
		// and Message survives SQL redaction while IndexAdvice does not.
		Message: fmt.Sprintf("Sequential scan on %s filters on an expression over (%s) that no index covers", relationOrNode(f.NodeType, f.Schema, f.Relation), strings.Join(cols, ", ")),
		// Filter= is the predicate the index serves, which ranking measures
		// (see Runner.MeasureExpressionSelectivity). Redaction drops it.
		Evidence:       []string{"expression_index_candidate", "Filter=" + strings.Join(preds, " AND ")},
		RelatedColumns: cols,
		IndexAdvice:    advice,
	}, true
}

// expressionIndexKeys returns the index keys for the conjuncts of filter that
// compare an expression over alias's columns with a constant: equality keys
// first, then at most one range or LIKE-prefix key. It returns nil when
// filter does not parse (plan text such as "SubPlan 1" or "(InitPlan 1).col1"
// is not SQL) or has no such conjunct.
func expressionIndexKeys(filter, alias string, noOp castIsNoOp) []exprIndexKey {
	res, err := pg_query.Parse("SELECT 1 WHERE " + filter)
	if err != nil || len(res.GetStmts()) != 1 {
		return nil
	}
	sel := res.GetStmts()[0].GetStmt().GetSelectStmt()
	if sel == nil || sel.GetWhereClause() == nil {
		return nil
	}
	var eq, other []exprIndexKey
	seen := map[string]bool{}
	// Every conjunct on a key's expression is an index condition, such as
	// both bounds of a range, so each key's predicate holds all of them.
	preds := map[string][]string{}
	for _, c := range andConjuncts(sel.GetWhereClause()) {
		k, ok := conjunctIndexKey(c, alias, noOp)
		if ok {
			preds[k.text] = append(preds[k.text], k.pred)
		}
		if !ok || seen[k.text] {
			continue
		}
		seen[k.text] = true
		if k.equality {
			eq = append(eq, k)
		} else {
			other = append(other, k)
		}
	}
	keys := eq
	if len(keys) > maxExpressionIndexKeys {
		keys = keys[:maxExpressionIndexKeys]
	}
	if len(other) > 0 && len(keys) < maxExpressionIndexKeys {
		keys = append(keys, other[0])
	}
	for i := range keys {
		keys[i].pred = strings.Join(preds[keys[i].text], " AND ")
	}
	return keys
}

func andConjuncts(n *pg_query.Node) []*pg_query.Node {
	if be := n.GetBoolExpr(); be != nil && be.GetBoolop() == pg_query.BoolExprType_AND_EXPR {
		var out []*pg_query.Node
		for _, a := range be.GetArgs() {
			out = append(out, andConjuncts(a)...)
		}
		return out
	}
	return []*pg_query.Node{n}
}

// conjunctIndexKey matches "expr op const" or "const op expr" for a btree
// operator, "expr = ANY (const array)", and "expr LIKE 'prefix%'".
func conjunctIndexKey(n *pg_query.Node, alias string, noOp castIsNoOp) (exprIndexKey, bool) {
	ae := n.GetAExpr()
	if ae == nil || len(ae.GetName()) != 1 {
		return exprIndexKey{}, false
	}
	op, ok := stringNodeValue(ae.GetName()[0])
	if !ok {
		return exprIndexKey{}, false
	}
	l, r := ae.GetLexpr(), ae.GetRexpr()
	var expr, konst *pg_query.Node
	switch {
	case isIndexConstSide(r):
		expr, konst = l, r
	case isIndexConstSide(l) && ae.GetKind() == pg_query.A_Expr_Kind_AEXPR_OP:
		expr, konst = r, l
	default:
		return exprIndexKey{}, false
	}
	k := exprIndexKey{}
	switch ae.GetKind() {
	case pg_query.A_Expr_Kind_AEXPR_OP:
		switch op {
		case "=":
			k.equality = true
		case "<", ">", "<=", ">=":
		case "~~":
			// Only a prefix pattern can use a btree, and only as the right operand.
			p, ok := stringConstValue(konst)
			if !ok || konst != r || p == "" || p[0] == '%' || p[0] == '_' {
				return exprIndexKey{}, false
			}
			k.pattern = true
		default:
			return exprIndexKey{}, false
		}
	case pg_query.A_Expr_Kind_AEXPR_OP_ANY:
		if op != "=" {
			return exprIndexKey{}, false
		}
		k.equality = true
	default:
		return exprIndexKey{}, false
	}
	stripped, cols, ok := indexableExpression(expr, alias, noOp)
	if !ok {
		return exprIndexKey{}, false
	}
	text, ok := deparseExpr(stripped)
	if !ok {
		return exprIndexKey{}, false
	}
	conj, ok := proto.Clone(n).(*pg_query.Node)
	if !ok {
		return exprIndexKey{}, false
	}
	if expr == l {
		conj.GetAExpr().Lexpr = stripped
	} else {
		conj.GetAExpr().Rexpr = stripped
	}
	pred, ok := deparseExpr(conj)
	if !ok {
		return exprIndexKey{}, false
	}
	k.expr, k.text, k.cols, k.pred = stripped, text, cols, pred
	return k, true
}

// isIndexConstSide reports whether n is a value the predicate compares with:
// a constant (possibly cast), an ARRAY[...] of constants, or a $n parameter.
func isIndexConstSide(n *pg_query.Node) bool {
	if n == nil {
		return false
	}
	if isConstNode(n) || n.GetParamRef() != nil {
		return true
	}
	if tc := n.GetTypeCast(); tc != nil {
		return isIndexConstSide(tc.GetArg())
	}
	if arr := n.GetAArrayExpr(); arr != nil {
		for _, e := range arr.GetElements() {
			if !isIndexConstSide(e) {
				return false
			}
		}
		return len(arr.GetElements()) > 0
	}
	return false
}

// indexableExpression returns expr with its column references unqualified,
// and the columns it reads, when expr is something only an expression index
// can serve: not a bare column (or a no-op cast of one), reading at least one
// column of this scan and nothing else (no parameter, subquery, outer column,
// whole-row or system reference).
func indexableExpression(expr *pg_query.Node, alias string, noOp castIsNoOp) (*pg_query.Node, []string, bool) {
	if expr == nil || expr.GetColumnRef() != nil {
		return nil, nil, false
	}
	if tc := expr.GetTypeCast(); tc != nil && tc.GetArg().GetColumnRef() != nil {
		_, col, ok := columnRefParts(tc.GetArg())
		if !ok || noOp(col, typeNameString(tc.GetTypeName())) {
			return nil, nil, false
		}
	}
	clone, ok := proto.Clone(expr).(*pg_query.Node)
	if !ok {
		return nil, nil, false
	}
	var cols []string
	seen := map[string]bool{}
	bad := false
	walkProto(clone, func(m proto.Message) bool {
		switch v := m.(type) {
		case *pg_query.ParamRef, *pg_query.SubLink, *pg_query.A_Star:
			bad = true
		case *pg_query.FuncCall:
			if v.GetOver() != nil || v.GetAggStar() || v.GetAggDistinct() || len(v.GetAggOrder()) > 0 || v.GetAggFilter() != nil {
				bad = true
			}
		case *pg_query.ColumnRef:
			q, col, ok := columnRefParts(&pg_query.Node{Node: &pg_query.Node_ColumnRef{ColumnRef: v}})
			if !ok || (q != "" && !strings.EqualFold(q, alias)) || isSystemColumn(col) {
				bad = true
				return false
			}
			v.Fields = []*pg_query.Node{pg_query.MakeStrNode(col)}
			if !seen[col] {
				seen[col] = true
				cols = append(cols, col)
			}
			return false
		}
		return !bad
	})
	if bad || len(cols) == 0 {
		return nil, nil, false
	}
	return clone, cols, true
}

func isSystemColumn(col string) bool {
	switch strings.ToLower(col) {
	case "ctid", "xmin", "xmax", "cmin", "cmax", "tableoid":
		return true
	}
	return false
}

// typeNameString renders a TypeName as to_regtype accepts it, e.g.
// pg_catalog.int4, or "" when it cannot.
func typeNameString(tn *pg_query.TypeName) string {
	if tn == nil || len(tn.GetArrayBounds()) > 0 {
		return ""
	}
	parts := make([]string, 0, len(tn.GetNames()))
	for _, n := range tn.GetNames() {
		s, ok := stringNodeValue(n)
		if !ok {
			return ""
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ".")
}

// walkProto visits every message reachable from m; fn returns false to skip
// a message's children.
func walkProto(m proto.Message, fn func(proto.Message) bool) {
	if m == nil || !fn(m) {
		return
	}
	m.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind || fd.IsMap() {
			return true
		}
		if fd.IsList() {
			l := v.List()
			for i := 0; i < l.Len(); i++ {
				walkProto(l.Get(i).Message().Interface(), fn)
			}
			return true
		}
		walkProto(v.Message().Interface(), fn)
		return true
	})
}

func deparseExpr(n *pg_query.Node) (string, bool) {
	sql, err := pg_query.Deparse(&pg_query.ParseResult{Stmts: []*pg_query.RawStmt{{Stmt: &pg_query.Node{
		Node: &pg_query.Node_SelectStmt{SelectStmt: &pg_query.SelectStmt{
			TargetList: []*pg_query.Node{{Node: &pg_query.Node_ResTarget{ResTarget: &pg_query.ResTarget{Val: n}}}},
		}},
	}}}})
	if err != nil || !strings.HasPrefix(sql, "SELECT ") {
		return "", false
	}
	return strings.TrimPrefix(sql, "SELECT "), true
}

// existingExpressionIndex returns the name of a valid index whose leading key
// is the expression text (deparsed the same way), or "".
func existingExpressionIndex(indexes []IndexDefinition, text string) string {
	for _, idx := range indexes {
		if !idx.IsValid || idx.Predicate != "" {
			continue
		}
		res, err := pg_query.Parse(idx.Definition)
		if err != nil || len(res.GetStmts()) != 1 {
			continue
		}
		is := res.GetStmts()[0].GetStmt().GetIndexStmt()
		if is == nil || len(is.GetIndexParams()) == 0 {
			continue
		}
		lead := is.GetIndexParams()[0].GetIndexElem()
		if lead == nil || lead.GetExpr() == nil {
			continue
		}
		stripped, _, ok := indexableExpression(lead.GetExpr(), "", func(string, string) bool { return false })
		if !ok {
			continue
		}
		if t, ok := deparseExpr(stripped); ok && t == text {
			return idx.Name
		}
	}
	return ""
}

// draftExpressionIndexDDL builds a CREATE INDEX statement over keys, for
// expert review only (see draftCandidateDDL).
func draftExpressionIndexDDL(schema, relation string, keys []exprIndexKey, isPartitionParent bool) string {
	params := make([]*pg_query.Node, 0, len(keys))
	var nameCols []string
	for _, k := range keys {
		elem := &pg_query.IndexElem{Expr: k.expr, Ordering: pg_query.SortByDir_SORTBY_DEFAULT, NullsOrdering: pg_query.SortByNulls_SORTBY_NULLS_DEFAULT}
		if k.pattern {
			elem.Opclass = []*pg_query.Node{pg_query.MakeStrNode("text_pattern_ops")}
		}
		params = append(params, &pg_query.Node{Node: &pg_query.Node_IndexElem{IndexElem: elem}})
		nameCols = append(nameCols, k.cols...)
	}
	// Several expressions over one column must not share a name.
	h := fnv.New32a()
	for _, k := range keys {
		_, _ = h.Write([]byte(k.text + "\x00"))
	}
	suffix := fmt.Sprintf("_expr_%08x", h.Sum32())
	name := "idx_" + relation + "_" + strings.Join(nameCols, "_")
	if len(name)+len(suffix) > 63 {
		name = name[:63-len(suffix)]
	}
	name += suffix
	stmt, err := pg_query.Deparse(&pg_query.ParseResult{Stmts: []*pg_query.RawStmt{{Stmt: &pg_query.Node{
		Node: &pg_query.Node_IndexStmt{IndexStmt: &pg_query.IndexStmt{
			Idxname:      name,
			Relation:     &pg_query.RangeVar{Schemaname: schema, Relname: relation, Inh: true, Relpersistence: "p"},
			AccessMethod: "btree",
			IndexParams:  params,
			Concurrent:   !isPartitionParent,
		}},
	}}}})
	// ExtractCreateIndexSQL ends the statement at the first ';', so an
	// expression holding one cannot be projected or reviewed safely.
	if err != nil || strings.Contains(stmt, ";") {
		return ""
	}
	note := "Verify on staging/a replica, check for lock contention, and confirm write/storage cost first."
	if isPartitionParent {
		note = "This builds the index on every partition, one at a time (PostgreSQL does not support CONCURRENTLY on a partitioned table) — each partition briefly locks while its index builds. Verify on staging/a replica and confirm write/storage cost first."
	}
	return fmt.Sprintf("-- CANDIDATE for expert review only — do not auto-apply. %s PostgreSQL builds it only if every function in the expression is IMMUTABLE.\n%s;", note, stmt)
}
