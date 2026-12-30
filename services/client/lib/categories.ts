import type { TicketCategory } from "@/lib/graphql/generated";

/** How the home page writes each category in its address. */
export const CATEGORY_SLUGS: Record<TicketCategory, string> = {
  CONCERT: "concert", SPORTS: "sport", COMEDY: "comedy", THEATRE: "theatre", FESTIVAL: "festival", OTHER: "other",
};

// Links written earlier use either spelling.
const SPELLINGS: Record<string, TicketCategory> = {
  concert: "CONCERT", concerts: "CONCERT", sport: "SPORTS", sports: "SPORTS", comedy: "COMEDY",
  theatre: "THEATRE", theater: "THEATRE", festival: "FESTIVAL", festivals: "FESTIVAL", other: "OTHER",
};

/** Reads the comma-separated `category` value of the home page. */
export function parseCategories(raw: string | null | undefined) {
  const categories = new Set<TicketCategory>();
  const unknown: string[] = [];
  for (const part of (raw ?? "").split(",")) {
    const word = part.trim();
    if (!word) continue;
    const key = word.toLowerCase();
    if (Object.hasOwn(SPELLINGS, key)) categories.add(SPELLINGS[key]);
    else unknown.push(word);
  }
  return { categories: [...categories], unknown };
}
