"use client";

import { useRouter, useSearchParams } from "next/navigation";
import { useState } from "react";
import { cn } from "@/lib/utils";
import { CATEGORY_SLUGS, parseCategories } from "@/lib/categories";
import type { TicketCategory } from "@/lib/graphql/generated";

const DATE_OPTIONS = [
  { label: "Tonight", value: "tonight" },
  { label: "This weekend", value: "weekend" },
  { label: "Next 7 days", value: "week" },
  { label: "This month", value: "month" },
];

const PRICE_OPTIONS = [
  { label: "Under $25", value: "0-25" },
  { label: "$25 – $50", value: "25-50" },
  { label: "$50 – $100", value: "50-100" },
  { label: "$100+", value: "100+" },
];

const CATEGORY_OPTIONS: { label: string; value: TicketCategory }[] = [
  { label: "Concerts", value: "CONCERT" },
  { label: "Sports", value: "SPORTS" },
  { label: "Comedy", value: "COMEDY" },
  { label: "Theatre", value: "THEATRE" },
  { label: "Festivals", value: "FESTIVAL" },
];

const AVAILABILITY_OPTIONS = [
  { label: "On sale", value: "on-sale" },
  { label: "Hide sold out", value: "hide-sold-out" },
  { label: "Resale only", value: "resale-only" },
];

/** Everything that narrows or orders the list. Reset clears all of it. */
const FILTER_KEYS = ["q", "price", "maxPrice", "date", "availability", "category", "sort"];

export default function BrowseFiltersClient() {
  const router = useRouter();
  const current = useSearchParams().toString();

  // The address changes only once the new page has loaded. Until then the next
  // click builds on what was last asked for.
  const [asked, setAsked] = useState({ from: current, query: current });
  if (asked.from !== current) setAsked({ from: current, query: current });
  const params = new URLSearchParams(asked.from === current ? asked.query : current);

  const dateSelected = params.get("date") || "";
  const priceSelected = params.get("price")?.split(",") || [];
  const categorySelected = parseCategories(params.get("category")).categories;
  const availabilitySelected = params.get("availability") || "";

  const go = (query: string) => {
    setAsked({ from: current, query });
    router.push(`${window.location.pathname}${query ? `?${query}` : ""}`);
  };

  /** Changes one filter, keeps the others and starts from the first page. */
  const change = (key: string, value: string) => {
    const next = new URLSearchParams(params);
    next.delete("after");
    if (value) next.set(key, value);
    else next.delete(key);
    // A price range and the "Under $50" chip are the same filter.
    if (key === "price") next.delete("maxPrice");
    go(next.toString());
  };

  const toggled = <T,>(list: T[], value: T) =>
    list.includes(value) ? list.filter((item) => item !== value) : [...list, value];

  const handleDateChange = (value: string) => change("date", value);
  const handlePriceChange = (value: string) => change("price", toggled(priceSelected, value).join(","));
  const handleCategoryChange = (value: TicketCategory) =>
    change("category", toggled(categorySelected, value).map((c) => CATEGORY_SLUGS[c]).join(","));
  const handleAvailabilityChange = (value: string) => change("availability", value);
  const handleReset = () => go("");

  return (
    <div className="flex flex-col gap-8">
      {/* Filters header */}
      <div className="flex items-center justify-between">
        <h3 className="text-sm font-semibold text-ink">Filters</h3>
        {FILTER_KEYS.some((key) => params.get(key)) && (
          <button
            onClick={handleReset}
            className="text-xs text-accent font-medium hover:text-accent/80 transition-colors"
          >
            Reset
          </button>
        )}
      </div>

      {/* Date filter */}
      <div className="flex flex-col gap-3">
        <div className="flex items-center justify-between">
          <label className="text-xs font-semibold uppercase text-mute tracking-wider">Date</label>
          <span className="text-[10px] font-mono text-fade">1 of {DATE_OPTIONS.length}</span>
        </div>
        <div className="flex flex-col gap-2">
          {DATE_OPTIONS.map((opt) => (
            <button
              key={opt.value}
              onClick={() => handleDateChange(opt.value === dateSelected ? "" : opt.value)}
              className={cn(
                "text-left text-xs px-2 py-1.5 rounded-sm transition-colors",
                dateSelected === opt.value
                  ? "bg-subtle border border-line"
                  : "border border-transparent hover:bg-subtle"
              )}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      {/* Price filter */}
      <div className="flex flex-col gap-3">
        <div className="flex items-center justify-between">
          <label className="text-xs font-semibold uppercase text-mute tracking-wider">Price</label>
          <span className="text-[10px] font-mono text-fade">any</span>
        </div>
        <div className="flex flex-col gap-2">
          {PRICE_OPTIONS.map((opt) => (
            <button
              key={opt.value}
              onClick={() => handlePriceChange(opt.value)}
              className={cn(
                "text-left text-xs px-2 py-1.5 rounded-sm transition-colors",
                priceSelected.includes(opt.value)
                  ? "bg-subtle border border-line"
                  : "border border-transparent hover:bg-subtle"
              )}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      {/* Category filter */}
      <div className="flex flex-col gap-3">
        <div className="flex items-center justify-between">
          <label className="text-xs font-semibold uppercase text-mute tracking-wider">Category</label>
          <span className="text-[10px] font-mono text-fade">any</span>
        </div>
        <div className="flex flex-col gap-2">
          {CATEGORY_OPTIONS.map((opt) => (
            <button
              key={opt.value}
              onClick={() => handleCategoryChange(opt.value)}
              className={cn(
                "text-left text-xs px-2 py-1.5 rounded-sm transition-colors",
                categorySelected.includes(opt.value)
                  ? "bg-subtle border border-line"
                  : "border border-transparent hover:bg-subtle"
              )}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      {/* Availability filter */}
      <div className="flex flex-col gap-3">
        <div className="flex items-center justify-between">
          <label className="text-xs font-semibold uppercase text-mute tracking-wider">Availability</label>
          <span className="text-[10px] font-mono text-fade">1 of {AVAILABILITY_OPTIONS.length}</span>
        </div>
        <div className="flex flex-col gap-2">
          {AVAILABILITY_OPTIONS.map((opt) => (
            <button
              key={opt.value}
              onClick={() => handleAvailabilityChange(opt.value === availabilitySelected ? "" : opt.value)}
              className={cn(
                "text-left text-xs px-2 py-1.5 rounded-sm transition-colors",
                availabilitySelected === opt.value
                  ? "bg-subtle border border-line"
                  : "border border-transparent hover:bg-subtle"
              )}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>
    </div>
  );
}
