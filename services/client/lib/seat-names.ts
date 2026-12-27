import { executeQuery } from "@/lib/graphql/execute";
import { TicketSeatNamesDocument } from "@/lib/graphql/generated";
import type { HeldPass } from "@/lib/admission-passes";
import { compareSeatLabels, seatName, standingPlace } from "@/lib/seat-label";
import type { Order } from "@/lib/types";

type SeatName = { sectionId: string; label: string; section?: string };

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
      names.set(seat.id.toLowerCase(), { sectionId: section.id.toLowerCase(), label: seat.label, section: section.name });
    }
  }
  for (const seat of seats ?? []) {
    names.set(seat.seatId.toLowerCase(), {
      sectionId: seat.sectionId.toLowerCase(),
      label: seat.seatLabel,
      section: sections.get(seat.sectionId.toLowerCase()),
    });
  }
  return (id?: string | null) => {
    const seat = id ? names.get(id.toLowerCase()) : undefined;
    return seat && { ...seat, standing: standingPlace(seat.label), name: seatName(seat.label, seat.section) };
  };
}

// Match checkout's section grouping. Keep GA and unresolved passes in their
// original slots, and leave issuance order intact for default selection.
export function passesBySeat(passes: HeldPass[], nameFor: Awaited<ReturnType<typeof loadSeatNames>> | null) {
  if (!nameFor) return passes;
  const entries = passes.map(pass => ({ pass, seat: nameFor(pass.seatId) }));
  const seated = entries.flatMap(({ pass, seat }) => seat?.label.trim() && !seat.standing ? [{ pass, seat }] : []);
  seated.sort((a, b) =>
    a.seat.sectionId.localeCompare(b.seat.sectionId) || compareSeatLabels(a.seat.label, b.seat.label)
  );
  let index = 0;
  return entries.map(({ pass, seat }) => seat?.label.trim() && !seat.standing ? seated[index++].pass : pass);
}
