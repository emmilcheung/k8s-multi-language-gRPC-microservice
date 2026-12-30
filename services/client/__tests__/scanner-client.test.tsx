import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, render, screen, cleanup, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { ScannerClient } from "@/components/scanner-client";

const scanCheckInMock = vi.fn();
const scanCheckInByEmailMock = vi.fn();

vi.mock("@/app/actions/attendance", async () => {
  const actual = await vi.importActual<typeof import("@/app/actions/attendance")>("@/app/actions/attendance");
  return {
    ...actual,
    scanCheckIn: (...args: unknown[]) => scanCheckInMock(...args),
    scanCheckInByEmail: (...args: unknown[]) => scanCheckInByEmailMock(...args),
  };
});

describe("ScannerClient", () => {
  beforeEach(() => {
    // Clear sessionStorage between tests so device IDs don't bleed over.
    sessionStorage.clear();
  });

  it("renders the kiosk chrome with event context and ready state before a scan", () => {
    render(
      <ScannerClient
        eventId="event-1"
        eventTitle="Phoenix"
        venueName="Greek Theatre"
      />
    );

    expect(screen.getAllByText(/phoenix · greek theatre/i).length).toBeGreaterThan(0);
    expect(screen.getAllByText(/^ready$/i).length).toBeGreaterThan(0);
    expect(screen.getAllByText(/hold a pass to the camera/i).length).toBeGreaterThan(0);
  });

  it("generates a stable per-session deviceId prefixed with the gate label", async () => {
    render(<ScannerClient eventId="event-1" eventTitle="Phoenix" venueName="Greek Theatre" />);

    // deviceId should be visible (even if small/de-emphasized)
    const idEl = screen.getByTestId("scanner-device-id");
    await waitFor(() => expect(idEl.textContent).toMatch(/^gate-GATE-[0-9a-f-]{36}$/));
    expect(idEl.textContent).toMatch(/^gate-GATE-[0-9a-f-]{36}$/);

    // Second render in the same sessionStorage scope reuses the same id
    cleanup();
    render(<ScannerClient eventId="event-1" eventTitle="Phoenix" venueName="Greek Theatre" />);
    const idEl2 = screen.getByTestId("scanner-device-id");
    await waitFor(() => expect(idEl2.textContent).toBe(idEl.textContent));
    expect(idEl2.textContent).toBe(idEl.textContent);
  });

  it("uses check-in only flow and shows checked-in copy on success", async () => {
    scanCheckInMock.mockResolvedValue({ result: "valid", status: "USED" });
    const user = userEvent.setup();
    render(<ScannerClient eventId="event-1" eventTitle="Phoenix" venueName="Greek Theatre" />);

    expect(screen.queryByRole("button", { name: /validate/i })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /start camera scan/i })).toBeInTheDocument();
    expect(screen.queryByLabelText(/qr token/i)).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /enter token manually/i }));
    await user.type(screen.getByLabelText(/qr token/i), "token");
    await user.click(screen.getByRole("button", { name: /check in attendee/i }));

    await waitFor(() => expect(scanCheckInMock).toHaveBeenCalledTimes(1));
    expect(scanCheckInMock).toHaveBeenCalledWith(
      expect.objectContaining({
        token: "token",
        eventId: "event-1",
        deviceId: expect.stringMatching(/^gate-GATE-[0-9a-f-]{36}$/),
      })
    );
    expect(screen.getAllByText(/admitted/i).length).toBeGreaterThan(0);
  });

  it("supports fallback check-in by buyer email", async () => {
    scanCheckInByEmailMock.mockResolvedValue({ result: "valid", status: "USED" });
    const user = userEvent.setup();
    render(<ScannerClient eventId="event-1" eventTitle="Phoenix" venueName="Greek Theatre" />);

    await user.type(screen.getByLabelText(/buyer email/i), "buyer@example.com");
    await user.click(screen.getByRole("button", { name: /check in by email/i }));

    await waitFor(() => expect(scanCheckInByEmailMock).toHaveBeenCalledTimes(1));
    expect(scanCheckInByEmailMock).toHaveBeenCalledWith(
      expect.objectContaining({
        eventId: "event-1",
        email: "buyer@example.com",
        deviceId: expect.stringMatching(/^gate-GATE-[0-9a-f-]{36}$/),
      })
    );
  });

  async function submitToken(user: ReturnType<typeof userEvent.setup>, value: string) {
    const input = screen.getByLabelText(/qr token/i);
    await user.clear(input);
    await user.type(input, value);
    await user.click(screen.getByRole("button", { name: /check in attendee|checking in/i }));
  }

  async function admitThenScanAgain() {
    scanCheckInMock.mockReset();
    scanCheckInMock.mockResolvedValueOnce({ result: "valid", status: "USED" });
    const user = userEvent.setup();
    render(<ScannerClient eventId="event-1" />);
    await user.click(screen.getByRole("button", { name: /enter token manually/i }));
    await submitToken(user, "first");
    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("ADMITTED"));
    return user;
  }

  it("distinguishes a revoked pass from an earlier admission", async () => {
    const user = await admitThenScanAgain();
    scanCheckInMock.mockResolvedValueOnce({ result: "revoked", status: "REVOKED" });

    await submitToken(user, "refunded");

    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("REVOKED"));
    expect(screen.getByRole("status")).not.toHaveTextContent("ALREADY USED");
  });

  it("clears the previous admission as soon as the next scan starts", async () => {
    const user = await admitThenScanAgain();
    scanCheckInMock.mockReturnValueOnce(new Promise(() => {}));

    await submitToken(user, "second");

    expect(screen.getByRole("status")).toHaveTextContent("CHECKING");
    expect(screen.queryByText("ADMITTED")).not.toBeInTheDocument();
    expect(screen.queryByText("USED")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /start camera scan/i })).toBeDisabled();
  });

  it("shows a failed request as not confirmed, never as admitted or ready", async () => {
    const user = await admitThenScanAgain();
    scanCheckInMock.mockRejectedValueOnce(new Error("fetch failed"));

    await submitToken(user, "second");

    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("NOT CONFIRMED"));
    expect(screen.getByRole("status")).toHaveTextContent(/do not admit/i);
    expect(screen.queryByText("ADMITTED")).not.toBeInTheDocument();
    expect(screen.queryByText("READY")).not.toBeInTheDocument();
  });

  it("tells staff the pass was just sent on, so nothing was used", async () => {
    const user = await admitThenScanAgain();
    scanCheckInMock.mockResolvedValueOnce({ result: "pass_moved" });

    await submitToken(user, "second");

    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("PASS SENT"));
    expect(screen.getByRole("status")).toHaveTextContent(/nothing was used/i);
    expect(screen.queryByText("ADMITTED")).not.toBeInTheDocument();
  });

  it("tells staff a ticket is for a different event", async () => {
    const user = await admitThenScanAgain();
    scanCheckInMock.mockResolvedValueOnce({ result: "wrong_event" });

    await submitToken(user, "second");

    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("WRONG EVENT"));
    expect(screen.getByRole("status")).toHaveTextContent(/different event.*not been used/i);
  });

  it("shows nothing of the previous event after the scanner is reused for another", async () => {
    scanCheckInMock.mockReset();
    scanCheckInMock.mockResolvedValueOnce({ result: "valid", status: "USED" });
    const user = userEvent.setup();
    const { rerender } = render(<ScannerClient eventId="event-1" />);
    await user.click(screen.getByRole("button", { name: /enter token manually/i }));
    await submitToken(user, "first");
    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("ADMITTED"));

    rerender(<ScannerClient eventId="event-2" />);

    expect(screen.getByRole("status")).toHaveTextContent("READY");
    expect(screen.queryByText("ADMITTED")).not.toBeInTheDocument();
    expect(screen.queryByText("USED")).not.toBeInTheDocument();
  });

  it("drops an answer for the previous event that arrives after the switch", async () => {
    scanCheckInMock.mockReset();
    let answer: (value: unknown) => void = () => {};
    scanCheckInMock.mockReturnValueOnce(new Promise((resolve) => (answer = resolve)));
    const user = userEvent.setup();
    const { rerender } = render(<ScannerClient eventId="event-1" />);
    await user.click(screen.getByRole("button", { name: /enter token manually/i }));
    await submitToken(user, "first");

    rerender(<ScannerClient eventId="event-2" />);
    await act(async () => answer({ result: "valid", status: "USED" }));

    expect(screen.getByRole("status")).toHaveTextContent("READY");
    expect(screen.queryByText("ADMITTED")).not.toBeInTheDocument();
  });

  it("tells staff they may not check people in at this event", async () => {
    scanCheckInByEmailMock.mockResolvedValueOnce({ result: "forbidden" });
    const user = userEvent.setup();
    render(<ScannerClient eventId="event-1" />);

    await user.type(screen.getByLabelText(/buyer email/i), "buyer@example.com");
    await user.click(screen.getByRole("button", { name: /check in by email/i }));

    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("NOT ALLOWED"));
    expect(screen.getByRole("status")).toHaveTextContent(/not allowed.*do not admit/i);
  });

  describe("camera", () => {
    const stopTrack = vi.fn();
    const stream = { getTracks: () => [{ stop: stopTrack }] };
    const getUserMedia = vi.fn();
    // Each camera frame's detect() call stays open until the test answers it.
    let frames: Array<(rawValue: string) => void> = [];

    beforeEach(() => {
      frames = [];
      stopTrack.mockReset();
      scanCheckInMock.mockReset();
      scanCheckInMock.mockResolvedValue({ result: "valid", status: "USED" });
      getUserMedia.mockReset().mockResolvedValue(stream);
      Object.defineProperty(navigator, "mediaDevices", {
        configurable: true,
        value: { getUserMedia },
      });
      vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue();
      vi.stubGlobal(
        "BarcodeDetector",
        class {
          detect() {
            return new Promise((resolve) => frames.push((rawValue) => resolve([{ rawValue }])));
          }
        },
      );
    });

    afterEach(() => {
      Reflect.deleteProperty(navigator, "mediaDevices");
      vi.unstubAllGlobals();
      vi.restoreAllMocks();
    });

    /** Starts the camera and waits until a detection is running on a frame. */
    async function startDetecting() {
      const user = userEvent.setup();
      const view = render(<ScannerClient eventId="event-1" />);
      await user.click(screen.getByRole("button", { name: /start camera scan/i }));
      await waitFor(() => expect(frames).toHaveLength(1));
      return { user, ...view };
    }

    const releaseFrame = () => act(async () => frames[0]!("held-frame-token"));

    it("checks in the ticket a frame shows", async () => {
      await startDetecting();

      await releaseFrame();

      expect(scanCheckInMock).toHaveBeenCalledWith(
        expect.objectContaining({ token: "held-frame-token" }),
      );
      expect(screen.getByRole("status")).toHaveTextContent("ADMITTED");
    });

    it("keeps a typed refusal when an earlier detection finishes later", async () => {
      const { user } = await startDetecting();
      scanCheckInMock.mockResolvedValueOnce({ result: "wrong_event" });
      await user.click(screen.getByRole("button", { name: /enter token manually/i }));
      await submitToken(user, "typed");
      await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("WRONG EVENT"));

      await releaseFrame();

      expect(screen.getByRole("status")).toHaveTextContent("WRONG EVENT");
      expect(scanCheckInMock).toHaveBeenCalledTimes(1);
    });

    it("ignores a detection that finishes after the camera was stopped", async () => {
      const { user } = await startDetecting();
      await user.click(screen.getByRole("button", { name: /stop camera scan/i }));

      await releaseFrame();

      expect(scanCheckInMock).not.toHaveBeenCalled();
      expect(screen.getByRole("status")).toHaveTextContent("READY");
    });

    it("ignores a detection that finishes after the scanner was closed", async () => {
      const { unmount } = await startDetecting();
      unmount();

      await releaseFrame();

      expect(scanCheckInMock).not.toHaveBeenCalled();
    });

    it("does not start scanning with a camera that opens after a typed check-in", async () => {
      let open: (value: unknown) => void = () => {};
      getUserMedia.mockReturnValueOnce(new Promise((resolve) => (open = resolve)));
      scanCheckInMock.mockResolvedValueOnce({ result: "wrong_event" });
      const user = userEvent.setup();
      render(<ScannerClient eventId="event-1" />);
      await user.click(screen.getByRole("button", { name: /start camera scan/i }));
      await user.click(screen.getByRole("button", { name: /enter token manually/i }));
      await submitToken(user, "typed");
      await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("WRONG EVENT"));

      await act(async () => open(stream));

      expect(stopTrack).toHaveBeenCalled();
      expect(screen.getByRole("button", { name: /start camera scan/i })).toBeInTheDocument();
      expect(screen.getByRole("status")).toHaveTextContent("WRONG EVENT");
    });
  });
});
