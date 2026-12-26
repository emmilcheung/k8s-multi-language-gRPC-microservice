"use server";
import { isDeepStrictEqual } from "node:util";
import { ApiError, serverApi } from "@/lib/api";
import { nodes, type Snapshot, type Zone, type Mode } from "@/lib/draft-plan";
import type { SeatingPlan, Section } from "@/lib/types";

type Missing = { id: string; name: string };
const conflict =
  "This plan changed or a zone has reservations. Copy your edits and reload to review the latest plan.";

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
  const zones = [...draft];
  const base = "/api/seating-plans/" + encodeURIComponent(saved.plan.id);
  const list = base + "/sections";
  const sections = [...saved.sections];
  let plan = saved.plan;
  let target = "";
  function result(error = "", missing: Missing[] = []) {
    return { saved: { plan, sections }, zones, error, missing };
  }
  try {
    const [current, data] = await Promise.all([
      serverApi<SeatingPlan>(base),
      serverApi<{ sections: Section[] }>(list),
    ]);
    if (
      current.status !== "draft" ||
      current.pricingMode !== plan.pricingMode ||
      !isDeepStrictEqual(current.layoutJson, plan.layoutJson) ||
      data.sections.length !== sections.length ||
      data.sections.some(
        (s) =>
          !sections.some(
            (old) =>
              old.id === s.id &&
              old.updatedAt === s.updatedAt &&
              old.price === s.price,
          ),
      )
    )
      return result(conflict);
    if (mode !== "single" && zones.some((z) => z.type === "ga"))
      return result("Choose one event price for standing zones.");
    if (activate) {
      await serverApi(base + "/activate", { method: "POST" });
      return result();
    }
    const reorder =
      zones.map((z) => z.id).join() !==
      sections
        .filter((s) => zones.some((z) => z.id === s.id))
        .map((s) => s.id)
        .concat(zones.filter((z) => z.id.startsWith("new-")).map((z) => z.id))
        .join();
    for (const [index, z] of zones.entries()) {
      target = z.name;
      const i = sections.findIndex((s) => s.id === z.id);
      const old = sections[i];
      const fields = {
        name: z.name.trim(),
        type: z.type,
        rowCount:
          z.type === "ga"
            ? old?.type === "ga"
              ? old.rowCount
              : 0
            : z.rowCount,
        columnCount: z.columnCount,
        price: z.price || null,
        ...(reorder ? { displayOrder: index } : {}),
      };
      const changes = Object.fromEntries(
        Object.entries(fields).filter(
          ([k, v]) => !old || old[k as keyof Section] !== v,
        ),
      );
      if (!Object.keys(changes).length) continue;
      // Copies may include unsaved edits or have a deleted source. Create from
      // their complete draft values so a copied price is always independent.
      const updated = await serverApi<Section>(
        old ? list + "/" + encodeURIComponent(old.id) : list,
        { method: old ? "PATCH" : "POST", body: JSON.stringify(changes) },
      );
      if (old) sections[i] = updated;
      else sections.push(updated);
      zones[index] = {
        ...z,
        id: updated.id,
        name: updated.name,
        price: updated.price ?? "",
      };
    }
    for (const s of [...sections]) {
      if (zones.some((z) => z.id === s.id)) continue;
      target = s.name;
      await serverApi(list + "/" + encodeURIComponent(s.id), {
        method: "DELETE",
      });
      sections.splice(sections.indexOf(s), 1);
      if (Array.isArray(plan.layoutJson?.nodes))
        plan = {
          ...plan,
          layoutJson: {
            ...plan.layoutJson,
            nodes: nodes(plan).filter((n) => n.id !== s.id),
          },
        };
    }
    target = "";
    if (mode !== current.pricingMode) {
      plan = await serverApi<SeatingPlan>(base, {
        method: "PUT",
        body: JSON.stringify({ name: current.name, pricingMode: mode }),
      });
    }
    const layoutJson = {
      ...plan.layoutJson,
      nodes: zones.map(({ id, box: { x, y, width, height } }) => ({
        data: {},
        ...nodes(plan).find((n) => n.id === id),
        id,
        position: { x, y },
        size: { width, height },
      })),
    };
    if (!isDeepStrictEqual(layoutJson, plan.layoutJson))
      plan = await serverApi<SeatingPlan>(base + "/layout", {
        method: "PATCH",
        body: JSON.stringify({ layoutJson }),
      });
    sections.sort(
      (a, b) =>
        zones.findIndex((z) => z.id === a.id) -
        zones.findIndex((z) => z.id === b.id),
    );
    return result();
  } catch (e) {
    const prefix = target ? target + ": " : "";
    if (e instanceof ApiError) {
      if (e.status === 409 || e.status === 404)
        return result(prefix + conflict);
      if (e.body?.unpricedSections?.length)
        return result(
          "Sales are closed. Add a price to each highlighted zone.",
          e.body.unpricedSections,
        );
      if (e.status === 400 || e.status === 422)
        return result(
          prefix +
            (typeof e.body?.error === "string" ? e.body.error : e.message) +
            " Check the zone settings and retry.",
        );
      if (e.status === 401 || e.status === 403)
        return result(
          "Check your organizer account and sign in again before retrying.",
        );
    }
    return result(
      prefix +
        "Check your connection and try again. Some changes may already be saved.",
    );
  }
}
