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
