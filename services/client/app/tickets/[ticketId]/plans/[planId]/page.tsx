import { DraftEditor } from "@/components/draft-editor";
// app/tickets/[ticketId]/plans/[planId]/page.tsx — Ticket-scoped plan detail page.

export const dynamic = "force-dynamic";

import { cookies } from "next/headers";
import { redirect, notFound } from "next/navigation";
import { ApiError, serverApi } from "@/lib/api";
import { fetchPriceTiers } from "@/app/actions/venues";
import { replaceInactivePlan } from "@/app/actions/tickets";
import { DeactivatePlanButton } from "@/components/deactivate-plan-button";
import { ReplacePlanButton } from "@/components/replace-plan-button";
import type { SeatingPlan, Section, PriceTier } from "@/lib/types";

interface Props {
  params: Promise<{ ticketId: string; planId: string }>;
}

const TICKET_PLAN_LOAD_RETRY_DELAYS_MS = [250, 500, 750, 1000, 1250, 1500];

async function loadTicketAndPlan(ticketId: string, planId: string) {
  let lastError: unknown;

  for (
    let attempt = 0;
    attempt <= TICKET_PLAN_LOAD_RETRY_DELAYS_MS.length;
    attempt += 1
  ) {
    try {
      const [plan, sectionsData] = await Promise.all([
        serverApi<SeatingPlan>(`/api/seating-plans/${planId}`),
        serverApi<{ sections: Section[] }>(
          `/api/seating-plans/${planId}/sections`,
        ),
      ]);
      const tiers =
        plan.status === "draft" ? [] : await fetchPriceTiers(planId);
      return { plan, sectionsData, tiers };
    } catch (error) {
      lastError = error;
      const status = error instanceof ApiError ? error.status : null;
      const shouldRetry =
        status === 404 ||
        (status !== null && status >= 500) ||
        !(error instanceof ApiError);
      if (!shouldRetry || attempt === TICKET_PLAN_LOAD_RETRY_DELAYS_MS.length) {
        throw error;
      }
      await new Promise((resolve) =>
        setTimeout(resolve, TICKET_PLAN_LOAD_RETRY_DELAYS_MS[attempt]),
      );
    }
  }

  throw lastError ?? new Error("Failed to load ticket plan.");
}

export default async function TicketPlanDetailPage({ params }: Props) {
  const cookieStore = await cookies();
  const token = cookieStore.get("token")?.value;
  if (!token) redirect("/auth/signin");

  const { ticketId, planId } = await params;

  let plan: SeatingPlan;
  let sectionsData: { sections: Section[] };
  let tiers: PriceTier[] = [];
  try {
    ({ plan, sectionsData, tiers } = await loadTicketAndPlan(ticketId, planId));
  } catch (error) {
    if (!(error instanceof ApiError) || error.status !== 404) {
      throw error;
    }
    notFound();
  }

  // Verify the plan belongs to this ticket
  if (plan.ticketId !== ticketId) {
    notFound();
  }

  const sections = sectionsData?.sections ?? [];

  return (
    <DraftEditor
      key={planId + plan.status}
      plan={plan}
      sections={sections}
      lifecycle={
        <>
          {plan.status === "active" && <DeactivatePlanButton planId={planId} />}
          {plan.status === "inactive" && (
            <ReplacePlanButton
              action={replaceInactivePlan.bind(null, ticketId, planId)}
            />
          )}
        </>
      }
    >
      {/* Price tiers */}
      {tiers.length > 0 && (
        <div className="flex flex-col gap-4">
          <div>
            <h2 className="text-xl font-semibold">Price Tiers</h2>
            <p className="text-sm text-mute mt-0.5">
              Available pricing levels for sections.
            </p>
          </div>

          <div className="grid gap-3 md:grid-cols-2">
            {tiers.map((tier) => (
              <div
                key={tier.id}
                className="rounded-2xl border border-line/70 bg-card/90 p-4 flex items-center justify-between"
              >
                <div>
                  <p className="font-medium">{tier.name}</p>
                </div>
                <p className="text-sm font-semibold">
                  ${parseFloat(tier.price).toFixed(2)}
                </p>
              </div>
            ))}
          </div>
        </div>
      )}
    </DraftEditor>
  );
}
