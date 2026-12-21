import { describe, expect, it } from "vitest";
import type { RankedCandidate } from "@/api/schema.gen";
import { bestRankedRewrite, indexProjectedWithRewrite } from "./ranked-candidates";

const rewrite = (rank: number | undefined, sql = "SELECT 1"): RankedCandidate => ({ kind: "sql_rewrite", rankable: true, rationale: "r", rank, sql });
const index = (rank: number | undefined, sql?: string): RankedCandidate => ({ kind: "index_ddl", rankable: true, rationale: "i", rank, sql, ddl: "CREATE INDEX x ON t (a);" });

describe("bestRankedRewrite", () => {
  it("skips a top-ranked index that carries its enabling rewrite", () => {
    const items = [index(1, "SELECT rewritten"), rewrite(2, "SELECT rewritten")];
    expect(bestRankedRewrite(items)).toBe(items[1]);
  });
  it("ignores unranked rewrites", () => {
    expect(bestRankedRewrite([rewrite(undefined)])).toBeUndefined();
  });
  it("picks the lowest rank", () => {
    const items = [rewrite(3, "c"), rewrite(2, "b")];
    expect(bestRankedRewrite(items)?.sql).toBe("b");
  });
});

describe("indexProjectedWithRewrite", () => {
  it("is true only for an index carrying SQL", () => {
    expect(indexProjectedWithRewrite(index(1, "SELECT rewritten"))).toBe(true);
    expect(indexProjectedWithRewrite(index(1))).toBe(false);
    expect(indexProjectedWithRewrite(rewrite(1))).toBe(false);
  });
});
