import { createHash } from "node:crypto";

type Params = Record<string, string | string[] | undefined>;

// A checksum for copied or edited links, not an authorization check. View is
// deliberately absent: switching layouts does not change the result set.
export function catalogLinkCursor(cursor: string, params: Params): string {
  const values = ["q", "category", "availability", "maxPrice", "price", "date", "sort"].map(key => {
    const value = params[key];
    return (Array.isArray(value) ? value[0] : value) || "";
  });
  const checksum = createHash("sha256").update(JSON.stringify([cursor, ...values])).digest("base64url").slice(0, 16);
  return `${cursor}~${checksum}`;
}

export function catalogCursor(link: string, params: Params): string | null {
  const cursor = link.slice(0, link.lastIndexOf("~"));
  return cursor && catalogLinkCursor(cursor, params) === link ? cursor : null;
}
