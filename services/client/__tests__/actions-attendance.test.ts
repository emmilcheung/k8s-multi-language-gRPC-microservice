import { beforeEach, describe, expect, it, vi } from "vitest";

const executeMutationMock = vi.fn();
const executeQueryMock = vi.fn();

vi.mock("@/lib/graphql/execute", () => ({
  executeMutation: (...args: unknown[]) => executeMutationMock(...args),
  executeQuery: (...args: unknown[]) => executeQueryMock(...args),
}));

import { scanCheckIn, scanCheckInByEmail } from "@/app/actions/attendance";
import { ApiError } from "@/lib/api-error";

describe("scanCheckIn", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  const request = { token: "qr-token", eventId: "event-1", deviceId: "device-1" };

  it("sends the station's event with the token in one check-in call", async () => {
    executeMutationMock.mockResolvedValueOnce({
      checkInScan: { outcome: "VALID", credentialId: "cred-1" },
    });

    const result = await scanCheckIn(request);

    expect(result).toEqual({
      result: "valid",
      status: "USED",
      credentialId: "cred-1",
      eventId: "event-1",
    });
    expect(executeMutationMock).toHaveBeenCalledTimes(1);
    expect(executeMutationMock.mock.calls[0]?.[1]).toEqual({ input: request });
  });

  it.each([
    ["ALREADY_USED", "already_used"],
    ["REVOKED", "revoked"],
    ["INVALID_SIGNATURE", "invalid_signature"],
    ["WRONG_EVENT", "wrong_event"],
    ["NOT_FOUND", "not_found"],
    ["POLICY_BLOCK", "policy_block"],
  ])("reports %s as %s", async (outcome, expected) => {
    executeMutationMock.mockResolvedValueOnce({ checkInScan: { outcome, credentialId: null } });

    await expect(scanCheckIn(request)).resolves.toMatchObject({ result: expected });
  });

  it("throws on an outcome it does not know", async () => {
    executeMutationMock.mockResolvedValueOnce({ checkInScan: { outcome: "LATER" } });

    await expect(scanCheckIn(request)).rejects.toThrow("Unrecognised check-in outcome.");
  });

  it("throws when the check-in call rejects", async () => {
    executeMutationMock.mockRejectedValueOnce(new Error("GraphQL auth error"));

    await expect(scanCheckIn(request)).rejects.toThrow("GraphQL auth error");
  });
});

describe("scanCheckInByEmail", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("returns valid result when user lookup succeeds and recordCheckinByUserId succeeds", async () => {
    executeQueryMock.mockResolvedValueOnce({
      userLookup: { id: "user-1", email: "buyer@example.com", displayName: null },
    });
    executeMutationMock.mockResolvedValueOnce({
      recordCheckinByUserId: {
        id: "checkin-2",
        eventId: "event-1",
        ticketId: "ticket-1",
        orderId: "order-1",
        checkedInAt: "2026-05-22T10:00:00Z",
        source: "USER_ID_LOOKUP",
      },
    });

    const result = await scanCheckInByEmail({
      eventId: "event-1",
      email: "buyer@example.com",
      deviceId: "device-1",
    });

    expect(result).toEqual({ result: "valid", status: "USED", eventId: "event-1" });
    expect(executeQueryMock.mock.calls[0]?.[1]).toEqual({ email: "buyer@example.com" });
    expect(executeMutationMock.mock.calls[0]?.[1]).toEqual({
      input: { eventId: "event-1", userId: "user-1" },
    });
  });

  it("throws when user lookup returns no result", async () => {
    executeQueryMock.mockResolvedValueOnce({ userLookup: null });

    await expect(
      scanCheckInByEmail({ eventId: "event-1", email: "nobody@example.com", deviceId: "d-1" })
    ).rejects.toThrow("Buyer account not found for the provided email.");
  });

  it("throws when executeQuery (userLookup) rejects", async () => {
    executeQueryMock.mockRejectedValueOnce(new Error("Auth service unavailable"));

    await expect(
      scanCheckInByEmail({ eventId: "event-1", email: "buyer@example.com", deviceId: "d-1" })
    ).rejects.toThrow("Auth service unavailable");
  });

  it("throws when executeMutation (recordCheckinByUserId) rejects", async () => {
    executeQueryMock.mockResolvedValueOnce({
      userLookup: { id: "user-1", email: "buyer@example.com", displayName: null },
    });
    executeMutationMock.mockRejectedValueOnce(new Error("Service unavailable"));

    await expect(
      scanCheckInByEmail({ eventId: "event-1", email: "buyer@example.com", deviceId: "d-1" })
    ).rejects.toThrow("Service unavailable");
  });

  it.each([
    ["check-in failed: already_used", "already_used"],
    ["check-in failed: not_found", "not_found"],
    ["forbidden: manual override disabled by organizer policy", "policy_block"],
  ])("returns the refusal '%s' as a result", async (message, expected) => {
    executeQueryMock.mockResolvedValueOnce({ userLookup: { id: "user-1" } });
    executeMutationMock.mockRejectedValueOnce(new ApiError(400, message));

    await expect(
      scanCheckInByEmail({ eventId: "event-1", email: "buyer@example.com", deviceId: "d-1" })
    ).resolves.toEqual({ result: expected, eventId: "event-1" });
  });
});
