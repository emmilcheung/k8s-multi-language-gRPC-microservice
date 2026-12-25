import { describe, expect, it } from 'vitest';
import { TOOL_SCOPES } from './scopes.ts';
import {
  ERAS,
  connect,
  harness,
  mintToken,
  type UpstreamCall,
} from './testkit.ts';

const ALL_SCOPES = [...new Set(Object.values(TOOL_SCOPES))].join(' ');
const ids = {
  ticketId: '11111111-1111-4111-8111-111111111111',
  seatingPlanId: '66666666-6666-4666-8666-666666666666',
};
const bySeat = { ...ids, seatIds: ['77777777-7777-4777-8777-777777777777'] };
const bySection = {
  ...ids,
  sectionId: '99999999-9999-4999-8999-999999999999',
  quantity: 1,
};
const UPSTREAM_TEXT = 'upstream-text-that-must-not-leak';

/** order-service refuses the order; venue-service answers for the plan. */
const refusing = (plan: () => Response) => (call: UpstreamCall) =>
  call.url.pathname === '/api/orders/seated'
    ? Response.json(
        { error: { code: 'BAD_REQUEST', message: UPSTREAM_TEXT } },
        { status: 400 },
      )
    : plan();

const planWithMode = (assignmentMode: string) => () =>
  Response.json({ id: ids.seatingPlanId, assignmentMode, name: UPSTREAM_TEXT });

async function order(
  era: (typeof ERAS)[number],
  plan: () => Response,
  args: Record<string, unknown>,
) {
  const h = harness(refusing(plan));
  const client = await connect(
    era,
    await mintToken({ scope: ALL_SCOPES }),
    h.viaApp,
  );
  const res = await client.callTool({
    name: 'create_seated_order',
    arguments: args,
  });
  await client.close();
  expect(res.isError).toBe(true);
  expect(JSON.stringify(res)).not.toContain(UPSTREAM_TEXT);
  return { res, calls: h.calls };
}

describe.each(ERAS)('create_seated_order on a mismatched plan (%s)', (era) => {
  it.each([
    ['auto', bySeat, 'SEATING_PLAN_IS_AUTO_ASSIGN', 'sectionId and quantity'],
    ['manual', bySection, 'SEATING_PLAN_IS_MANUAL', 'with seatIds'],
  ])('says which shape an %s plan needs', async (mode, args, code, shape) => {
    const { res, calls } = await order(era, planWithMode(mode), args);

    expect(res.structuredContent).toEqual({ code });
    expect(res.content[0].text).toContain(shape);
    expect(calls.map((c) => c.url.pathname)).toEqual([
      '/api/orders/seated',
      `/api/seating-plans/${ids.seatingPlanId}`,
    ]);
  });

  it.each([
    ['the shape matches the plan', planWithMode('manual')],
    ['the mode is unknown', planWithMode(UPSTREAM_TEXT)],
    ['the plan cannot be read', () => Response.json({}, { status: 500 })],
  ])('keeps the original refusal when %s', async (_why, plan) => {
    const { res } = await order(era, plan, bySeat);

    expect(res.structuredContent).toEqual({ code: 'INVALID_REQUEST' });
  });
});
