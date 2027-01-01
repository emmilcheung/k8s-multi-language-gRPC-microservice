"use client";

import { useEffect, useRef, useState } from "react";
import { CheckCircle2, QrCode, ShieldAlert, XCircle } from "lucide-react";
import { scanCheckIn, scanCheckInByEmail } from "@/app/actions/attendance";
import type { ScannerResponse } from "@/lib/types";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { cn } from "@/lib/utils";

interface ScannerClientProps {
  eventId: string;
  eventTitle?: string;
  venueName?: string;
}

interface BarcodeDetection {
  rawValue?: string;
}

interface BarcodeDetectorLike {
  detect(source: ImageBitmapSource): Promise<BarcodeDetection[]>;
}

interface BarcodeDetectorCtor {
  new (options?: { formats?: string[] }): BarcodeDetectorLike;
}

function getBarcodeDetectorCtor(): BarcodeDetectorCtor | null {
  return (globalThis as { BarcodeDetector?: BarcodeDetectorCtor }).BarcodeDetector ?? null;
}

function resultTone(result?: ScannerResponse["result"]): string {
  if (!result) return "border-line bg-subtle text-mute";
  if (result === "valid") return "border-ok/30 bg-ok-soft text-ok";
  if (result === "already_used" || result === "revoked") return "border-warn/30 bg-warn-soft text-warn";
  return "border-bad/30 bg-bad-soft text-bad";
}

function shellTone(result?: ScannerResponse["result"]): string {
  if (!result) return "bg-bg";
  if (result === "valid") return "bg-ok-soft/35";
  if (result === "already_used" || result === "revoked") return "bg-warn-soft/35";
  return "bg-bad-soft/30";
}

function resultMessage(result: ScannerResponse["result"]): string {
  switch (result) {
    case "valid":
      return "Welcome — please proceed";
    case "already_used":
      return "This pass was already admitted.";
    case "not_found":
      return "No admission credential found for this attendee.";
    case "revoked":
      return "This credential is revoked or expired.";
    case "policy_block":
      return "Organizer policy does not allow this check-in method. Do not admit.";
    case "wrong_event":
      return "This ticket is for a different event. Do not admit. The ticket has not been used.";
    case "invalid_signature":
      return "The QR token is invalid.";
    case "forbidden":
      return "You are not allowed to check people in for this event. Do not admit.";
    case "pass_moved":
      return "That pass was just sent to someone else, so nothing was used. If this person holds another pass, check them in again.";
    default:
      return `Check-in result: ${result}`;
  }
}

type ScanPhase = "idle" | "checking" | "unconfirmed";

function getScanState(result: ScannerResponse | null, phase: ScanPhase) {
  if (phase === "checking") {
    return {
      label: "CHECKING",
      description: "Checking the ticket. Do not admit yet.",
      icon: QrCode,
    };
  }

  if (phase === "unconfirmed") {
    return {
      label: "NOT CONFIRMED",
      description:
        "Do not admit. The check-in could not be confirmed. Try again; if it then says already admitted, the first attempt went through.",
      icon: ShieldAlert,
    };
  }

  if (!result) {
    return {
      label: "READY",
      description: "Hold a pass to the camera",
      icon: QrCode,
    };
  }

  if (result.result === "valid") {
    return {
      label: "ADMITTED",
      description: resultMessage(result.result),
      icon: CheckCircle2,
    };
  }

  if (result.result === "already_used" || result.result === "revoked") {
    return {
      label: result.result === "revoked" ? "REVOKED" : "ALREADY USED",
      description: resultMessage(result.result),
      icon: ShieldAlert,
    };
  }

  if (result.result === "forbidden") {
    return {
      label: "NOT ALLOWED",
      description: resultMessage(result.result),
      icon: ShieldAlert,
    };
  }

  if (result.result === "pass_moved") {
    return {
      label: "PASS SENT",
      description: resultMessage(result.result),
      icon: ShieldAlert,
    };
  }

  if (result.result === "wrong_event") {
    return {
      label: "WRONG EVENT",
      description: resultMessage(result.result),
      icon: XCircle,
    };
  }

  return {
    label: "INVALID",
    description: resultMessage(result.result),
    icon: XCircle,
  };
}

// One scanner per event: switching events starts a fresh one, so nothing from the
// previous event (result, camera, pending answer) can show up at the next.
export function ScannerClient(props: ScannerClientProps) {
  return <EventScanner key={props.eventId} {...props} />;
}

function EventScanner({ eventId, eventTitle, venueName }: ScannerClientProps) {
  const [manualEntryEnabled, setManualEntryEnabled] = useState(false);
  const [token, setToken] = useState("");
  const [buyerEmail, setBuyerEmail] = useState("");
  const [gateLabel, setGateLabel] = useState("GATE");
  const [deviceId, setDeviceId] = useState("scanner-web-local");
  const [cameraActive, setCameraActive] = useState(false);
  const [cameraError, setCameraError] = useState<string | null>(null);
  const [result, setResult] = useState<ScannerResponse | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [pending, setPending] = useState(false);
  const [unconfirmed, setUnconfirmed] = useState(false);
  const inFlightRef = useRef(false);
  // Counts camera sessions. Work started under an earlier number is discarded.
  const cameraSessionRef = useRef(0);
  const videoRef = useRef<HTMLVideoElement | null>(null);
  const streamRef = useRef<MediaStream | null>(null);
  const frameRequestRef = useRef<number | null>(null);
  const detectorRef = useRef<BarcodeDetectorLike | null>(null);

  const phase: ScanPhase = pending ? "checking" : unconfirmed ? "unconfirmed" : "idle";
  const scanState = getScanState(result, phase);
  const StateIcon = scanState.icon;
  const tone = unconfirmed ? resultTone("invalid_signature") : resultTone(result?.result);
  const eventLabel = eventTitle ? `${eventTitle}${venueName ? ` · ${venueName}` : ""}` : eventId;

  function stopCamera() {
    cameraSessionRef.current += 1;
    if (frameRequestRef.current !== null) {
      cancelAnimationFrame(frameRequestRef.current);
      frameRequestRef.current = null;
    }
    if (streamRef.current) {
      for (const track of streamRef.current.getTracks()) {
        track.stop();
      }
      streamRef.current = null;
    }
    if (videoRef.current) {
      videoRef.current.srcObject = null;
    }
    setCameraActive(false);
  }

  useEffect(() => {
    const storedGateLabel = window.sessionStorage.getItem("scanner.gateLabel") ?? "GATE";
    window.sessionStorage.setItem("scanner.gateLabel", storedGateLabel);
    setGateLabel(storedGateLabel);

    const existingDeviceId = window.sessionStorage.getItem("scanner.deviceId");
    if (existingDeviceId) {
      setDeviceId(existingDeviceId);
      return () => {
        stopCamera();
      };
    }

    const freshDeviceId = `gate-${storedGateLabel}-${crypto.randomUUID()}`;
    window.sessionStorage.setItem("scanner.deviceId", freshDeviceId);
    setDeviceId(freshDeviceId);

    return () => {
      stopCamera();
    };
  }, []);

  // Every new scan starts from a blank result, so an earlier admission can
  // never be read as the answer for the person now at the gate.
  function clearLastScan() {
    setResult(null);
    setError(null);
    setUnconfirmed(false);
  }

  async function runCheckIn(request: () => Promise<ScannerResponse>, failureMessage: string) {
    if (inFlightRef.current) {
      return;
    }
    inFlightRef.current = true;
    stopCamera();
    clearLastScan();
    setPending(true);
    try {
      setResult(await request());
    } catch (err) {
      setUnconfirmed(true);
      setError(err instanceof Error ? err.message : failureMessage);
    } finally {
      inFlightRef.current = false;
      setPending(false);
    }
  }

  async function runTokenCheckIn(scanToken: string) {
    const sanitizedToken = scanToken.trim();
    if (!sanitizedToken) {
      clearLastScan();
      setError("QR token is required.");
      return;
    }

    await runCheckIn(
      () => scanCheckIn({ token: sanitizedToken, eventId, deviceId }),
      "Check-in failed.",
    );
  }

  async function onTokenSubmit(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    stopCamera();
    await runTokenCheckIn(token);
  }

  async function onEmailSubmit(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    stopCamera();
    const normalizedEmail = buyerEmail.trim().toLowerCase();
    if (!normalizedEmail) {
      clearLastScan();
      setError("Buyer email is required.");
      return;
    }

    await runCheckIn(
      () => scanCheckInByEmail({ eventId, email: normalizedEmail, deviceId }),
      "Email check-in failed.",
    );
  }

  async function startCamera() {
    stopCamera();
    // A stop, a typed submit or leaving the page ends this session. Anything
    // still awaiting then has to do nothing when it resumes.
    const session = cameraSessionRef.current;
    const isStale = () => session !== cameraSessionRef.current;
    setCameraError(null);
    clearLastScan();

    if (!navigator.mediaDevices?.getUserMedia) {
      setCameraError("Camera access is not available in this browser.");
      return;
    }

    const BarcodeDetector = getBarcodeDetectorCtor();
    if (!BarcodeDetector) {
      setCameraError("Camera QR decoding is not supported in this browser. Use manual fallback.");
      return;
    }

    try {
      const stream = await navigator.mediaDevices.getUserMedia({
        video: { facingMode: { ideal: "environment" } },
      });
      if (isStale()) {
        for (const track of stream.getTracks()) {
          track.stop();
        }
        return;
      }
      streamRef.current = stream;

      const video = videoRef.current;
      if (!video) {
        stopCamera();
        setCameraError("Scanner video is not available.");
        return;
      }
      video.srcObject = stream;
      await video.play();
      if (isStale()) {
        return;
      }

      detectorRef.current = new BarcodeDetector({ formats: ["qr_code"] });
      setCameraActive(true);

      const detectLoop = async () => {
        if (isStale() || !videoRef.current || !detectorRef.current) {
          return;
        }
        try {
          const detections = await detectorRef.current.detect(videoRef.current);
          if (isStale()) {
            return;
          }
          const scannedToken = detections.find((entry) => entry.rawValue?.trim())?.rawValue?.trim();
          if (scannedToken) {
            setToken(scannedToken);
            stopCamera();
            await runTokenCheckIn(scannedToken);
            return;
          }
        } catch {
          if (isStale()) {
            return;
          }
          stopCamera();
          setCameraError("Could not decode QR from camera feed. Try manual fallback.");
          return;
        }
        frameRequestRef.current = requestAnimationFrame(() => {
          void detectLoop();
        });
      };

      frameRequestRef.current = requestAnimationFrame(() => {
        void detectLoop();
      });
    } catch {
      if (isStale()) {
        return;
      }
      stopCamera();
      setCameraError("Camera permission denied or unavailable.");
    }
  }

  return (
    <div className={cn("overflow-hidden rounded-2xl border border-line transition-colors", shellTone(unconfirmed ? "invalid_signature" : result?.result))}>
      <div className="flex flex-col gap-3 border-b border-line bg-card px-6 py-4 lg:flex-row lg:items-center lg:justify-between">
        <div className="space-y-1">
          <div className="flex flex-wrap items-center gap-2">
            <p className="text-base font-semibold text-ink">{eventLabel}</p>
            <Badge tone="ok" dot>
              Live
            </Badge>
          </div>
          <p className="text-xs text-mute">{gateLabel} · web scanner · staff device</p>
        </div>
        <div className="space-y-1 text-right">
          <p className="text-xs font-medium uppercase tracking-[0.14em] text-mute">Device ID</p>
          <span data-testid="scanner-device-id" className="font-mono text-xs text-mute">
            {deviceId}
          </span>
        </div>
      </div>

      <div className="grid lg:grid-cols-[minmax(0,1fr)_360px]">
        <section className="flex flex-col items-center justify-center gap-6 bg-bg/40 px-4 py-6 sm:px-6 sm:py-10">
          <div className="flex h-[280px] w-full max-w-[520px] items-center justify-center rounded-[28px] border border-line bg-card p-4 shadow-[0_0_80px_rgba(58,79,255,0.08)] sm:h-[420px] sm:p-8">
            <div className="relative h-full w-full overflow-hidden rounded-[22px] border border-line bg-ink">
              <video
                ref={videoRef}
                className={cn("h-full w-full object-cover transition-opacity", cameraActive ? "opacity-100" : "opacity-0")}
                playsInline
                muted
                autoPlay
              />
              {!cameraActive && (
                <div className="absolute inset-0 flex flex-col items-center justify-center gap-4 text-center text-white/80">
                  <QrCode className="size-24 text-accent" />
                  <p className="max-w-xs text-sm">{scanState.description}</p>
                </div>
              )}
              <div className="pointer-events-none absolute inset-8 rounded-[18px] border-2 border-accent/80" />
            </div>
          </div>

          <div role="status" className="flex flex-col items-center gap-2 text-center">
            <div className={cn("inline-flex items-center gap-3 rounded-full border px-6 py-3", tone)}>
              <StateIcon className="size-5" />
              <span className="text-xl font-semibold tracking-[0.16em]">{scanState.label}</span>
            </div>
            <p className="text-sm text-mute">{scanState.description}</p>
          </div>

          <div className="flex flex-wrap justify-center gap-3">
            <Button
              type="button"
              disabled={pending}
              onClick={() => {
                if (cameraActive) {
                  stopCamera();
                } else {
                  void startCamera();
                }
              }}
            >
              {cameraActive ? "Stop camera scan" : "Start camera scan"}
            </Button>
            <Button
              type="button"
              variant="outline"
              onClick={() => setManualEntryEnabled((value) => !value)}
            >
              {manualEntryEnabled ? "Hide manual entry" : "Enter token manually"}
            </Button>
          </div>

          {cameraError ? <p className="text-xs text-destructive">{cameraError}</p> : null}
        </section>

        <aside className="space-y-4 border-t border-line bg-card px-6 py-6 lg:border-l lg:border-t-0">
          <div className="rounded-2xl border border-line bg-subtle">
            <div className="border-b border-line px-4 py-3">
              <p className="text-xs font-semibold uppercase tracking-[0.14em] text-mute">Last scan</p>
            </div>
            <div className="space-y-3 px-4 py-4 text-sm">
              <div className="flex items-start justify-between gap-4">
                <span className="text-mute">Result</span>
                <span className={cn("rounded-full border px-2 py-1 text-xs font-semibold", tone)}>
                  {scanState.label}
                </span>
              </div>
              <div className="flex items-start justify-between gap-4">
                <span className="text-mute">Event</span>
                <span className="text-right text-ink">{eventLabel}</span>
              </div>
              {result?.zone && (
                <div className="flex items-start justify-between gap-4">
                  <span className="text-mute">GA zone</span>
                  <strong className="break-words text-right">{result.zone}</strong>
                </div>
              )}
              <div className="flex items-start justify-between gap-4">
                <span className="text-mute">Credential</span>
                <span className="text-right font-mono text-xs text-ink">
                  {result?.credentialId ?? "Awaiting scan"}
                </span>
              </div>
              <div className="flex items-start justify-between gap-4">
                <span className="text-mute">Status</span>
                <span className="text-right text-ink">{result?.status ?? (pending || unconfirmed ? "Unknown" : "Not checked in")}</span>
              </div>
            </div>
          </div>

          <div className="rounded-2xl border border-line bg-subtle p-4">
            <div className="mb-4 flex flex-col gap-1.5">
              <Label htmlFor="gate-label">Gate label</Label>
              <Input
                id="gate-label"
                value={gateLabel}
                onChange={(e) => {
                  const next = e.target.value.toUpperCase().replace(/[^A-Z0-9]/g, "") || "GATE";
                  setGateLabel(next);
                  window.sessionStorage.setItem("scanner.gateLabel", next);
                }}
                onBlur={(e) => {
                  const label = e.target.value.toUpperCase().replace(/[^A-Z0-9]/g, "") || "GATE";
                  const fresh = `gate-${label}-${crypto.randomUUID()}`;
                  setDeviceId(fresh);
                  window.sessionStorage.setItem("scanner.deviceId", fresh);
                }}
                placeholder="e.g. MAIN, NORTH, VIP"
              />
            </div>

            <form onSubmit={onTokenSubmit} className="flex flex-col gap-3">
              {manualEntryEnabled ? (
                <>
                  <div className="flex flex-col gap-1.5">
                    <Label htmlFor="scanner-token">QR token</Label>
                    <Input
                      id="scanner-token"
                      name="token"
                      value={token}
                      onChange={(e) => setToken(e.target.value)}
                      required
                      placeholder="Paste QR token if camera scan is unavailable"
                    />
                  </div>
                  <Button type="submit" disabled={pending}>
                    {pending ? "Checking in…" : "Check In Attendee"}
                  </Button>
                </>
              ) : (
                <p className="text-xs text-mute">
                  Manual token entry is available as a fallback when camera scanning is unavailable.
                </p>
              )}
            </form>
          </div>

          <form onSubmit={onEmailSubmit} className="flex flex-col gap-3 rounded-2xl border border-line bg-subtle p-4">
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="buyer-email">Buyer email</Label>
              <Input
                id="buyer-email"
                name="buyer-email"
                type="email"
                value={buyerEmail}
                onChange={(event) => setBuyerEmail(event.target.value)}
                placeholder="buyer@example.com"
                required
              />
              <p className="text-xs text-mute">
                Use this when the attendee lost their QR token. Check-in succeeds only if this buyer purchased this ticket.
              </p>
            </div>
            <Button type="submit" disabled={pending}>
              {pending ? "Checking in…" : "Check In by Email"}
            </Button>
            {error ? <p className="text-xs text-destructive">{error}</p> : null}
          </form>
        </aside>
      </div>
    </div>
  );
}
