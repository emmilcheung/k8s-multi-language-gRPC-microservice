import { loadSeatNames, passesBySeat } from "@/lib/seat-names";
import { cookies } from "next/headers";
import { notFound, redirect } from "next/navigation";
import Link from "next/link";
import { ArrowLeft } from "lucide-react";
import {
  canTransfer,
  loadHeldPasses,
  loadOrder,
  orderedPassCount,
  passesStillIssuing,
  passName,
  sameId,
  type HeldPass,
} from "@/lib/admission-passes";
import { buttonVariants } from "@/components/ui/button-variants";
import { Badge } from "@/components/ui/badge";
import { cn } from "@/lib/utils";
import { AutoRefresh } from "@/components/passes/auto-refresh";
import { PassNotice } from "@/components/passes/pass-notice";
import { supportContact } from "@/components/support-contact";
import { TransferForm } from "./_components/transfer-form";

interface Props {
  params: Promise<{ orderId: string }>;
  searchParams: Promise<{ pass?: string }>;
}

function blockedReason(held: HeldPass): string | undefined {
  if (held.pass.status === "USED") return "This pass has already been used, so it cannot be sent.";
  if (held.pass.status !== "ISSUED") return "This pass is no longer valid, so it cannot be sent.";
  if (!canTransfer(held)) return "Transfer pending recipient acceptance.";
  return undefined;
}

export default async function TransferPage({ params, searchParams }: Props) {
  const { orderId } = await params;
  const { pass: requestedPassId } = await searchParams;
  const contact = supportContact();
  const cookieStore = await cookies();
  if (!cookieStore.get("token")?.value) {
    redirect("/auth/signin");
  }

  const failed = (
    <PassNotice
      title="We couldn't load your tickets"
      message="This is a problem reaching our service, not with your order. Nothing has been sent."
      retryHref={`/orders/${encodeURIComponent(orderId)}/transfer`}
      orderId={orderId}
    />
  );
  const lookup = await loadOrder(orderId);
  if (lookup.kind === "not-found") notFound();
  if (lookup.kind === "forbidden") {
    return (
      <PassNotice
        title="You don't have access to this order"
        message="This order belongs to a different account. Sign in with the account that bought it."
      />
    );
  }
  if (lookup.kind === "failed") return failed;
  const { order } = lookup;

  const held = await loadHeldPasses(order.ticket.id, order.id, cookieStore.toString());
  if (!held) return failed;

  if (order.status === "cancelled") {
    return (
      <PassNotice
        title="This order was cancelled"
        message="Its tickets cannot be sent."
        orderId={order.id}
      />
    );
  }

  const stillIssuing = passesStillIssuing(order, held);
  const comingMessage = `${stillIssuing} more ${stillIssuing === 1 ? "ticket is" : "tickets are"} being prepared.`;

  if (held.passes.length === 0) {
    if (order.status === "refunded") {
      return (
        <PassNotice
          title="This order was refunded"
          message="There are no tickets to send for this order."
          orderId={order.id}
        />
      );
    }
    if (held.notHeld && stillIssuing > 0) {
      return (
        <PassNotice
          title="Payment received — preparing your tickets"
          message={`The tickets issued so far are no longer in your account. ${comingMessage} This page updates by itself.`}
          orderId={order.id}
        >
          <AutoRefresh orderId={order.id} contact={contact} />
        </PassNotice>
      );
    }
    if (held.notHeld) {
      return (
        <PassNotice
          title="No passes left to send"
          message="None of this order's passes are in your account."
          orderId={order.id}
        />
      );
    }
    if (order.status !== "complete") {
      return (
        <PassNotice
          title="No tickets to send yet"
          message="Tickets can be sent once the order is paid and they have been issued."
          orderId={order.id}
        />
      );
    }
    return (
      <PassNotice
        title="Payment received — preparing your tickets"
        message="You can send a ticket as soon as it is issued. This page updates by itself."
        orderId={order.id}
      >
        <AutoRefresh orderId={order.id} contact={contact} />
      </PassNotice>
    );
  }

  // A pass named in the address is that pass or none. Without one, a pass is
  // picked only for a single-ticket order: otherwise the one left in the list
  // may not be the one the user means.
  const requested = held.passes.find((entry) => sameId(entry.pass.id, requestedPassId));
  const selected = requestedPassId
    ? requested
    : orderedPassCount(order) === 1 && held.passes.length === 1
      ? held.passes[0]
      : undefined;
  const requestedGone = Boolean(requestedPassId) && !requested;
  const nameFor = order.seats?.length
    ? await loadSeatNames(order.ticket.id, order.seats, cookieStore.toString())
    : null;
  const selectedSeat = nameFor?.(selected?.seatId);

  return (
    <div className="mx-auto flex max-w-6xl flex-col gap-6">
      <Link href={`/orders/${order.id}`} className={cn(buttonVariants({ variant: "ghost", size: "sm" }), "gap-1.5 self-start -ml-2")}>
        <ArrowLeft className="size-3.5" />
        Back to order
      </Link>

      <div className="rounded-xl border border-line bg-card p-5">
        <h1 className="text-2xl font-semibold tracking-tight text-ink">Transfer pass</h1>
        <p className="mt-2 text-sm text-mute">Send one pass to a friend by entering their email.</p>
      </div>

      {stillIssuing > 0 ? (
        <div className="flex flex-col gap-2 rounded-xl border border-line bg-subtle px-3 py-3">
          <p className="text-sm text-ink">Payment received — {comingMessage}</p>
          <AutoRefresh orderId={order.id} contact={contact} />
        </div>
      ) : null}

      {requestedGone ? (
        <p role="alert" className="rounded-xl border border-line bg-subtle px-3 py-3 text-sm text-ink">
          The pass you asked for is no longer in your account. Nothing has been selected for you.
        </p>
      ) : null}

      <div className="grid gap-5 lg:grid-cols-[1.4fr_1fr]">
        <div className="flex flex-col gap-4">
          <section className="rounded-xl border border-line bg-card">
            <div className="border-b border-line px-5 py-3">
              <h2 className="text-sm font-semibold text-ink">Which pass are you sending?</h2>
            </div>
            <ul className="flex flex-col gap-2 px-5 py-4">
              {passesBySeat(held.passes, nameFor).map((entry) => {
                const isSelected = entry.pass.id === selected?.pass.id;
                const seat = nameFor?.(entry.seatId);
                return (
                  <li key={entry.pass.id}>
                    <Link
                      href={`/orders/${order.id}/transfer?pass=${entry.pass.id}`}
                      aria-current={isSelected ? "true" : undefined}
                      className={cn(
                        "flex items-center gap-3 rounded-lg border px-3 py-2.5",
                        isSelected ? "border-accent/30 bg-accent-soft" : "border-line"
                      )}
                    >
                      <span className="inline-flex size-9 items-center justify-center rounded-md border border-line bg-subtle font-mono text-xs font-semibold text-ink">
                        P{String(entry.number).padStart(2, "0")}
                      </span>
                      <span className="min-w-0 flex-1">
                        <span className="block text-sm font-medium text-ink">
                          {passName(entry)}
                          {seat ? ` · ${seat.name}` : ""}
                        </span>
                        <span className="block text-xs text-mute">
                          Code ending {entry.pass.id.slice(-4)}
                          {entry.pass.transferState === "PENDING" ? " · Transfer pending" : ""}
                        </span>
                      </span>
                      <Badge tone={isSelected ? "accent" : entry.pass.status === "ISSUED" ? "ok" : "warn"}>
                        {isSelected ? "selected" : entry.pass.status}
                      </Badge>
                    </Link>
                  </li>
                );
              })}
            </ul>
          </section>

          <section className="rounded-xl border border-line bg-card p-5">
            {selected ? (
              <TransferForm
                key={selected.pass.id}
                orderId={order.id}
                credentialId={selected.pass.id}
                blockedReason={blockedReason(selected)}
              />
            ) : (
              <p className="text-sm text-mute">Choose the pass you want to send.</p>
            )}
          </section>
        </div>

        <aside className="flex h-fit flex-col gap-3 rounded-xl border border-line bg-card p-5 lg:sticky lg:top-20">
          <h2 className="text-sm font-semibold text-ink">They&apos;ll receive</h2>
          <div className="rounded-lg border border-line bg-subtle p-3">
            <p className="text-sm font-medium text-ink">{order.ticket.title}</p>
            <p className="mt-1 text-xs text-mute">
              {selected
                ? `${passName(selected)}${selectedSeat ? ` · ${selectedSeat.name}` : ""} · 1 admission`
                : "1 admission"}
            </p>
          </div>
          <div className="rounded-lg border border-line px-3 py-2.5 text-xs text-mute">
            Transfer can be recalled before check-in. The recipient gets a claim link by email.
          </div>
        </aside>
      </div>
    </div>
  );
}
