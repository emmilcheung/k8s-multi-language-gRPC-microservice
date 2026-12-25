"use server";
// app/actions/attendance.ts — Server Actions for QR scan mutations.
// Called from scanner-client.tsx ("use client") — runs server-side so
// cookies() / authHeaders() are available in the request context.

import type { ScannerRequest, ScannerResponse, ScannerResultClass } from "@/lib/types";
import { executeMutation, executeQuery } from "@/lib/graphql/execute";
import { ApiError } from "@/lib/api-error";
import {
  CheckInScanDocument,
  RecordCheckinByUserIdDocument,
  UserLookupDocument,
} from "@/lib/graphql/generated";

const SCAN_OUTCOMES: Record<string, ScannerResultClass> = {
  VALID: "valid",
  ALREADY_USED: "already_used",
  REVOKED: "revoked",
  INVALID_SIGNATURE: "invalid_signature",
  WRONG_EVENT: "wrong_event",
  NOT_FOUND: "not_found",
  POLICY_BLOCK: "policy_block",
};

// The attendance service checks the event and consumes the credential in one
// call. Anything it does not answer with a known outcome is thrown, so the
// scanner can never read it as an admission.
export async function scanCheckIn(
  input: ScannerRequest
): Promise<ScannerResponse> {
  const { checkInScan } = await executeMutation(CheckInScanDocument, {
    input: { token: input.token, eventId: input.eventId, deviceId: input.deviceId },
  });

  const result = SCAN_OUTCOMES[checkInScan.outcome];
  if (!result) {
    throw new Error("Unrecognised check-in outcome.");
  }

  return {
    result,
    eventId: input.eventId,
    ...(checkInScan.credentialId ? { credentialId: checkInScan.credentialId } : {}),
    ...(result === "valid" || result === "already_used" ? { status: "USED" as const } : {}),
  };
}

// A refusal the service states in words. Server Action errors are masked in
// production builds, so these are returned as results for staff to read.
function emailRefusal(error: unknown): ScannerResultClass | null {
  if (!(error instanceof ApiError)) return null;
  if (error.message === "forbidden: manual override disabled by organizer policy") {
    return "policy_block";
  }
  const match = /^check-in failed: (already_used|not_found|revoked)$/.exec(error.message);
  return match ? (match[1] as ScannerResultClass) : null;
}

export async function scanCheckInByEmail(input: {
  eventId: string;
  email: string;
  deviceId: string;
}): Promise<ScannerResponse> {
  const lookupData = await executeQuery(UserLookupDocument, { email: input.email });
  const buyerUserId = lookupData.userLookup?.id;
  if (!buyerUserId) {
    throw new Error("Buyer account not found for the provided email.");
  }

  try {
    const { recordCheckinByUserId: checkin } = await executeMutation(
      RecordCheckinByUserIdDocument,
      { input: { eventId: input.eventId, userId: buyerUserId } }
    );

    return {
      result: "valid",
      eventId: checkin.eventId,
      status: "USED",
    };
  } catch (error) {
    const refusal = emailRefusal(error);
    if (!refusal) throw error;
    return { result: refusal, eventId: input.eventId };
  }
}
