import { executeQuery } from "@/lib/graphql/execute";
import { TicketSeatNamesDocument } from "@/lib/graphql/generated";
import { seatName } from "@/lib/seat-label";
import type { Order } from "@/lib/types";

type SeatName = { label: string; section?: string };

// Keep the purchased label even if the live plan is unavailable. The section
// disambiguates identical labels in different blocks. Only a pass without its
// order (e.g. a transfer) needs the plan's seat labels as well.
export async function loadSeatNames(ticketId: string, seats: Order["seats"], cookie: string) {
  const names = new Map<string, SeatName>();
  let data;
  try {
    data = await executeQuery(TicketSeatNamesDocument, {
      id: ticketId, includeSeats: !seats?.length,
    }, { cookie, timeoutMs: 2500 });
  } catch {
    // A venue lookup must not prevent payment or displaying a valid pass.
  }

  const sections = new Map<string, string>();
  for (const section of data?.ticket?.seatingPlan?.sections ?? []) {
    sections.set(section.id.toLowerCase(), section.name);
    for (const seat of section.seats ?? []) {
      names.set(seat.id.toLowerCase(), { label: seat.label, section: section.name });
    }
  }
  for (const seat of seats ?? []) {
    names.set(seat.seatId.toLowerCase(), {
      label: seat.seatLabel,
      section: sections.get(seat.sectionId.toLowerCase()),
    });
  }
  return (id?: string | null) => {
    const seat = id ? names.get(id.toLowerCase()) : undefined;
    return seat && { ...seat, name: seatName(seat.label, seat.section) };
  };
}
