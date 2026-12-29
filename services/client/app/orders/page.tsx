import { cookies } from "next/headers";
import { redirect } from "next/navigation";
import { OrdersPageDocument, TicketDetailDocument, SavedEventsDocument, ZoneBalancesDocument } from "@/lib/graphql/generated";
import { executeQuery } from "@/lib/graphql/execute";
import { eventOffer, linkedPlanId, saleState } from "@/lib/listing-price";
import { coerceOrderStatus } from "@/lib/order-status";
import { withTimeLimit } from "@/lib/time-limit";
import { OrdersOverview, type OrdersOverviewOrder, type SavedEventItem } from "@/components/orders/orders-overview";

export const metadata = { title: "My Orders — Marquee" };

async function getOrders(cookieHeader: string): Promise<OrdersOverviewOrder[]> {
  try {
    const data = await executeQuery(OrdersPageDocument, {}, { cookie: cookieHeader });
    const ticketIds = [...new Set(data.orders.map((order) => order.ticket.id))];
    const ticketDetails = new Map(
      await Promise.all(
        ticketIds.map(async (ticketId) => {
          try {
            const detail = await executeQuery(TicketDetailDocument, { id: ticketId }, { cookie: cookieHeader });
            return [ticketId, detail.ticket ?? null] as const;
          } catch {
            return [ticketId, null] as const;
          }
        })
      )
    );

    return data.orders.map((order): OrdersOverviewOrder => {
      const ticketDetail = ticketDetails.get(order.ticket.id);
      return {
        id: order.id,
        userId: order.userId,
        status: coerceOrderStatus(order.status),
        quantity: order.quantity,
        expiresAt: order.expiresAt ?? "",
        ticket: {
          id: order.ticket.id,
          title: order.ticket.title,
          price: order.ticket.price,
        },
        // Prices as this order was made. The one above is of one ticket, or of the cheapest seat.
        seats: order.seats,
        total: order.total,
        event: ticketDetail?.event
          ? {
              title: ticketDetail.event.title,
              startsAt: ticketDetail.event.startsAt,
              venueName: ticketDetail.event.venueName ?? undefined,
              venueAddress: ticketDetail.event.venueAddress ?? undefined,
            }
          : undefined,
        seatingPlanId: ticketDetail?.seatingPlan?.id ?? null,
        version: 0,
      };
    });
  } catch {
    return [];
  }
}

const PLAN_LOOKUP_MS = 2_500;

/** Price and state as on the event's page. Either is null when it could not be read. */
async function savedOffer(cookie: string, event: { priceDecimal: string; available: number }) {
  const { priceDecimal: storedPrice, available: stock } = event;
  try {
    const planId = linkedPlanId(event);
    if (!planId) return { priceDecimal: storedPrice, status: saleState(stock) };
    const { seatingPlan } = await withTimeLimit(PLAN_LOOKUP_MS, signal =>
      executeQuery(ZoneBalancesDocument, { id: planId }, { cookie, signal }));
    const { price, varies, available, paused } = eventOffer(seatingPlan, storedPrice);
    return { priceDecimal: price, startingPrice: varies, status: saleState(available, paused) };
  } catch {
    return { priceDecimal: null, status: null };
  }
}

async function getSavedEvents(cookieHeader: string): Promise<SavedEventItem[]> {
  try {
    const data = await executeQuery(SavedEventsDocument, { first: 50 }, { cookie: cookieHeader });
    return await Promise.all(data.savedEvents.edges.map(async (edge) => ({
      id: edge.node.id,
      title: edge.node.event?.title || edge.node.title,
      ...(await savedOffer(cookieHeader, edge.node)),
      startsAt: edge.node.event?.startsAt,
      imageUrl: edge.node.event?.imageUrl ?? undefined,
      venueName: edge.node.event?.venueName ?? undefined,
      venueAddress: edge.node.event?.venueAddress ?? undefined,
    })));
  } catch {
    return [];
  }
}

export default async function OrdersPage() {
  const cookieStore = await cookies();
  if (!cookieStore.get("token")?.value) {
    redirect("/auth/signin");
  }

  const cookieHeader = cookieStore.toString();
  const [orders, savedEvents] = await Promise.all([
    getOrders(cookieHeader),
    getSavedEvents(cookieHeader),
  ]);

  return <OrdersOverview orders={orders} savedEvents={savedEvents} />;
}
