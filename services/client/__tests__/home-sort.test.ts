import { catalogSort } from "@/app/page";
import { describe, test, expect } from "vitest";

describe("catalogSort", () => {
  test("preserve relevance when q present and no explicit sort", () => {
    expect(catalogSort("swift", undefined)).toBeUndefined();
  });

  test("honor explicit sort even with q (rule B)", () => {
    expect(catalogSort("swift", "date")).toBe("DATE");
    expect(catalogSort("swift", "price")).toBe("PRICE");
  });

  test("browse (no q) defaults to date order", () => {
    expect(catalogSort("", undefined)).toBe("DATE");
  });
});
