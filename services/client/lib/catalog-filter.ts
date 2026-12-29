import type { TicketFilter } from "@/lib/graphql/generated";
import type { Ticket } from "@/lib/types";

export interface BrowseChecks {
  bands?: Array<[number, number | null]>;
  date?: string | null;
}

export function matchesDate(ticket: Ticket, date: string | null | undefined, now: Date): boolean {
  if (!date) return true;
  if (!ticket.event?.startsAt) return false;
  const startsAt = new Date(ticket.event.startsAt);
  if (Number.isNaN(startsAt.getTime())) return false;
  if (date === "tonight") return startsAt.toDateString() === now.toDateString();
  if (date === "weekend") return startsAt.getDay() === 0 || startsAt.getDay() === 6;
  if (date === "week") {
    const days = Math.ceil((startsAt.getTime() - now.getTime()) / 864e5);
    return days > 0 && days <= 7;
  }
  if (date === "month") return startsAt.getMonth() === now.getMonth() && startsAt.getFullYear() === now.getFullYear();
  return true;
}

export function cursorKind(cursor: string, sort?: TicketFilter["sort"]) {
  if (sort) {
    const pattern = sort === "DATE"
      ? /^d1:([mo]):(?:-|-?\d+):[^:]+$/
      : /^p1:([mo]):\d{1,15}(?:\.\d{1,4})?:[^:]+$/;
    const match = pattern.exec(cursor);
    return match ? (match[1] === "o" ? "indexed" : "mongo") : null;
  }
  if (/^\d+:[^:]+$/.test(cursor) && Number.isSafeInteger(Number(cursor.split(":")[0]))) return "mongo";
  if (/^os:\d+(?:\.\d+)?:[^:]+$/.test(cursor) && Number.isFinite(Number(cursor.split(":")[1]))) return "ranked";
  return null;
}
