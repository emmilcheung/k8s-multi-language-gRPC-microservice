import { cookies } from "next/headers";
import Link from "next/link";
import { notFound, redirect } from "next/navigation";
import { ArrowLeft } from "lucide-react";
import QRCode from "qrcode";
import { executeQuery } from "@/lib/graphql/execute";
import { TicketDetailDocument } from "@/lib/graphql/generated";
import {
  canTransfer,
  loadHeldPasses,
  loadOrder,
  orderedPassCount,
  passesStillIssuing,
  passName,
  sameId,
  seatParts,
} from "@/lib/admission-passes";
import { loadSeatNames, passesBySeat } from "@/lib/seat-names";
import { PassCard } from "@/components/system";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent } from "@/components/ui/card";
import { buttonVariants } from "@/components/ui/button-variants";
import { cn } from "@/lib/utils";
import type { AdmissionPass } from "@/lib/types";
import { PassWakeLock } from "@/components/pass-wake-lock";
import { AutoRefresh } from "@/components/passes/auto-refresh";
import { PassNotice } from "@/components/passes/pass-notice";
import { SupportLink, supportContact } from "@/components/support-contact";

interface Props {
  params: Promise<{ ticketId: string }>;
  searchParams: Promise<{ orderId?: string; pass?: string }>;
}

function formatEventDateLabel(value?: string) {
  if (!value) return "Event date TBD";

  return new Intl.DateTimeFormat("en-US", {
    weekday: "short",
    month: "short",
    day: "numeric",
    hour: "numeric",
    minute: "2-digit",
  }).format(new Date(value));
}

function formatShortDate(value?: string) {
  if (!value) return "—";

  return new Intl.DateTimeFormat("en-US", {
    month: "short",
    day: "numeric",
    year: "numeric",
  }).format(new Date(value));
}

function statusTone(status: AdmissionPass["status"]) {
  switch (status) {
    case "ISSUED":
      return "ok";
    case "USED":
      return "warn";
    case "REVOKED":
    case "EXPIRED":
      return "bad";
  }
}

export default async function AdmissionPage({ params, searchParams }: Props) {
  const { ticketId } = await params;
  const { orderId, pass: requestedPassId } = await searchParams;

  const contact = supportContact();
  const cookieStore = await cookies();
  if (!cookieStore.get("token")?.value) {
    redirect("/auth/signin");
  }
  const cookie = cookieStore.toString();

  const [held, orderLookup] = await Promise.all([
    loadHeldPasses(ticketId, orderId ?? null, cookie),
    orderId ? loadOrder(orderId) : null,
  ]);
  const query = orderId ? `?orderId=${encodeURIComponent(orderId)}` : "";
  const failed = (
    <PassNotice
      title="We couldn't load your tickets"
      message="This is a problem reaching our service, not with your order. Nothing has been lost."
      retryHref={`/tickets/${ticketId}/admission${query}`}
      orderId={orderId}
    />
  );
  if (!held) return failed;

  const order =
    orderLookup?.kind === "ok" && sameId(orderLookup.order.ticket.id, ticketId) ? orderLookup.order : null;

  const stillIssuing = passesStillIssuing(order, held);
  const passHref = (passId: string) =>
    `/tickets/${ticketId}/admission?${new URLSearchParams({
      ...(orderId ? { orderId } : {}),
      pass: passId,
    })}`;

  if (held.passes.length === 0) {
    if (!orderId && requestedPassId) {
      return (
        <PassNotice
          title="That pass is no longer in your account"
          message="A pass you send to someone else moves to their account."
        />
      );
    }
    if (!orderId || !orderLookup) notFound();
    if (orderLookup.kind === "not-found") notFound();
    if (orderLookup.kind === "forbidden") {
      return (
        <PassNotice
          title="You don't have access to these tickets"
          message="This order belongs to a different account. Sign in with the account that bought it."
        />
      );
    }
    if (orderLookup.kind === "failed") return failed;
    if (!order) notFound();
    if (order.status === "refunded") {
      return (
        <PassNotice
          title="This order was refunded"
          message="There are no passes to show for this order."
          orderId={order.id}
        />
      );
    }
    if (order.status === "cancelled") {
      return (
        <PassNotice
          title="This order was cancelled"
          message="No tickets were issued for it."
          orderId={order.id}
        />
      );
    }
    if (held.notHeld && stillIssuing > 0) {
      return (
        <PassNotice
          title="Payment received — preparing your tickets"
          message={`The tickets issued so far are no longer in your account. ${stillIssuing} more ${stillIssuing === 1 ? "ticket is" : "tickets are"} being prepared, and this page updates by itself.`}
          orderId={order.id}
        >
          <AutoRefresh orderId={order.id} contact={contact} />
        </PassNotice>
      );
    }
    if (held.notHeld) {
      return (
        <PassNotice
          title="No passes in your account for this order"
          message="Passes you send to someone else move to their account."
          orderId={order.id}
        >
          <p className="max-w-xl text-sm leading-6 text-mute">
            If you have not sent any,{" "}
            {contact ? (
              <>
                contact support at <SupportLink contact={contact} /> and quote order
              </>
            ) : (
              "keep your order number:"
            )}{" "}
            <span className="break-words font-mono">{order.id}</span>.
          </p>
        </PassNotice>
      );
    }
    const paid = order.status === "complete";
    return (
      <PassNotice
        title={paid ? "Payment received — preparing your tickets" : "Waiting for payment to be confirmed"}
        message={
          paid
            ? "Your tickets are being issued. This usually takes a few seconds and this page updates by itself."
            : "Tickets are issued once the order is paid. If you have just paid, do not pay again."
        }
        orderId={order.id}
      >
        <AutoRefresh orderId={order.id} contact={contact} />
      </PassNotice>
    );
  }

  // A pass named in the address is that pass or none: another code shown in its
  // place could be handed to the wrong person or used up by mistake.
  const requested = held.passes.find((entry) => sameId(entry.pass.id, requestedPassId));
  const seatNamesFor = (id: string) => held.passes.some((entry) => entry.seatId)
    ? loadSeatNames(id, order?.seats, cookie)
    : null;
  if (requestedPassId && !requested) {
    const nameFor = await seatNamesFor(held.passes[0].pass.ticketId);
    return (
      <PassNotice
        title="That pass is no longer in your account"
        message="Choose which of your passes to open."
        orderId={order?.id}
      >
        <ul className="flex flex-col gap-2">
          {passesBySeat(held.passes, nameFor).map((entry) => (
            <li key={entry.pass.id}>
              <Link href={passHref(entry.pass.id)} className={buttonVariants({ variant: "outline", size: "sm" })}>
                Show {passName(entry)}
              </Link>
            </li>
          ))}
        </ul>
        {stillIssuing > 0 && order ? (
          <>
            <p className="text-sm text-ink">
              Payment received — {stillIssuing} more {stillIssuing === 1 ? "ticket is" : "tickets are"} being
              prepared.
            </p>
            <AutoRefresh orderId={order.id} contact={contact} />
          </>
        ) : null}
      </PassNotice>
    );
  }

  // Without one, open the first pass still to be used.
  const selected =
    requested ??
    held.passes.find((entry) => entry.pass.status === "ISSUED") ??
    held.passes[0]!;
  const raw = selected.pass;
  const pass: AdmissionPass = {
    id: raw.id,
    ticketId: raw.ticketId,
    orderId: raw.orderId,
    eventId: raw.eventId,
    status: raw.status,
    transferState: raw.transferState,
    issuedAt: raw.issuedAt,
    usedAt: raw.usedAt ?? undefined,
    qrToken: raw.qrToken ?? undefined,
  };

  const [ticketData, nameFor] = await Promise.all([
    executeQuery(TicketDetailDocument, { id: pass.ticketId }, { cookie }).catch(() => null),
    seatNamesFor(pass.ticketId),
  ]);

  const ticket = ticketData?.ticket;
  // Without the order (a pass sent to this account) only the passes held are known.
  const orderTotal = order ? Math.max(orderedPassCount(order), held.issuedCount) : undefined;
  const severalOrders = new Set(held.passes.map((entry) => entry.pass.orderId)).size > 1;
  const eventTitle = ticket?.event?.title || ticket?.title || "Admission Pass";
  const venueName = ticket?.event?.venueName ?? "Venue details coming soon";
  const eventDescription = ticket?.event?.description ?? "Mobile entry";
  const eventDateLabel = formatEventDateLabel(ticket?.event?.startsAt);
  const orderLabel = pass.orderId.slice(0, 8).toUpperCase();
  const isSeated = Boolean(selected.seatId) || Boolean(ticket?.ticketType?.startsWith("SEATED"));
  const selectedSeat = nameFor?.(selected.seatId);
  const [rowLabel, seatNumber] = seatParts(selectedSeat?.label);

  const qrDataUrl = pass.qrToken
    ? `data:image/svg+xml;utf8,${encodeURIComponent(
        await QRCode.toString(pass.qrToken, { type: "svg", margin: 1, width: 320 })
      )}`
    : null;

  return (
    <div className="mx-auto flex max-w-6xl flex-col gap-6">
      <PassWakeLock />
      {/* Browsers cannot set hardware brightness; keep pass contrast high via card styles only. */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <Link
          href={`/tickets/${pass.ticketId}`}
          className={cn(
            buttonVariants({ variant: "ghost", size: "sm" }),
            "gap-1.5 text-mute hover:text-ink self-start -ml-2 text-xs"
          )}
        >
          <ArrowLeft className="size-3.5" />
          Back to ticket
        </Link>

        <div className="flex flex-col items-end gap-2">
          <div className="flex flex-wrap items-center gap-2">
            <a
              href={qrDataUrl ?? undefined}
              download={qrDataUrl ? `pass-${pass.id}.svg` : undefined}
              aria-disabled={!qrDataUrl}
              className={cn(
                buttonVariants({ variant: "outline", size: "sm" }),
                !qrDataUrl && "pointer-events-none opacity-50"
              )}
            >
              Download
            </a>
            <button
              type="button"
              disabled
              title="Native wallet passes ship with Phase 7 backend"
              className={cn(
                buttonVariants({ variant: "outline", size: "sm" }),
                "opacity-50 cursor-not-allowed"
              )}
            >
              Add to Apple Wallet (coming soon)
            </button>
          </div>
          <p className="text-right text-xs text-mute">
            Wallet provisioning lands with the Phase 7 transfer backend.
          </p>
        </div>
      </div>

      <div className="grid gap-6 lg:grid-cols-[440px_minmax(0,1fr)] lg:items-start">
        <PassCard
          className="mx-auto w-full max-w-[440px]"
          pass={pass}
          qrDataUrl={qrDataUrl}
          eventDateLabel={eventDateLabel}
          title={eventTitle}
          subtitle={`${eventDescription} · ${venueName}`}
          standingPass={selectedSeat?.standing ? (orderTotal ? `Pass ${selected.number} of ${orderTotal}` : passName(selected)) : undefined}
          sectionLabel={selectedSeat?.standing ? selectedSeat.name : isSeated ? selectedSeat?.section ?? "Seated ticket" : "General admission"}
          rowLabel={isSeated ? rowLabel : "GA"}
          seatLabel={isSeated ? seatNumber : String(selected.number)}
          credentialLabel={`cred · ${pass.id.slice(0, 4)} · ${pass.id.slice(-4)}`}
          refreshLabel={pass.usedAt ? `used · ${formatShortDate(pass.usedAt)}` : "live · refresh on open"}
        />

        <div className="flex flex-col gap-4">
          <div className="flex flex-col gap-2">
            <p className="text-[11px] font-semibold uppercase tracking-[0.18em] text-mute">
              {eventDateLabel} · {venueName}
            </p>
            <h1 className="text-4xl font-semibold tracking-[-0.03em] text-ink">{eventTitle}</h1>
            <p className="text-base text-mute">
              {eventDescription} · {ticket?.event?.venueAddress ?? "Show this code at the gate"}
            </p>
          </div>

          <Card>
            <CardContent className="grid gap-px p-0 sm:grid-cols-2">
              {[
                ["Venue", venueName],
                ["Event date", eventDateLabel],
                ["Order", orderLabel],
                ["Issued", formatShortDate(pass.issuedAt)],
                ["Status", pass.status],
                ["Pass", orderTotal ? `${selected.number} of ${orderTotal}` : String(selected.number)],
              ].map(([label, value], index) => (
                <div
                  key={label}
                  className={cn(
                    "flex min-h-20 flex-col gap-1 px-4 py-3",
                    index % 2 === 0 && "sm:border-r sm:border-line",
                    index < 4 && "border-b border-line"
                  )}
                >
                  <span className="text-[11px] font-semibold uppercase tracking-[0.14em] text-mute">{label}</span>
                  <span className={cn("text-sm font-medium text-ink", label !== "Venue" && "font-mono tabular-nums")}>
                    {value}
                  </span>
                </div>
              ))}
            </CardContent>
          </Card>

          <Card>
            <CardContent className="flex flex-col gap-4 pt-4">
              <div>
                <h2 className="text-base font-semibold text-ink">
                  {held.passes.length === 1 ? "You hold 1 pass" : `You hold ${held.passes.length} passes`}
                </h2>
                <p className="text-sm text-mute">
                  Each pass has its own code and admits one person. Open the one you want to show or send.
                </p>
              </div>

              {stillIssuing > 0 && order ? (
                <div className="flex flex-col gap-2 rounded-xl border border-line bg-subtle px-3 py-3">
                  <p className="text-sm text-ink">
                    Payment received — {stillIssuing} more {stillIssuing === 1 ? "ticket is" : "tickets are"} being
                    prepared.
                  </p>
                  <AutoRefresh orderId={order.id} contact={contact} />
                </div>
              ) : null}

              <ul className="flex flex-col gap-2">
                {passesBySeat(held.passes, nameFor).map((entry) => {
                  const name = passName(entry);
                  const isOpen = entry.pass.id === selected.pass.id;
                  const seat = nameFor?.(entry.seatId);
                  return (
                    <li
                      key={entry.pass.id}
                      className={cn(
                        "flex items-center gap-3 rounded-xl border border-line px-3 py-3",
                        isOpen && "bg-accent-soft/40"
                      )}
                    >
                      <div className="flex size-10 items-center justify-center rounded-lg border border-line bg-subtle font-mono text-xs font-semibold tabular-nums text-ink">
                        {String(entry.number).padStart(2, "0")}
                      </div>
                      <div className="min-w-0 flex-1">
                        <p className="text-sm font-medium text-ink">
                          {name}
                          {seat ? ` · ${seat.name}` : ""}
                        </p>
                        <p className="text-xs text-mute">
                          {severalOrders ? `Order ${entry.pass.orderId.slice(0, 8).toUpperCase()} · ` : ""}
                          {entry.pass.transferState === "PENDING"
                            ? "Transfer pending recipient acceptance."
                            : isOpen
                              ? "Shown on this page"
                              : `Code ending ${entry.pass.id.slice(-4)}`}
                        </p>
                      </div>
                      <Badge tone={statusTone(entry.pass.status)} dot>
                        {entry.pass.status}
                      </Badge>
                      <Link
                        href={passHref(entry.pass.id)}
                        aria-current={isOpen ? "true" : undefined}
                        aria-label={`Show ${name}`}
                        className={cn(buttonVariants({ variant: "ghost", size: "sm" }), "text-ink")}
                      >
                        Show
                      </Link>
                      {order && entry.pass.orderId === order.id && canTransfer(entry) ? (
                        <Link
                          href={`/orders/${order.id}/transfer?pass=${entry.pass.id}`}
                          aria-label={`Transfer ${name}`}
                          className={cn(buttonVariants({ variant: "ghost", size: "sm" }), "text-ink")}
                        >
                          Transfer
                        </Link>
                      ) : null}
                    </li>
                  );
                })}
              </ul>
            </CardContent>
          </Card>
        </div>
      </div>
    </div>
  );
}
