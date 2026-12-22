package queryrunner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func keyFindingsOf(t *testing.T, plan string) []string {
	t.Helper()
	var root map[string]interface{}
	if err := json.Unmarshal([]byte(plan), &root); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range keyIndexFindings(root) {
		out = append(out, f.IndexKeyFor+":"+f.Relation+"("+strings.Join(f.RelatedColumns, ",")+")")
	}
	return out
}

const ordersSeq = `{"Node Type": "Seq Scan", "Relation Name": "orders", "Schema": "w", "Alias": "o", "Total Cost": 8319}`

func TestKeyIndexFindings(t *testing.T) {
	cases := []struct {
		name, plan string
		want       []string
	}{
		{"hash join: the seq-scanned side gets its join key, the index-scanned side nothing",
			`{"Node Type": "Hash Join", "Hash Cond": "(o.customer_id = c.id)", "Plans": [` + ordersSeq + `,
			  {"Node Type": "Hash", "Plans": [{"Node Type": "Index Scan", "Relation Name": "customers", "Alias": "c"}]}]}`,
			[]string{"join:orders(customer_id)"}},
		{"equality filter columns lead the join key",
			`{"Node Type": "Hash Join", "Hash Cond": "(o.customer_id = c.id)", "Plans": [
			  {"Node Type": "Seq Scan", "Relation Name": "orders", "Alias": "o", "Filter": "((status = 'paid'::text) AND (amount > 5::numeric))"},
			  {"Node Type": "Hash", "Plans": [{"Node Type": "Index Scan", "Relation Name": "customers", "Alias": "c"}]}]}`,
			[]string{"join:orders(status,customer_id)"}},
		{"a multi-column merge key, both sides seq scanned",
			`{"Node Type": "Merge Join", "Merge Cond": "((a.x = b.x) AND (a.y = b.y))", "Plans": [
			  {"Node Type": "Sort", "Plans": [{"Node Type": "Seq Scan", "Relation Name": "ta", "Alias": "a"}]},
			  {"Node Type": "Sort", "Plans": [{"Node Type": "Seq Scan", "Relation Name": "tb", "Alias": "b"}]}]}`,
			[]string{"join:ta(x,y)", "join:tb(x,y)"}},
		{"a partition child's alias o_2 belongs to o",
			`{"Node Type": "Hash Join", "Hash Cond": "(o.customer_id = c.id)", "Plans": [
			  {"Node Type": "Append", "Plans": [{"Node Type": "Seq Scan", "Relation Name": "orders_p2", "Alias": "o_2"}]},
			  {"Node Type": "Hash", "Plans": [{"Node Type": "Index Scan", "Relation Name": "customers", "Alias": "c"}]}]}`,
			[]string{"join:orders_p2(customer_id)"}},
		{"a join key below a deeper join is found",
			`{"Node Type": "Hash Join", "Hash Cond": "(i.product_id = p.id)", "Plans": [
			  {"Node Type": "Hash Join", "Hash Cond": "(i.order_id = o.id)", "Plans": [
			    {"Node Type": "Seq Scan", "Relation Name": "order_items", "Alias": "i"},
			    {"Node Type": "Hash", "Plans": [{"Node Type": "Index Scan", "Relation Name": "orders", "Alias": "o"}]}]},
			  {"Node Type": "Hash", "Plans": [{"Node Type": "Seq Scan", "Relation Name": "products", "Alias": "p"}]}]}`,
			[]string{"join:order_items(product_id)", "join:products(id)", "join:order_items(order_id)"}},
		{"an expression, a constant or one alias on both sides is no join key",
			`{"Node Type": "Hash Join", "Hash Cond": "((lower(o.email) = c.email) AND (o.a = o.b) AND (o.k = 5))", "Plans": [` + ordersSeq + `]}`,
			nil},
		{"a subplan's scan is another query level",
			`{"Node Type": "Hash Join", "Hash Cond": "(o.customer_id = c.id)", "Plans": [
			  {"Node Type": "Index Scan", "Relation Name": "x", "Alias": "x", "Plans": [{"Node Type": "Seq Scan", "Relation Name": "orders", "Alias": "o", "Parent Relationship": "SubPlan"}]}]}`,
			nil},
		{"top-N: a LIMIT over a sorted seq scan, through Gather Merge",
			`{"Node Type": "Limit", "Plans": [{"Node Type": "Gather Merge", "Plans": [{"Node Type": "Sort", "Sort Key": ["amount DESC"], "Plans": [{"Node Type": "Seq Scan", "Relation Name": "orders", "Alias": "orders"}]}]}]}`,
			[]string{"sort:orders(amount)"}},
		{"top-N with an equality filter: filter column, then sort keys",
			`{"Node Type": "Limit", "Plans": [{"Node Type": "Sort", "Sort Key": ["orders.created_at DESC", "orders.id DESC"], "Plans": [
			  {"Node Type": "Bitmap Heap Scan", "Relation Name": "orders", "Alias": "orders", "Recheck Cond": "(status = 'paid'::text)"}]}]}`,
			[]string{"sort:orders(status,created_at,id)"}},
		{"a sort without a LIMIT reads everything anyway",
			`{"Node Type": "Sort", "Sort Key": ["amount"], "Plans": [` + ordersSeq + `]}`,
			nil},
		{"a LIMIT over an aggregate does not limit the sort below it",
			`{"Node Type": "Limit", "Plans": [{"Node Type": "Aggregate", "Plans": [{"Node Type": "Sort", "Sort Key": ["o.customer_id"], "Plans": [` + ordersSeq + `]}]}]}`,
			nil},
		{"mixed directions, explicit NULLS, an expression or another alias: no plain btree order",
			`{"Node Type": "Limit", "Plans": [{"Node Type": "Append", "Plans": [
			  {"Node Type": "Sort", "Sort Key": ["o.a", "o.b DESC"], "Plans": [` + ordersSeq + `]},
			  {"Node Type": "Sort", "Sort Key": ["o.a DESC NULLS LAST"], "Plans": [` + ordersSeq + `]},
			  {"Node Type": "Sort", "Sort Key": ["(lower(o.email))"], "Plans": [` + ordersSeq + `]},
			  {"Node Type": "Sort", "Sort Key": ["c.a"], "Plans": [` + ordersSeq + `]}]}]}`,
			nil},
		{"a sort over a join is not one scan's order",
			`{"Node Type": "Limit", "Plans": [{"Node Type": "Sort", "Sort Key": ["o.amount"], "Plans": [{"Node Type": "Nested Loop", "Plans": [` + ordersSeq + `]}]}]}`,
			nil},
	}
	for _, c := range cases {
		got := keyFindingsOf(t, c.plan)
		if strings.Join(got, " ") != strings.Join(c.want, " ") {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

// Without catalogs there is no index draft to back a key finding, so none is reported.
func TestAnalyzePlanJSONWithoutCatalogDropsKeyFindings(t *testing.T) {
	plan := `[{"Plan": {"Node Type": "Hash Join", "Hash Cond": "(o.customer_id = c.id)", "Total Cost": 9000, "Plans": [` + ordersSeq + `,
	  {"Node Type": "Hash", "Plans": [{"Node Type": "Index Scan", "Relation Name": "customers", "Alias": "c"}]}]}}]`
	a, err := AnalyzePlanJSON(context.Background(), nil, []byte(plan))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range a.Findings {
		if f.IndexKeyFor != "" {
			t.Fatalf("unenriched key finding reported: %+v", f)
		}
	}
	if len(a.Findings) == 0 {
		t.Fatal("the seq scan finding itself should remain")
	}
}
