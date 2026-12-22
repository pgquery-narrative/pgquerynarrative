package queryrunner

import (
	"fmt"
	"regexp"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
)

// Values of PlanFinding.IndexKeyFor.
const (
	indexKeyJoin = "join"
	indexKeySort = "sort"
)

var plainColumnRe = regexp.MustCompile(`^[a-z_][a-z0-9_$]*$`)

// keyIndexFindings finds scans an index could serve through a key that sits on
// another plan node, which the per-node walk cannot see:
//
//   - join keys: a Seq Scan below a Hash/Merge Join or Nested Loop whose
//     condition compares one of its columns with the other side's
//     ("o.customer_id = c.id") — an index on that column lets the planner look
//     rows up instead of scanning the table;
//   - sort keys: a scan read whole and sorted only so a LIMIT can keep the
//     first rows ("ORDER BY amount DESC LIMIT 20") — an index on the sort key
//     returns them in order and stops early.
//
// Each finding's RelatedColumns are the scan's equality filter columns, then
// the key columns, so catalog enrichment drafts (filter, key) when it drafts
// anything. A key the scan's existing indexes already cover yields no DDL and
// is dropped there.
func keyIndexFindings(root map[string]interface{}) []PlanFinding {
	var out []PlanFinding
	seen := map[string]bool{}
	add := func(f PlanFinding) {
		k := f.IndexKeyFor + "|" + f.Schema + "|" + f.Relation + "|" + strings.Join(f.RelatedColumns, ",")
		if !seen[k] {
			seen[k] = true
			out = append(out, f)
		}
	}
	var walk func(node map[string]interface{}, underLimit bool)
	walk = func(node map[string]interface{}, underLimit bool) {
		nodeType, _ := node["Node Type"].(string)
		for _, cond := range []string{"Hash Cond", "Merge Cond", "Join Filter"} {
			if s, ok := node[cond].(string); ok && s != "" {
				for _, f := range joinKeyFindings(node, nodeType, s) {
					add(f)
				}
			}
		}
		if underLimit && (nodeType == "Sort" || nodeType == "Incremental Sort") {
			if f, ok := sortKeyFinding(node); ok {
				add(f)
			}
		}
		// A LIMIT reaches a Sort through nodes that pass rows on in order.
		keepLimit := nodeType == "Limit" || (underLimit && (nodeType == "Gather Merge" || nodeType == "Result"))
		for _, c := range planChildren(node) {
			walk(c, keepLimit)
		}
	}
	walk(root, false)
	return out
}

// planChildren returns node's child plans, leaving out subplans and initplans:
// their keys belong to another query level.
func planChildren(node map[string]interface{}) []map[string]interface{} {
	raw, _ := node["Plans"].([]interface{})
	var out []map[string]interface{}
	for _, c := range raw {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if rel, _ := m["Parent Relationship"].(string); rel == "SubPlan" || rel == "InitPlan" {
			continue
		}
		out = append(out, m)
	}
	return out
}

// joinKeyFindings returns one finding per Seq Scan below join that reads a
// column one of cond's "a.x = b.y" conjuncts compares with the other side.
func joinKeyFindings(join map[string]interface{}, nodeType, cond string) []PlanFinding {
	res, err := pg_query.Parse("SELECT 1 WHERE " + cond)
	if err != nil || len(res.GetStmts()) != 1 {
		return nil
	}
	where := res.GetStmts()[0].GetStmt().GetSelectStmt().GetWhereClause()
	if where == nil {
		return nil
	}
	keys := map[string][]string{} // alias -> join columns, in condition order
	var aliases []string
	for _, c := range andConjuncts(where) {
		ae := c.GetAExpr()
		if ae == nil || ae.GetKind() != pg_query.A_Expr_Kind_AEXPR_OP || len(ae.GetName()) != 1 {
			continue
		}
		if op, _ := stringNodeValue(ae.GetName()[0]); op != "=" {
			continue
		}
		lq, lc, lok := columnRefParts(ae.GetLexpr())
		rq, rc, rok := columnRefParts(ae.GetRexpr())
		if !lok || !rok || lq == "" || rq == "" || lq == rq {
			continue
		}
		for _, side := range [][2]string{{lq, lc}, {rq, rc}} {
			if _, ok := keys[side[0]]; !ok {
				aliases = append(aliases, side[0])
			}
			if !containsString(keys[side[0]], side[1]) {
				keys[side[0]] = append(keys[side[0]], side[1])
			}
		}
	}
	var out []PlanFinding
	for _, alias := range aliases {
		scan := findSeqScan(join, alias)
		if scan == nil {
			continue
		}
		cols := keys[alias]
		f := keyFinding(scan, indexKeyJoin, cols)
		f.Message = fmt.Sprintf("Sequential scan on %s feeds a %s on %s: an index on the join key lets the planner look matching rows up instead of reading the whole table",
			relationOrNode("Seq Scan", f.Schema, f.Relation), nodeType, strings.Join(cols, ", "))
		out = append(out, f)
	}
	return out
}

// findSeqScan returns the Seq Scan in node's subtree whose alias is alias (or,
// for a partition, alias_N), or nil.
func findSeqScan(node map[string]interface{}, alias string) map[string]interface{} {
	for _, c := range planChildren(node) {
		if t, _ := c["Node Type"].(string); t == "Seq Scan" {
			if a, _ := c["Alias"].(string); a == alias || isPartitionAlias(a, alias) {
				return c
			}
		}
		if s := findSeqScan(c, alias); s != nil {
			return s
		}
	}
	return nil
}

func isPartitionAlias(a, alias string) bool {
	rest, ok := strings.CutPrefix(a, alias+"_")
	if !ok || rest == "" {
		return false
	}
	for _, r := range rest {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// sortKeyFinding returns a finding for the scan directly below a top-N sort
// when every sort key is a plain column of that scan, all in one direction
// with default NULLS placement — the order a btree on them returns, read
// forward or backward.
func sortKeyFinding(sort map[string]interface{}) (PlanFinding, bool) {
	kids := planChildren(sort)
	if len(kids) != 1 {
		return PlanFinding{}, false
	}
	scan := kids[0]
	if rel, _ := scan["Relation Name"].(string); rel == "" {
		return PlanFinding{}, false
	}
	alias, _ := scan["Alias"].(string)
	raw, _ := sort["Sort Key"].([]interface{})
	var cols []string
	dir := ""
	for _, v := range raw {
		s, _ := v.(string)
		s = strings.TrimSpace(s)
		if strings.Contains(strings.ToUpper(s), "NULLS") {
			return PlanFinding{}, false
		}
		d := "ASC"
		if strings.HasSuffix(strings.ToUpper(s), " DESC") {
			d, s = "DESC", strings.TrimSpace(s[:len(s)-len(" DESC")])
		}
		if dir != "" && d != dir {
			return PlanFinding{}, false
		}
		dir = d
		if q, c, ok := strings.Cut(s, "."); ok {
			if q != alias {
				return PlanFinding{}, false
			}
			s = c
		}
		if !plainColumnRe.MatchString(s) {
			return PlanFinding{}, false
		}
		if !containsString(cols, s) {
			cols = append(cols, s)
		}
	}
	if len(cols) == 0 {
		return PlanFinding{}, false
	}
	f := keyFinding(scan, indexKeySort, cols)
	f.Message = fmt.Sprintf("%s on %s is read in full and sorted on %s only for a LIMIT: an index in that order returns the first rows without the sort",
		scan["Node Type"], relationOrNode("", f.Schema, f.Relation), strings.Join(cols, ", "))
	return f, true
}

// keyFinding builds the finding for scan with key columns cols, placed after
// the scan's equality filter columns.
func keyFinding(scan map[string]interface{}, purpose string, cols []string) PlanFinding {
	nodeType, _ := scan["Node Type"].(string)
	schema, _ := scan["Schema"].(string)
	relation, _ := scan["Relation Name"].(string)
	cost, _ := asFloat64(scan["Total Cost"])
	var related, evidence []string
	for _, k := range []string{"Filter", "Recheck Cond", "Index Cond"} {
		s, _ := scan[k].(string)
		if s == "" {
			continue
		}
		evidence = append(evidence, "Filter="+s)
		low := strings.ToLower(s)
		for _, c := range extractFilterColumns(s) {
			if columnLooksEqualityFiltered(c, low) && !containsString(related, c) && !containsString(cols, c) {
				related = append(related, c)
			}
		}
	}
	return PlanFinding{
		NodeType:       nodeType,
		Schema:         schema,
		Relation:       relation,
		EstimatedCost:  cost,
		IsSeqScan:      nodeType == "Seq Scan",
		Category:       CategoryIndexCandidate,
		Confidence:     "medium",
		Evidence:       append([]string{purpose + "_key=" + strings.Join(cols, ",")}, evidence...),
		RelatedColumns: append(related, cols...),
		IndexKeyFor:    purpose,
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
