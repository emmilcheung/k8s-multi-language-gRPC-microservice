"use client";
// components/ticket-form.tsx — 2-step wizard for creating tickets
// Step 1: Select ticket type (GA, Manual Seated, Auto Seated)
// Step 2: Dynamic fields based on type

import { useState, useEffect } from "react";
import Link from "next/link";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Separator } from "@/components/ui/separator";
import { Textarea } from "@/components/ui/textarea";
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { cn } from "@/lib/utils";
import {
  FileText,
  DollarSign,
  AlertCircle,
  Loader2,
  CheckCircle,
  Hash,
  Users,
  MapPin,
  Calendar,
  Image as ImageIcon,
  Radio,
  Armchair,
  Zap,
  ArrowLeft,
} from "lucide-react";
import type { TicketState } from "@/app/actions/tickets";
import { fetchMyVenues, fetchVenueSections } from "@/app/actions/venues";
import type { Venue } from "@/app/actions/venues";

interface TicketFormProps {
  action: (_prev: TicketState, formData: FormData) => Promise<TicketState>;
  defaultTitle?: string;
  defaultPrice?: number | string;
  defaultQuota?: number;
  defaultMaxPerUser?: number;
  hasStandingZones?: boolean;
  fixedStandingLimit?: number;
  defaultTicketType?: TicketType;
   defaultVenueId?: string;
   defaultSeatingPlanId?: string;
   defaultPricingMode?: "single" | "section" | "seat";
   defaultStartsAt?: string;
   defaultEndsAt?: string;
   defaultEventTitle?: string;
   defaultEventDescription?: string;
   defaultEventImageUrl?: string;
   defaultVenueName?: string;
   defaultVenueAddress?: string;
   defaultRequireQrForEntry?: boolean;
   attendanceLocked?: boolean;
  submitLabel?: string;
}

export type TicketType = "GA" | "SEATED_MANUAL" | "SEATED_AUTO";

interface FormState {
  ticketType?: TicketType;
  title: string;
  price: string;
  quota?: number;
  maxPerUser?: number;
  venueId?: string; // Phase 3: use venueId instead of seatingPlanId
  seatingPlanId?: string; // existing attached plan (edit mode) — target for pricingMode updates
  pricingMode?: "single" | "section" | "seat";
  sectionPrices?: Record<string, string>;
  totalCapacity?: number;
  startsAt: string;
  endsAt: string;
  eventTitle: string;
  eventDescription: string;
  eventImageUrl: string;
  venueName: string;
  venueAddress: string;
  requireQrForEntry: boolean;
}

const initialFormState: FormState = {
  title: "",
  price: "",
  startsAt: "",
  endsAt: "",
  eventTitle: "",
  eventDescription: "",
  eventImageUrl: "",
  venueName: "",
  venueAddress: "",
  requireQrForEntry: true,
};

const TICKET_TYPES: { value: TicketType; label: string; description: string; icon: React.ReactNode }[] = [
  {
    value: "GA",
    label: "General Admission",
    description: "Sell tickets with quantity limits. Buyers select how many they want.",
    icon: <Radio className="size-5 shrink-0 text-accent" />,
  },
  {
    value: "SEATED_MANUAL",
    label: "Manual Assigned Seating",
    description: "Buyers pick their own seats from your venue layout.",
    icon: <Armchair className="size-5 shrink-0 text-accent" />,
  },
  {
    value: "SEATED_AUTO",
    label: "Auto-assigned Seating",
    description: "System automatically assigns the best available seats.",
    icon: <Zap className="size-5 shrink-0 text-accent" />,
  },
];

function isRedirectError(error: unknown): error is Error & { digest?: string } {
  if (!(error instanceof Error)) return false;
  if (error.message === "NEXT_REDIRECT") return true;
  const redirectError = error as Error & { digest?: string };
  return typeof redirectError.digest === "string" && redirectError.digest.startsWith("NEXT_REDIRECT");
}

export function TicketForm({
  action,
  defaultTitle = "",
  defaultPrice,
  defaultQuota,
  defaultMaxPerUser,
  hasStandingZones,
  fixedStandingLimit,
  defaultTicketType,
  defaultVenueId,
  defaultSeatingPlanId,
  defaultPricingMode,
  defaultStartsAt = "",
  defaultEndsAt = "",
  defaultEventTitle = "",
  defaultEventDescription = "",
  defaultEventImageUrl = "",
  defaultVenueName = "",
  defaultVenueAddress = "",
  defaultRequireQrForEntry = true,
  attendanceLocked = false,
  submitLabel = "Create Ticket",
}: TicketFormProps) {
  const [step, setStep] = useState<"type" | "details">(defaultTicketType ? "details" : "type");
  const [ticketType, setTicketType] = useState<TicketType | undefined>(defaultTicketType);
  const [formData, setFormData] = useState<FormState>({
    ...initialFormState,
    title: defaultTitle,
    price: String(defaultPrice ?? ""),
    quota: defaultQuota,
    maxPerUser: defaultMaxPerUser,
    venueId: defaultVenueId,
    seatingPlanId: defaultSeatingPlanId,
    pricingMode: defaultPricingMode,
    startsAt: defaultStartsAt,
    endsAt: defaultEndsAt,
    eventTitle: defaultEventTitle,
    eventDescription: defaultEventDescription,
    eventImageUrl: defaultEventImageUrl,
    venueName: defaultVenueName,
    venueAddress: defaultVenueAddress,
    requireQrForEntry: defaultRequireQrForEntry,
  });
  const [error, setError] = useState<string>("");
  const [pending, setPending] = useState(false);
  const [venues, setVenues] = useState<Venue[]>([]);
  const [venuesLoading, setVenuesLoading] = useState(false);

  // Phase 3: Load venues when component mounts (for seated ticket creation)
  useEffect(() => {
    let cancelled = false;
    Promise.resolve()
      .then(() => { if (!cancelled) setVenuesLoading(true); })
      .then(() => fetchMyVenues())
      .then((v) => { if (!cancelled) { setVenues(v); setVenuesLoading(false); } })
      .catch(() => { if (!cancelled) { setVenues([]); setVenuesLoading(false); } });
    return () => { cancelled = true; };
  }, []);

  const selectedVenueId = formData.venueId;
  const [zoned, setZoned] = useState(false);
  const [standingLimit, setStandingLimit] = useState("");
  const [template, setTemplate] = useState<{ id: string; ga: boolean }>();
  const gaZones = ticketType === "GA" && zoned;
  const automatic = gaZones || ticketType === "SEATED_AUTO";
  const usePlan = gaZones || ticketType?.startsWith("SEATED");
  const checking = automatic && !gaZones && !defaultTicketType && !!selectedVenueId && template?.id !== selectedVenueId;
  const standing = gaZones || (automatic && (hasStandingZones ?? (template?.id === selectedVenueId && template?.ga)));
  useEffect(() => {
    if (!automatic || gaZones || defaultTicketType || !selectedVenueId) return;
    let cancelled = false;
    fetchVenueSections(selectedVenueId).then((sections) => {
      if (cancelled) return;
      const ga = sections.some(s => s.type === "ga");
      setTemplate({ id: selectedVenueId, ga });
      if (ga) setFormData(prev => prev.pricingMode === "seat" ? { ...prev, pricingMode: "single" } : prev);
    }).catch(() => {
      if (!cancelled) setError("Could not check this venue. Select it again to retry.");
    });
    return () => { cancelled = true; };
  }, [automatic, gaZones, defaultTicketType, selectedVenueId]);

  const handleTypeSelect = (type: TicketType) => {
    setTicketType(type);
    setZoned(false);
    setFormData((prev) => ({ ...prev, ticketType: type, pricingMode: "single" }));
    setError("");
    setStep("details");
  };

  const handleBackToType = () => {
    setStep("type");
    setError("");
  };

  const handleSubmit = async (e: React.FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    setPending(true);
    setError("");

    try {
      const form = e.currentTarget as HTMLFormElement;
      const getFieldValue = (name: string): string => {
        const el = form.elements.namedItem(name) as
          | HTMLInputElement
          | HTMLTextAreaElement
          | null;
        return el?.value ?? "";
      };
      const getTitleValue = (): string => {
        return getFieldValue("title") || formData.title;
      };
      const getPriceValue = (): string => {
        return getFieldValue("price") || formData.price;
      };
      const getStartsAtValue = (): string => {
        return getFieldValue("startsAt") || formData.startsAt;
      };
      const getEndsAtValue = (): string => {
        return getFieldValue("endsAt") || formData.endsAt;
      };
      const getEventTitleValue = (): string => {
        return getFieldValue("eventTitle") || formData.eventTitle;
      };
      const getEventDescriptionValue = (): string => {
        return getFieldValue("eventDescription") || formData.eventDescription;
      };
      const getEventImageUrlValue = (): string => {
        return getFieldValue("eventImageUrl") || formData.eventImageUrl;
      };
      const getVenueNameValue = (): string => {
        return getFieldValue("venueName") || formData.venueName;
      };
      const getVenueAddressValue = (): string => {
        return getFieldValue("venueAddress") || formData.venueAddress;
      };

      const title = getTitleValue();
      const price = getPriceValue();
      const startsAt = getStartsAtValue();
      const endsAt = getEndsAtValue();
      const eventTitle = getEventTitleValue().trim();
      const eventDescription = getEventDescriptionValue().trim();
      const eventImageUrl = getEventImageUrlValue().trim();
      const venueName = getVenueNameValue().trim();
      const venueAddress = getVenueAddressValue().trim();

      const formDataObj = new FormData();
      formDataObj.append("title", title);
      formDataObj.append("price", price);
      formDataObj.append("ticketType", gaZones ? "SEATED_AUTO" : ticketType || "");
      formDataObj.append("requireQrForEntry", String(formData.requireQrForEntry));

      if (ticketType === "GA" && !gaZones) {
        if (formData.quota) formDataObj.append("quota", String(formData.quota));
        if (formData.maxPerUser) formDataObj.append("maxPerUser", String(formData.maxPerUser));
      } else if (usePlan) {
        // Phase 3: use venueId instead of seatingPlanId
        if (formData.venueId) formDataObj.append("venueId", formData.venueId);
        // Existing attached plan (edit mode) — lets updateTicket route pricingMode to the plan.
        if (formData.seatingPlanId) formDataObj.append("seatingPlanId", formData.seatingPlanId);
        if (formData.pricingMode) formDataObj.append("pricingMode", formData.pricingMode);
        if (standing) {
          if (!defaultTicketType && standingLimit) formDataObj.append("maxPerUser", standingLimit);
        } else if (formData.maxPerUser) formDataObj.append("maxSeatsPerOrder", String(formData.maxPerUser));
        if (formData.pricingMode === "section" && formData.sectionPrices) {
          formDataObj.append("sectionPrices", JSON.stringify(formData.sectionPrices));
        }
      }

      if (startsAt) {
        formDataObj.append("startsAt", startsAt);
      }
      if (eventTitle) formDataObj.append("eventTitle", eventTitle);
      if (endsAt) formDataObj.append("endsAt", endsAt);
      if (eventDescription) formDataObj.append("eventDescription", eventDescription);
      if (eventImageUrl) formDataObj.append("eventImageUrl", eventImageUrl);
      if (venueName) formDataObj.append("venueName", venueName);
      if (venueAddress) formDataObj.append("venueAddress", venueAddress);

      const result = await action({}, formDataObj);
      if (result.error) {
        setError(result.error);
        setPending(false);
        return;
      }
      if (result.refreshed) {
        location.reload();
        return;
      }
      setPending(false);
    } catch (err) {
      if (isRedirectError(err)) return;
      setError(err instanceof Error ? err.message : "An error occurred");
      setPending(false);
    }
  };

  // ── Step 1: Select ticket type ────────────────────────────────────────────
  if (step === "type") {
    return (
      <div className="w-full max-w-4xl rounded-3xl border border-line/70 bg-card/95 p-4 sm:p-8 md:p-10 shadow-[0_20px_60px_-40px_rgba(0,0,0,0.65)] flex flex-col gap-8">
        <div className="flex flex-col gap-2">
          <h2 className="text-2xl font-semibold tracking-tight text-ink">Create your event listing</h2>
          <p className="text-sm text-mute">
            Start by choosing the ticket model for this event.
          </p>
        </div>

        <Separator />

        <div className="grid gap-3 md:grid-cols-3">
          {TICKET_TYPES.map(({ value, label, description, icon }) => (
            <button
              key={value}
              type="button"
              onClick={() => handleTypeSelect(value)}
              className="flex items-start gap-4 p-4 rounded-2xl border border-line bg-bg/80 hover:border-accent/40 hover:bg-accent-soft/40 transition-all cursor-pointer text-left group"
            >
              <div className="flex items-center justify-center size-10 rounded-lg bg-accent-soft ring-1 ring-accent/20 shrink-0 transition-colors">
                {icon}
              </div>
              <div className="flex flex-col gap-0.5 min-w-0">
                <p className="font-medium text-sm">{label}</p>
                <p className="text-xs text-mute leading-relaxed">{description}</p>
              </div>
            </button>
          ))}
        </div>
      </div>
    );
  }

  // ── Step 2: Details ───────────────────────────────────────────────────────
  const typeLabel = TICKET_TYPES.find((t) => t.value === ticketType)?.label ?? "Ticket";

  return (
    <form
      onSubmit={handleSubmit}
      className="@container w-full max-w-7xl grid grid-cols-1 gap-5 @5xl:grid-cols-[200px_minmax(0,1fr)_320px]"
    >
      <aside className="hidden @5xl:block rounded-2xl border border-line/70 bg-subtle/70 p-4 md:p-5 h-fit">
        <p className="text-[11px] uppercase tracking-[0.12em] font-semibold text-mute mb-3">Setup</p>
        <div className="flex flex-col gap-1.5">
          {[
            "Basics",
            "Date & venue",
            "Ticket types",
            "Seating plan",
            "Pricing & fees",
            "Refund policy",
            "Attendance & QR",
            "Review & publish",
          ].map((item) => {
            const isActive = item === "Ticket types";
            return (
              <div
                key={item}
                className={cn(
                  "rounded-lg border px-3 py-2 text-sm",
                  isActive
                    ? "border-line bg-bg text-ink font-medium"
                    : "border-transparent text-mute"
                )}
              >
                {item}
              </div>
            );
          })}
        </div>
      </aside>

      <div className="min-w-0 rounded-3xl border border-line/70 bg-card/95 p-4 sm:p-8 md:p-10 shadow-[0_20px_60px_-40px_rgba(0,0,0,0.65)] flex flex-col gap-6">
      <div className="flex items-start justify-between gap-4">
        <div className="flex flex-col gap-1">
          <p className="text-[11px] uppercase tracking-[0.12em] font-semibold text-mute">
            Step 3 of 9
          </p>
          <h2 className="text-2xl font-semibold tracking-tight text-ink">
            {ticketType === "GA" ? "General admission setup" : "Assigned seating setup"}
          </h2>
          <p className="text-sm text-mute">
            Configure pricing, limits, and event metadata.
          </p>
        </div>
        <span className="inline-flex h-8 items-center rounded-full border border-accent/25 bg-accent-soft px-3 text-xs font-medium text-accent">
          {typeLabel}
        </span>
      </div>

      <Separator />

      {error && (
        <Alert variant="destructive">
          <AlertCircle />
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      )}

      {/* Title */}
      <div className="flex flex-col gap-1.5">
        <Label htmlFor="title" className="text-xs font-medium text-mute uppercase tracking-wider">
          Title
        </Label>
        <div className="relative">
          <FileText className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
          <Input
            id="title"
            name="title"
            type="text"
            required
            placeholder="Concert at Madison Square Garden"
            value={formData.title}
            onChange={(e) => setFormData((prev) => ({ ...prev, title: e.target.value }))}
            className="pl-9"
          />
        </div>
      </div>

      {/* ── GA Fields ── */}
      {ticketType === "GA" && !defaultTicketType && (
        <fieldset className="space-y-2">
          <legend className="text-sm font-medium">General admission capacity</legend>
          <div className="grid gap-2 sm:grid-cols-2">
            {["One total headcount", "GA zones"].map((label, index) => (
              <label key={label} className="flex cursor-pointer items-center gap-2 rounded-xl border border-line p-3 text-sm has-checked:border-ink has-checked:bg-lime-100 has-checked:text-slate-950">
                <input type="radio" name="capacityMode" checked={zoned === Boolean(index)}
                  onChange={() => {
                    setZoned(Boolean(index));
                    setFormData(prev => ({ ...prev, pricingMode: "single" }));
                  }} />
                {label}
              </label>
            ))}
          </div>
          {zoned && <p className="text-sm text-mute">Choose a venue with GA zones. Set headcounts and prices in the seating plan before opening sales.</p>}
        </fieldset>
      )}
      {ticketType === "GA" && !gaZones && (
        <>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="price" className="text-xs font-medium text-mute uppercase tracking-wider">
              Price (USD)
            </Label>
            <div className="relative">
              <DollarSign className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
              <Input
                id="price"
                name="price"
                type="number"
                step="0.01"
                min="0.01"
                required
                placeholder="9.99"
                value={formData.price}
                onChange={(e) => setFormData((prev) => ({ ...prev, price: e.target.value }))}
                className="pl-9"
              />
            </div>
          </div>

          <div className="flex gap-4">
            <div className="flex min-w-0 flex-col gap-1.5 flex-1">
              <Label htmlFor="quota" className="text-xs font-medium text-mute uppercase tracking-wider">
                Capacity
              </Label>
              <div className="relative">
                <Hash className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
                <Input
                  id="quota"
                  name="quota"
                  type="number"
                  min="1"
                  step="1"
                  placeholder="200"
                  value={formData.quota ?? ""}
                  onChange={(e) =>
                    setFormData((prev) => ({
                      ...prev,
                      quota: e.target.value ? parseInt(e.target.value) : undefined,
                    }))
                  }
                  className="pl-9"
                />
              </div>
            </div>

            <div className="flex min-w-0 flex-col gap-1.5 flex-1">
              <Label htmlFor="maxPerUser" className="text-xs font-medium text-mute uppercase tracking-wider">
                Max / Buyer
              </Label>
              <div className="relative">
                <Users className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
                <Input
                  id="maxPerUser"
                  name="maxPerUser"
                  type="number"
                  min="1"
                  step="1"
                  placeholder="4"
                  value={formData.maxPerUser ?? ""}
                  onChange={(e) =>
                    setFormData((prev) => ({
                      ...prev,
                      maxPerUser: e.target.value ? parseInt(e.target.value) : undefined,
                    }))
                  }
                  className="pl-9"
                />
              </div>
            </div>
          </div>
        </>
      )}

      {/* ── Seated Fields ── */}
      {usePlan && (
        <>
          <div className="flex flex-col gap-1.5">
            <Label className="text-xs font-medium text-mute uppercase tracking-wider">
              Venue Template
            </Label>
            {venuesLoading ? (
              <div className="flex items-center gap-2 text-sm text-mute">
                <Loader2 className="size-4 animate-spin" />
                Loading venues…
              </div>
            ) : venues.length > 0 ? (
              <Select
                items={venues.map(venue => ({ value: venue.id, label: venue.name }))}
                value={formData.venueId ?? ""}
                onValueChange={(val) => setFormData((prev) => ({ ...prev, venueId: val !== null ? val : undefined }))}
              >
                <SelectTrigger aria-label="Venue Template" className="w-full h-10">
                  <SelectValue placeholder="Select a venue…" />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    {venues.map((venue) => (
                      <SelectItem key={venue.id} value={venue.id}>
                        {venue.name}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            ) : (
              <>
                <div className="relative">
                  <MapPin className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
                  <Input
                    id="venueId"
                    name="venueId"
                    type="text"
                    required
                    placeholder="Paste venue ID"
                    value={formData.venueId ?? ""}
                    onChange={(e) => setFormData((prev) => ({ ...prev, venueId: e.target.value }))}
                    className="pl-9"
                  />
                </div>
                <Alert>
                  <AlertCircle />
                  <AlertDescription>
                    No venues found. Create one in the{" "}
                    <Link href="/venues/new" className="underline">Venue Manager</Link> first.
                  </AlertDescription>
                </Alert>
              </>
            )}
          </div>

          {/* Pricing Mode */}
          <div className="flex flex-col gap-2">
            <p className="text-xs font-medium text-mute uppercase tracking-wider">Pricing Mode</p>
            <ToggleGroup
              orientation="vertical"
              spacing={2}
              value={[formData.pricingMode ?? "single"]}
              onValueChange={(vals: string[]) => {
                const current = formData.pricingMode ?? "single";
                const next = vals.find((v) => v !== current) ?? current;
                setFormData((prev) => ({ ...prev, pricingMode: next as "single" | "section" | "seat" }));
              }}
              className="w-full"
            >
              <ToggleGroupItem value="single" variant="outline" className="h-auto min-h-10 w-full flex-wrap justify-start gap-1 whitespace-normal py-2 text-sm font-normal">
                Single Price
                <span className="text-xs text-mute ml-1">{standing ? "all zones cost the same" : "all seats cost the same"}</span>
              </ToggleGroupItem>
              <ToggleGroupItem value="section" variant="outline" className="h-auto min-h-10 w-full flex-wrap justify-start gap-1 whitespace-normal py-2 text-sm font-normal">
                Section Pricing
                <span className="text-xs text-mute ml-1">different prices per section</span>
              </ToggleGroupItem>
              {!standing && <ToggleGroupItem value="seat" variant="outline" className="h-auto min-h-10 w-full flex-wrap justify-start gap-1 whitespace-normal py-2 text-sm font-normal">
                Seat Pricing
                <span className="text-xs text-mute ml-1">configured in plan editor</span>
              </ToggleGroupItem>}
            </ToggleGroup>
          </div>

          {/* Single price */}
          {(formData.pricingMode === "single" || !formData.pricingMode) && (
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="price" className="text-xs font-medium text-mute uppercase tracking-wider">
                Price (USD)
              </Label>
              <div className="relative">
                <DollarSign className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
                <Input
                  id="price"
                  name="price"
                  type="number"
                  step="0.01"
                  min="0.01"
                  required
                  placeholder="9.99"
                  value={formData.price}
                  onChange={(e) => setFormData((prev) => ({ ...prev, price: e.target.value }))}
                  className="pl-9"
                />
              </div>
              <p className="text-xs text-mute">{standing ? "Price for all zones in this event." : "Price for all seats in this event."}</p>
            </div>
          )}

          {/* Section pricing */}
          {formData.pricingMode === "section" && (
            <Alert>
              <AlertCircle />
              <AlertDescription>
                Section prices are set in the Seating Plan editor after the ticket is created.
              </AlertDescription>
            </Alert>
          )}

          {/* Seat pricing info */}
          {formData.pricingMode === "seat" && (
            <Alert>
              <AlertCircle />
              <AlertDescription>
                Configure seat-level pricing in the Seating Plan editor after creation.
              </AlertDescription>
            </Alert>
          )}

          {standing ? (
            <div className="space-y-2">
              {defaultTicketType ? (
                <p className="text-sm">GA places per buyer · {fixedStandingLimit ?? "Unlimited"}. Fixed at creation.</p>
              ) : (
                <>
                  <Label htmlFor="standingLimit">GA places per buyer</Label>
                  <Input id="standingLimit" type="number" min="1" step="1" placeholder="Unlimited"
                    aria-describedby="limitScope" value={standingLimit} onChange={e => setStandingLimit(e.target.value)} />
                </>
              )}
              <p id="limitScope" className="text-sm text-mute">This limit covers GA places across all zones and all orders for this event.</p>
            </div>
          ) : (
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="maxSeatsPerOrder" className="text-xs font-medium text-mute uppercase tracking-wider">
              Max Seats Per Buyer
            </Label>
            <div className="relative">
              <Users className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
              <Input
                id="maxSeatsPerOrder"
                name="maxSeatsPerOrder"
                type="number"
                min="1"
                step="1"
                placeholder="4"
                value={formData.maxPerUser ?? ""}
                onChange={(e) =>
                  setFormData((prev) => ({
                    ...prev,
                    maxPerUser: e.target.value ? parseInt(e.target.value) : undefined,
                  }))
                }
                className="pl-9"
              />
            </div>
          </div>
          )}
        </>
      )}

      {/* ── Event Details ── */}
      <Separator />

      <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
        <p className="text-sm font-semibold md:col-span-2">Event Details</p>

        <div className="flex flex-col gap-1.5 md:col-span-2">
          <Label htmlFor="eventTitle" className="text-xs font-medium text-mute uppercase tracking-wider">
            Event Name
          </Label>
          <div className="relative">
            <FileText className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
            <Input
              id="eventTitle"
              name="eventTitle"
              type="text"
              placeholder="e.g. Taylor Swift – Eras Tour"
              value={formData.eventTitle}
              onChange={(e) => setFormData((prev) => ({ ...prev, eventTitle: e.target.value }))}
              className="pl-9"
            />
          </div>
          <p className="text-xs text-mute">Defaults to ticket title if left blank.</p>
        </div>

        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 md:col-span-2">
          <div className="flex min-w-0 flex-col gap-1.5 flex-1">
            <Label htmlFor="startsAt" className="text-xs font-medium text-mute uppercase tracking-wider">
              Starts <span className="text-destructive">*</span>
            </Label>
            <div className="relative">
              <Calendar className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
              <Input
                id="startsAt"
                name="startsAt"
                type="datetime-local"
                value={formData.startsAt}
                onChange={(e) => setFormData((prev) => ({ ...prev, startsAt: e.target.value }))}
                className="pl-9"
              />
            </div>
          </div>

          <div className="flex min-w-0 flex-col gap-1.5 flex-1">
            <Label htmlFor="endsAt" className="text-xs font-medium text-mute uppercase tracking-wider">
              Ends <span className="text-mute font-normal">(opt.)</span>
            </Label>
            <div className="relative">
              <Calendar className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
              <Input
                id="endsAt"
                name="endsAt"
                type="datetime-local"
                value={formData.endsAt}
                onChange={(e) => setFormData((prev) => ({ ...prev, endsAt: e.target.value }))}
                className="pl-9"
              />
            </div>
          </div>
        </div>

        <div className="flex flex-col gap-1.5 md:col-span-2">
          <Label htmlFor="eventDescription" className="text-xs font-medium text-mute uppercase tracking-wider">
            Description <span className="text-mute font-normal">(optional)</span>
          </Label>
          <Textarea
            id="eventDescription"
            name="eventDescription"
            rows={3}
            placeholder="What's this event about?"
            value={formData.eventDescription}
            onChange={(e) => setFormData((prev) => ({ ...prev, eventDescription: e.target.value }))}
          />
        </div>

        <div className="flex flex-col gap-1.5 md:col-span-2">
          <Label htmlFor="eventImageUrl" className="text-xs font-medium text-mute uppercase tracking-wider">
            Image URL <span className="text-mute font-normal">(optional)</span>
          </Label>
          <div className="relative">
            <ImageIcon className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
            <Input
              id="eventImageUrl"
              name="eventImageUrl"
              type="url"
              placeholder="https://..."
              value={formData.eventImageUrl}
              onChange={(e) => setFormData((prev) => ({ ...prev, eventImageUrl: e.target.value }))}
              className="pl-9"
            />
          </div>
          <p className="text-xs text-mute">Shown as a banner on the ticket page.</p>
        </div>

        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 md:col-span-2">
          <div className="flex min-w-0 flex-col gap-1.5 flex-1">
            <Label htmlFor="venueName" className="text-xs font-medium text-mute uppercase tracking-wider">
              Venue <span className="text-mute font-normal">(opt.)</span>
            </Label>
            <div className="relative">
              <MapPin className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
              <Input
                id="venueName"
                name="venueName"
                type="text"
                placeholder="Madison Square Garden"
                value={formData.venueName}
                onChange={(e) => setFormData((prev) => ({ ...prev, venueName: e.target.value }))}
                className="pl-9"
              />
            </div>
          </div>

          <div className="flex min-w-0 flex-col gap-1.5 flex-1">
            <Label htmlFor="venueAddress" className="text-xs font-medium text-mute uppercase tracking-wider">
              Address <span className="text-mute font-normal">(opt.)</span>
            </Label>
            <div className="relative">
              <MapPin className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-mute pointer-events-none" />
              <Input
                id="venueAddress"
                name="venueAddress"
                type="text"
                placeholder="4 Pennsylvania Plaza, NY"
                value={formData.venueAddress}
                onChange={(e) => setFormData((prev) => ({ ...prev, venueAddress: e.target.value }))}
                className="pl-9"
              />
            </div>
          </div>
        </div>

        <div className="flex items-center justify-between gap-4 rounded-xl border border-line bg-subtle/70 px-4 py-3 md:col-span-2">
          <Label htmlFor="requireQrForEntry" className="text-sm font-medium">
            Require QR admission
          </Label>
          <input
            id="requireQrForEntry"
            type="checkbox"
            checked={formData.requireQrForEntry}
            disabled={attendanceLocked}
            onChange={(e) =>
              setFormData((prev) => ({
                ...prev,
                requireQrForEntry: e.target.checked,
              }))
            }
          />
        </div>
        {attendanceLocked && (
          <p className="text-xs text-mute">
            Attendance requirement is locked because at least one ticket has already been sold.
          </p>
        )}
      </div>

      {/* Buttons */}
      <div className="flex gap-2 pt-2">
        {!defaultTicketType && (
          <Button
            type="button"
            onClick={handleBackToType}
            variant="outline"
            className="flex-1"
          >
            <ArrowLeft data-icon="inline-start" />
            Back
          </Button>
        )}
        <Button
          type="submit"
          className={defaultTicketType ? "w-full" : "flex-1"}
          disabled={pending || checking}
        >
          {pending ? (
            <>
              <Loader2 data-icon="inline-start" className="animate-spin" />
              Saving…
            </>
          ) : (
            <>
              <CheckCircle data-icon="inline-start" />
              {submitLabel}
            </>
          )}
        </Button>
      </div>
      </div>

      <aside className="hidden @5xl:block rounded-2xl border border-line/70 bg-subtle/60 p-5 md:p-6 h-fit">
        <div className="flex items-center justify-between gap-2">
          <p className="text-[11px] uppercase tracking-[0.1em] font-semibold text-mute">Live preview</p>
          <span className="text-xs text-mute font-mono">Draft</span>
        </div>

        <div className="mt-3 rounded-xl border border-line bg-card p-4 flex flex-col gap-2">
          <p className="text-sm font-semibold text-ink">
            {formData.eventTitle || formData.title || "Untitled event"}
          </p>
          <p className="text-xs text-mute">
            {ticketType === "GA" ? "General admission" : "Reserved seating"} ·{" "}
            {(formData.price && Number(formData.price) > 0) ? `$${Number(formData.price).toFixed(2)}` : "Set price"}
          </p>
          <div className="flex gap-2 flex-wrap">
            <span className="inline-flex h-6 items-center rounded-full border border-line bg-bg px-2 text-[11px] text-mute">
              {standing ? (standingLimit ? `Max ${standingLimit} GA/buyer` : "GA places") : formData.maxPerUser ? `Max ${formData.maxPerUser}/buyer` : "Set buyer limit"}
            </span>
            <span className="inline-flex h-6 items-center rounded-full border border-line bg-bg px-2 text-[11px] text-mute">
              {formData.startsAt ? "Date set" : "Choose event date"}
            </span>
          </div>
        </div>

        <div className="mt-4 rounded-xl border border-line bg-card p-4">
          <p className="text-[11px] uppercase tracking-[0.08em] font-semibold text-mute mb-2">Checklist</p>
          <div className="flex flex-col gap-1.5 text-sm">
            <p className={cn(formData.title ? "text-ink" : "text-mute")}>Ticket type</p>
            <p className={cn(formData.title ? "text-ink" : "text-mute")}>Ticket details</p>
            <p className={cn(formData.startsAt ? "text-ink" : "text-mute")}>Date & venue</p>
            <p className={cn(formData.eventDescription ? "text-ink" : "text-mute")}>Description</p>
            <p className={cn(usePlan ? "text-ink" : "text-mute")}>Seating plan</p>
          </div>
        </div>
      </aside>
    </form>
  );
}
