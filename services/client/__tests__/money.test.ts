import { readFileSync } from "node:fs";
import path from "node:path";
import { expect, it } from "vitest";
import { centsToPrice, formatCents, formatPrice, toCents } from "@/lib/money";

it.each([
  ["24.755", 2476, "$24.76"],
  ["1.005", 101, "$1.01"],
  ["10.075", 1008, "$10.08"],
  ["24.7549", 2475, "$24.75"],
  ["24.995", 2500, "$25.00"],
  ["50.004", 5000, "$50.00"],
  ["50.005", 5001, "$50.01"],
  ["0.0049", 0, "$0.00"],
  ["0.005", 1, "$0.01"],
  ["0", 0, "$0.00"],
  ["20", 2000, "$20.00"],
  ["20.5", 2050, "$20.50"],
  ["007.10", 710, "$7.10"],
  ["1234.50", 123450, "$1234.50"],
  ["9999999999.99", 999999999999, "$9999999999.99"],
])("rounds %s as an order does", (price, cents, text) => {
  expect(toCents(price)).toBe(cents);
  expect(formatPrice(price)).toBe(text);
  expect(toCents(centsToPrice(cents))).toBe(cents);
});

it.each(["-5.00", "-0.001", "", " ", "abc", "NaN", "Infinity", "1e3", "1,000.00", "1.", ".5", "$5", " 5", "1.23456",
  "9999999999.995", "12345678901234567890", null, undefined, 5, {}])("has no text for %j", (price) => {
  expect(toCents(price)).toBeNull();
  expect(formatPrice(price)).toBeNull();
});

it("has no text for an amount that is not known", () => expect(formatCents(null)).toBeNull());

// ticket-service reads the same table for price order, price filters and its API.
const shared = JSON.parse(readFileSync(
  path.resolve(__dirname, "../../ticket-service/internal/repository/testdata/prices.json"), "utf8",
)) as Array<[string, number | null]>;
it.each(shared)("reads %j as ticket-service does", (price, cents) => {
  expect(toCents(price)).toBe(cents);
});
