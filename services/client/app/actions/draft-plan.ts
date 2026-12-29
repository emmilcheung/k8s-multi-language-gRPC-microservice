"use server";
import { isDeepStrictEqual } from "node:util";
import { changesTo, layout, reconcile, reordered } from "@/lib/draft-recovery";
import { ApiError, serverApi } from "@/lib/api";
import { restore, type Snapshot, type Zone, type Mode } from "@/lib/draft-plan";
import type { SeatingPlan, Section } from "@/lib/types";

import { skippedMessage, type SeatResult } from "@/lib/zone-seats";

type Missing = { id: string; name: string };
const conflict =
  "This plan changed or a zone has reservations. Copy your edits and reload to review the latest plan.";

export async function isPlanActive(planId: string) {
  const plan = await serverApi<SeatingPlan>(
    "/api/seating-plans/" + encodeURIComponent(planId),
  );
  return plan.status === "active";
}

// Each successful write advances the baseline. A later failure must leave new
// IDs available for retry, especially when the final layout request fails.
export async function saveDraft(
  saved: Snapshot,
  draft: Zone[],
  mode: Mode,
  activate: boolean,
) {
  // React may reuse input references in action responses. Return a fresh array
  // so assigned section IDs always reach the next save.
  let zones = [...draft];
  const base = "/api/seating-plans/" + encodeURIComponent(saved.plan.id);
  const list = base + "/sections";
  let sections = [...saved.sections];
  let plan = saved.plan;
  let pending = saved.pending;
  let write: string | undefined;
  let reorder = false;
  let target = "";
  const notices: string[] = [];
  function result(error = "", missing: Missing[] = []) {
    const baseline: Snapshot = { plan, sections, pending };
    return {
      saved: baseline,
      zones,
      error,
      missing,
      ...(notices.length ? { notice: notices.join(" ") } : {}),
    };
  }
  try {
    const [current, data] = await Promise.all([
      serverApi<SeatingPlan>(base),
      serverApi<{ sections: Section[] }>(list),
    ]);
    if (activate && current.status === "active") return result();
    const recovered = reconcile(
      saved,
      { plan: current, sections: data.sections },
      draft,
    );
    if (!recovered) return result(conflict);
    zones = recovered;
    sections = [...data.sections];
    plan = current;
    pending = undefined;
    const published = current.status !== "draft";
    if (published) {
      if (mode !== (current.pricingMode ?? "single"))
        return result("Pricing is fixed after activation.");
      for (const zone of zones) {
        const old = sections.find((s) => s.id === zone.id);
        const changes = changesTo(old, zone);
        if (
          !old &&
          mode === "section" && !zone.price
        )
          return result(
            "Enter a price for each new zone.",
          );
        if (old && ("type" in changes || "price" in changes))
          return result("Zone types and prices are fixed after activation.");
      }
    }
    if ((mode === "seat" || (mode === "section" && plan.assignmentMode !== "auto")) && zones.some((z) => z.type === "ga"))
      return result("Choose one event price for standing zones.");
    if (activate) {
      await serverApi(base + "/activate", { method: "POST" });
      return result();
    }
    reorder = reordered(sections, zones);
    for (const [index, z] of zones.entries()) {
      target = z.name;
      const i = sections.findIndex((s) => s.id === z.id);
      const old = sections[i];
      const changes = changesTo(old, z, reorder ? index : undefined);
      if (!Object.keys(changes).length) continue;
      // Copies may include unsaved edits or have a deleted source. Create from
      // their complete draft values so a copied price is always independent.
      write = z.id;
      const { skipped = [], ...updated } = await serverApi<
        Section & { skipped?: SeatResult[] }
      >(old ? list + "/" + encodeURIComponent(old.id) : list, {
        method: old ? "PATCH" : "POST",
        body: JSON.stringify(changes),
      });
      if (
        published &&
        old &&
        (z.rowCount < old.rowCount || z.columnCount < old.columnCount)
      )
        notices.push(
          z.type === "ga"
            ? updated.name + ": Capacity is now " + updated.columnCount +
              (updated.columnCount > z.columnCount
                ? ". Held, reserved or sold places prevented a further reduction. Try again if places are released."
                : ".")
            : updated.name +
            ": Kept the physical dimensions and closed available surplus seats. " +
            skippedMessage(skipped ?? []),
        );
      if (old) sections[i] = updated;
      else sections.push(updated);
      zones[index] = {
        ...z,
        id: updated.id,
        rowCount: updated.rowCount,
        columnCount: updated.columnCount,
        name: updated.name,
        price: updated.price ?? "",
      };
    }
    for (const s of [...sections]) {
      if (zones.some((z) => z.id === s.id)) continue;
      target = s.name;
      write = s.id;
      await serverApi(list + "/" + encodeURIComponent(s.id), {
        method: "DELETE",
      });
      sections.splice(sections.indexOf(s), 1);
      if (Array.isArray(plan.layoutJson?.nodes))
        plan = {
          ...plan,
          layoutJson: {
            ...plan.layoutJson,
            nodes: plan.layoutJson.nodes.filter((n) => n?.id !== s.id),
          },
        };
    }
    target = "";
    if (mode !== (current.pricingMode ?? "single")) {
      write = "mode";
      plan = await serverApi<SeatingPlan>(base, {
        method: "PUT",
        body: JSON.stringify({ name: current.name, pricingMode: mode }),
      });
    }
    const layoutJson = layout(plan, zones, data.sections, current);
    write = "layout";
    if (
      !(published && !plan.layoutJson?.nodes && !layoutJson.nodes.length) &&
      !isDeepStrictEqual(layoutJson, plan.layoutJson)
    )
      plan = await serverApi<SeatingPlan>(base + "/layout", {
        method: "PATCH",
        body: JSON.stringify({ layoutJson }),
      });
    sections.sort(
      (a, b) =>
        zones.findIndex((z) => z.id === a.id) -
        zones.findIndex((z) => z.id === b.id),
    );
    // After deleting a zone, legacy zones without a node may get a new
    // fallback position. Keep that as the next edit's visual baseline.
    if (published) zones = restore({ plan, sections });
    return result();
  } catch (e) {
    const prefix = target ? target + ": " : "";
    if (e instanceof ApiError) {
      if (e.status === 409 && plan.status !== "draft")
        return result(
          prefix +
            (typeof e.body?.error === "string"
              ? e.body.error
              : "Sold or reserved zones cannot be renamed or moved. Orders or live holds prevent deletion. Close available seats instead."),
        );
      if (e.status === 409 || e.status === 404)
        return result(prefix + conflict);
      if (e.body?.unpricedSections?.length)
        return result(
          "Could not activate the plan. Add a price to each listed zone.",
          e.body.unpricedSections,
        );
      if (e.status === 400 || e.status === 422)
        return result(
          prefix +
            (typeof e.body?.error === "string"
              ? e.body.error
              : e.message
            ).replace(/[.?!\s]+$/, "") +
            "." +
            " Check the zone settings and retry.",
        );
      if (e.status === 401 || e.status === 403)
        return result(
          "Check your organizer account and sign in again before retrying.",
        );
    }
    if (activate) {
      try {
        if (await isPlanActive(plan.id)) return result();
      } catch {
        /* A retry checks status before posting again. */
      }
      return result(
        "Activation could not be confirmed. Retry to check whether the plan is active.",
      );
    }
    if (write) pending = [{ zones, mode, write, reorder }];
    return result(
      prefix +
        "Check your connection and try again. Some changes may already be saved.",
    );
  }
}
