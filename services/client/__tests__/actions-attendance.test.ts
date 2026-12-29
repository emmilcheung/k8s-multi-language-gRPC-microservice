import { beforeEach, describe, expect, it, vi } from "vitest";

const executeMutationMock = vi.fn();
const executeQueryMock = vi.fn();

vi.mock("@/lib/graphql/execute", () => ({
  executeMutation: (...args: unknown[]) => executeMutationMock(...args),
  executeQuery: (...args: unknown[]) => executeQueryMock(...args),
}));

import { scanCheckIn, scanCheckInByEmail } from "@/app/actions/attendance";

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
    ["PASS_MOVED", "pass_moved"],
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

  const request = { eventId: "event-1", email: "buyer@example.com", deviceId: "device-1" };

  function lookupFindsBuyer() {
    executeQueryMock.mockResolvedValueOnce({ userLookup: { id: "user-1" } });
  }

  it("checks the buyer in at the station's event", async () => {
    lookupFindsBuyer();
    executeMutationMock.mockResolvedValueOnce({
      checkInByUserId: { outcome: "VALID", credentialId: "cred-2" },
    });

    await expect(scanCheckInByEmail(request)).resolves.toEqual({
      result: "valid",
      status: "USED",
      credentialId: "cred-2",
      eventId: "event-1",
    });
    expect(executeQueryMock.mock.calls[0]?.[1]).toEqual({ email: "buyer@example.com" });
    expect(executeMutationMock.mock.calls[0]?.[1]).toEqual({
      input: { eventId: "event-1", userId: "user-1" },
    });
  });

  it.each([
    ["ALREADY_USED", "already_used"],
    ["NOT_FOUND", "not_found"],
    ["REVOKED", "revoked"],
    ["POLICY_BLOCK", "policy_block"],
    ["FORBIDDEN", "forbidden"],
  ])("reports the refusal %s as %s, not as an error", async (outcome, expected) => {
    lookupFindsBuyer();
    executeMutationMock.mockResolvedValueOnce({ checkInByUserId: { outcome, credentialId: null } });

    await expect(scanCheckInByEmail(request)).resolves.toMatchObject({ result: expected });
  });

  // The service decides first whether this caller may be told anything, so an
  // unknown email answers like a known one.
  it.each(["NOT_FOUND", "FORBIDDEN"])(
    "answers an unknown email with what the service says (%s)",
    async (outcome) => {
      executeQueryMock.mockResolvedValueOnce({ userLookup: null });
      executeMutationMock.mockResolvedValueOnce({
        checkInByUserId: { outcome, credentialId: null },
      });

      await expect(scanCheckInByEmail(request)).resolves.toEqual({
        result: outcome.toLowerCase(),
        eventId: "event-1",
      });
      expect(executeMutationMock.mock.calls[0]?.[1]).toEqual({
        input: { eventId: "event-1", userId: "00000000-0000-0000-0000-000000000000" },
      });
    }
  );

  it("throws when the user lookup fails", async () => {
    executeQueryMock.mockRejectedValueOnce(new Error("Auth service unavailable"));

    await expect(scanCheckInByEmail(request)).rejects.toThrow("Auth service unavailable");
  });

  it("throws when the check-in call fails", async () => {
    lookupFindsBuyer();
    executeMutationMock.mockRejectedValueOnce(new Error("Subgraph errors redacted"));

    await expect(scanCheckInByEmail(request)).rejects.toThrow("Subgraph errors redacted");
  });
});

it("adds the standing zone without changing admission if the name lookup fails", async () => {
  const request = { token: "qr", eventId: "event", deviceId: "device" };
  const checked = { checkInScan: { outcome: "VALID", credentialId: "pass", seatId: "place" } };
  executeMutationMock.mockResolvedValueOnce(checked).mockResolvedValueOnce(checked);
  executeQueryMock.mockResolvedValueOnce({ standingZone: "Floor" }).mockRejectedValueOnce(new Error());
  await expect(scanCheckIn(request)).resolves.toMatchObject({ result: "valid", zone: "Floor" });
  expect(executeQueryMock).toHaveBeenLastCalledWith(expect.anything(), { ticketId: "event", seatId: "place" }, expect.anything());
  await expect(scanCheckIn(request)).resolves.toEqual({ result: "valid", eventId: "event", credentialId: "pass", status: "USED" });
});
