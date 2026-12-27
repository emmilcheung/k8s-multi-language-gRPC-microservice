"use server";
import { z } from "zod";
import { ApiError, serverApi } from "@/lib/api";
import type { SeatResult, ZoneSeat } from "@/lib/zone-seats";

const id = z.string().regex(/^[\w-]+$/);
const change = z.union([
  z.strictObject({ closed: z.boolean(), all: z.literal(true) }),
  z.strictObject({ closed: z.boolean(), seatIds: z.array(id).min(1) }),
]);
function path(planId: string, sectionId: string) {
  return (
    "/api/seating-plans/" +
    id.parse(planId) +
    "/sections/" +
    id.parse(sectionId) +
    "/seats"
  );
}
function failure(error: unknown) {
  if (error instanceof ApiError) {
    if (error.status === 401 || error.status === 403)
      return "Sign in with the organizer account and try again.";
    if (error.status === 404)
      return "This zone no longer exists. Reload the plan.";
    if (
      [400, 409, 422].includes(error.status) &&
      typeof error.body?.error === "string"
    )
      return error.body.error;
    if (error.status === 409)
      return "Seat availability changed. Refresh seats and try again.";
    if (error.status === 400 || error.status === 422)
      return "Check the selected seats and try again.";
  }
  return "Could not confirm seat availability. Refresh seats before retrying.";
}
export async function getZoneSeats(planId: string, sectionId: string) {
  try {
    return { seats: await serverApi<ZoneSeat[]>(path(planId, sectionId)) };
  } catch (error) {
    return { error: failure(error) };
  }
}
export async function changeZoneSeats(
  planId: string,
  sectionId: string,
  input: z.infer<typeof change>,
) {
  try {
    return await serverApi<{ changed: number; skipped: SeatResult[] }>(
      path(planId, sectionId),
      {
        method: "PATCH",
        body: JSON.stringify(change.parse(input)),
      },
    );
  } catch (error) {
    return { error: failure(error) };
  }
}
