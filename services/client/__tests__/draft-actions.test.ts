import { beforeEach, it, expect, vi } from "vitest";
import { saveDraft } from "@/app/actions/draft-plan";
import { restore, fits } from "@/lib/draft-plan";
import { serverApi, ApiError } from "@/lib/api";
import type { SeatingPlan, Section } from "@/lib/types";
vi.mock("@/lib/api", async () => ({
  ...(await import("@/lib/api-error")),
  serverApi: vi.fn(),
}));
const api = vi.mocked(serverApi);
const plan = {
  id: "p",
  venueId: "v",
  organizerId: "o",
  maxSeatsPerOrder: 6,
  version: 1,
  name: "Main",
  status: "draft",
  pricingMode: "single",
  layoutJson: {
    nodes: [
      { id: "a", position: { x: 23, y: 44 }, data: { rowOffsets: { 1: 3 } } },
    ],
  },
} as SeatingPlan;
const a: Section = {
  id: "a",
  name: "Floor",
  type: "seated",
  rowCount: 5,
  columnCount: 8,
  price: null,
  updatedAt: "before",
};
const saved = { plan, sections: [a] };
beforeEach(() => {
  api.mockReset();
  api.mockResolvedValueOnce(plan).mockResolvedValueOnce({ sections: [a] });
});
it("keeps legacy data, places missing nodes and retries a layout failure without another POST", async () => {
  const zones = restore({ plan, sections: [{ ...a, id: "new-b" }, a] });
  expect(zones[1].box).toMatchObject({ x: 23, y: 44 });
  expect(fits(zones[0].box, [zones[1].box])).toBe(true);
  const b = { ...a, id: "b", displayOrder: 0 };
  const reordered = { ...a, displayOrder: 1 };
  api
    .mockResolvedValueOnce(b)
    .mockResolvedValueOnce(reordered)
    .mockRejectedValueOnce(new Error());
  const partial = await saveDraft(saved, zones, "single", false);
  expect(partial.error).toContain("try again");
  expect(partial.zones[0].id).toBe("b");
  api
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({ sections: [b, reordered] })
    .mockResolvedValueOnce(plan);
  expect(
    (await saveDraft(partial.saved, partial.zones, "single", false)).error,
  ).toBe("");
  expect(
    api.mock.calls.filter(([, opts]) => opts?.method === "POST"),
  ).toHaveLength(1);
  expect(
    JSON.parse(String(api.mock.calls.at(-1)?.[1]?.body)).layoutJson.nodes[1],
  ).toEqual({
    ...plan.layoutJson!.nodes[0],
    size: { width: 150, height: 74 },
  });
});
it("writes only changed fields and preserves a zero price", async () => {
  const zones = restore(saved);
  zones[0].price = "0";
  api
    .mockResolvedValueOnce({ ...a, price: "0.00" })
    .mockResolvedValueOnce({ ...plan, pricingMode: "section" })
    .mockResolvedValueOnce(plan);
  await saveDraft(saved, zones, "section", false);
  expect(api.mock.calls[2]).toEqual([
    "/api/seating-plans/p/sections/a",
    { method: "PATCH", body: '{"price":"0"}' },
  ]);
  expect(api.mock.calls[3][1]?.method).toBe("PUT");
});
it("surfaces activation IDs without rewriting a clean plan", async () => {
  const missing = [{ id: "a", name: "Floor" }];
  api.mockRejectedValueOnce(
    new ApiError(422, "", { unpricedSections: missing }),
  );
  expect(
    (await saveDraft(saved, restore(saved), "single", true)).missing,
  ).toEqual(missing);
  expect(api.mock.calls[2][0]).toMatch(/activate$/);
});
it("stops stale writes and explains reservation conflicts", async () => {
  const stale = { plan, sections: [{ ...a, updatedAt: "older" }] };
  expect((await saveDraft(stale, [], "single", false)).error).toContain(
    "reload",
  );
  expect(api).toHaveBeenCalledTimes(2);
  api
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({ sections: [a] })
    .mockRejectedValueOnce(new ApiError(409, ""));
  expect((await saveDraft(saved, [], "single", false)).error).toContain(
    "reservations",
  );
  expect(api.mock.calls[4][1]?.method).toBe("DELETE");
});

it("keeps close legacy positions and even existing overlaps during a rename", async () => {
  const sections = [40, 200, 360, 365].map((x) => ({ ...a, id: String(x) }));
  const nodes = sections.map(({ id }) => ({
    id,
    position: { x: Number(id), y: 40 },
    data: {},
  }));
  const legacy = { plan: { ...plan, layoutJson: { nodes } }, sections };
  const zones = restore(legacy);
  expect(zones.map((z) => z.box.x)).toEqual([40, 200, 360, 365]);
  zones[0].name = "New";
  api
    .mockReset()
    .mockResolvedValueOnce(legacy.plan)
    .mockResolvedValueOnce({ sections })
    .mockResolvedValueOnce({ ...sections[0], name: "New" })
    .mockResolvedValueOnce(legacy.plan);
  await saveDraft(legacy, zones, "single", false);
  expect(
    JSON.parse(String(api.mock.calls.at(-1)?.[1]?.body)).layoutJson.nodes,
  ).toEqual(nodes.map((n) => ({ ...n, size: { width: 150, height: 74 } })));
});

it.each(["create", "patch", "delete", "mode", "layout", "lost action"])(
  "reconciles an applied %s without repeating writes",
  async (kind) => {
    const current = structuredClone(plan);
    let sections = [a];
    const writes: string[] = [];
    let lost = false;
    api.mockReset().mockImplementation(async (path, opts) => {
      if (!opts)
        return structuredClone(
          path.endsWith("/sections") ? { sections } : current,
        );
      const data = JSON.parse(String(opts.body ?? "{}"));
      let operation, result;
      if (opts.method === "POST") {
        operation = "create";
        result = { ...data, id: "newly-stored", price: "0.00" };
        sections.push(result);
      } else if (opts.method === "DELETE") {
        operation = "delete";
        sections = sections.filter((s) => s.id !== "a");
        current.layoutJson = { nodes: [] };
      } else if (opts.method === "PUT") {
        operation = "mode";
        current.pricingMode = data.pricingMode;
        result = current;
      } else if (path.endsWith("/layout")) {
        operation = "layout";
        current.layoutJson = data.layoutJson;
        result = current;
      } else {
        operation = "patch";
        result = { ...a, ...data, updatedAt: "after" };
        sections[0] = result;
      }
      writes.push(operation);
      if (operation === kind && !lost) {
        lost = true;
        throw new ApiError(500, "lost");
      }
      return structuredClone(result);
    });
    const zones = restore(saved);
    zones[0].name = "Changed";
    zones.push({
      ...zones[0],
      id: "new-1",
      name: "Copy",
      price: "0",
      box: { x: 300, y: 40, width: 200, height: 140 },
    });
    if (kind === "delete") zones.shift();
    const first = await saveDraft(saved, zones, "section", false);
    const lostAction = kind === "lost action";
    expect(!!first.error).toBe(!lostAction);
    const retry = await saveDraft(
      lostAction
        ? { ...saved, pending: { zones, mode: "section" } }
        : first.saved,
      lostAction ? zones : first.zones,
      "section",
      false,
    );
    expect(retry.error).toBe("");
    expect(new Set(writes).size).toBe(writes.length);
    expect(retry.zones.at(-1)?.id).toBe("newly-stored");
    expect(current.layoutJson?.nodes.at(-1)?.id).toBe("newly-stored");
    expect(current.pricingMode).toBe("section");
  },
);
it("keeps subsequent typing and refuses an unrelated edit after a lost response", async () => {
  const zones = restore(saved);
  zones[0].name = "Attempt";
  api.mockRejectedValueOnce(new Error());
  const first = await saveDraft(saved, zones, "single", false);
  api
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({
      sections: [{ ...a, name: "Attempt", columnCount: 44 }],
    });
  const next = await saveDraft(
    first.saved,
    [{ ...zones[0], name: "New typing" }],
    "single",
    false,
  );
  expect(next.error).toContain("reload");
  expect(next.zones[0].name).toBe("New typing");
  expect(api).toHaveBeenCalledTimes(5);
});
it("confirms activation after a lost response and on retry", async () => {
  const active = { ...plan, status: "active" };
  api
    .mockRejectedValueOnce(new ApiError(500, "lost"))
    .mockResolvedValueOnce(active)
    .mockResolvedValueOnce(active)
    .mockResolvedValueOnce({ sections: [a] });
  for (let i = 0; i < 2; i++)
    expect((await saveDraft(saved, restore(saved), "single", true)).error).toBe(
      "",
    );
  expect(api.mock.calls.filter(([, o]) => o?.method === "POST")).toHaveLength(
    1,
  );
});
it("punctuates validation feedback", async () => {
  api.mockRejectedValueOnce(
    new ApiError(422, "", { error: "number out of range" }),
  );
  expect((await saveDraft(saved, [], "single", false)).error).toContain(
    "number out of range. Check",
  );
});
