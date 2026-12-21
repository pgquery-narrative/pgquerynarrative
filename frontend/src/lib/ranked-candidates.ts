import type { RankedCandidate } from "@/api/schema.gen";

// The rewrite to pre-fill for a measured comparison, and whose own projected
// cost the summary may quote: the best-ranked sql_rewrite. An index_ddl can
// carry the rewrite it depends on, but its cost includes the index, which a
// comparison of the rewrite alone does not build — so it never stands in here.
export function bestRankedRewrite(items: RankedCandidate[]): RankedCandidate | undefined {
  return items
    .filter((c) => c.kind === "sql_rewrite" && !!c.sql && c.rank != null && c.rank >= 1)
    .sort((a, b) => (a.rank ?? 0) - (b.rank ?? 0))[0];
}

// An index_ddl that carries SQL was projected together with that rewrite (it may
// or may not depend on it; the rationale says which): its
// cost assumes both are applied.
export function indexProjectedWithRewrite(c: RankedCandidate): boolean {
  return c.kind === "index_ddl" && !!c.sql;
}
