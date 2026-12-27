"use server";
// app/actions/attendance.ts — Server Actions for QR scan mutations.
// Called from scanner-client.tsx ("use client") — runs server-side so
// cookies() / authHeaders() are available in the request context.

import type { ScannerRequest, ScannerResponse, ScannerResultClass } from "@/lib/types";
import { executeMutation, executeQuery } from "@/lib/graphql/execute";
import {
  CheckInByUserIdDocument,
  CheckInScanDocument,
  UserLookupDocument,
  StandingZoneDocument,
} from "@/lib/graphql/generated";

const SCAN_OUTCOMES: Record<string, ScannerResultClass> = {
  VALID: "valid",
  ALREADY_USED: "already_used",
  REVOKED: "revoked",
  INVALID_SIGNATURE: "invalid_signature",
  WRONG_EVENT: "wrong_event",
  NOT_FOUND: "not_found",
  POLICY_BLOCK: "policy_block",
  FORBIDDEN: "forbidden",
  PASS_MOVED: "pass_moved",
};

// No account has this id. An unknown email is checked in under it, so that the
// service still decides first whether this caller may be told anything.
const NO_BUYER_ID = "00000000-0000-0000-0000-000000000000";

// Both check-in mutations answer refusals as outcomes, because the router
// redacts subgraph error messages and Next.js masks Server Action errors.
// Anything that is not a known outcome is thrown, so the scanner can never read
// it as an admission.
async function toResponse(
  answer: { outcome: string; credentialId?: string | null; seatId?: string | null },
  eventId: string
): Promise<ScannerResponse> {
  const result = SCAN_OUTCOMES[answer.outcome];
  if (!result) {
    throw new Error("Unrecognised check-in outcome.");
  }

  const zone = answer.seatId && (result === "valid" || result === "already_used")
    ? await executeQuery(StandingZoneDocument, { ticketId: eventId, seatId: answer.seatId }, { timeoutMs: 1500 })
        .then(data => data.standingZone).catch(() => null)
    : null;
  return {
    result,
    ...(zone ? { zone } : {}),
    eventId,
    ...(answer.credentialId ? { credentialId: answer.credentialId } : {}),
    ...(result === "valid" || result === "already_used" ? { status: "USED" as const } : {}),
  };
}

// The attendance service checks the event and consumes the credential in one call.
export async function scanCheckIn(
  input: ScannerRequest
): Promise<ScannerResponse> {
  const { checkInScan } = await executeMutation(CheckInScanDocument, {
    input: { token: input.token, eventId: input.eventId, deviceId: input.deviceId },
  });
  return toResponse(checkInScan, input.eventId);
}

export async function scanCheckInByEmail(input: {
  eventId: string;
  email: string;
  deviceId: string;
}): Promise<ScannerResponse> {
  const lookupData = await executeQuery(UserLookupDocument, { email: input.email });
  const buyerUserId = lookupData.userLookup?.id ?? NO_BUYER_ID;

  const { checkInByUserId } = await executeMutation(CheckInByUserIdDocument, {
    input: { eventId: input.eventId, userId: buyerUserId },
  });
  return toResponse(checkInByUserId, input.eventId);
}
