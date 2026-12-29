import { randomUUID } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { PostgreSqlContainer, type StartedPostgreSqlContainer } from '@testcontainers/postgresql';
import { drizzle } from 'drizzle-orm/node-postgres';
import { eq } from 'drizzle-orm';
import { Pool } from 'pg';
import Stripe from 'stripe';
import { afterAll, beforeAll, expect, it, vi } from 'vitest';
import * as schema from '../src/database/schema';
import type { DrizzleDB } from '../src/database/database.module';
import { PaymentsRepository } from '../src/modules/payments/payments.repository';
import { PaymentsService } from '../src/modules/payments/payments.service';
import { endPool } from './end-pool';

let container: StartedPostgreSqlContainer;
let pool: Pool;
let db: DrizzleDB;

beforeAll(async () => {
  container = await new PostgreSqlContainer('postgres:16-alpine').start();
  pool = new Pool({ connectionString: container.getConnectionUri() });
  db = drizzle(pool, { schema });
  for (const migration of ['001_init_payments', '002_add_outbox', '006_add_refunds']) {
    await pool.query(readFileSync(join(__dirname, '../migrations', migration + '.sql'), 'utf8'));
  }
});

afterAll(async () => {
  if (pool) await endPool(pool);
  if (container) await container.stop();
});

const intentId = 'pi_test';
const processing = { id: intentId, status: 'processing' };
function unexpected(status: Stripe.PaymentIntent.Status) {
  return new Stripe.errors.StripeInvalidRequestError({
    type: 'invalid_request_error',
    code: 'payment_intent_unexpected_state',
    payment_intent: { id: intentId, status } as Stripe.PaymentIntent,
  });
}

function fixture() {
  const order = { orderId: randomUUID(), userId: 'buyer', amount: 1250, currency: 'usd' };
  const buyer = { orderId: order.orderId, userId: order.userId, token: 'pm_one' };
  const repo = new PaymentsRepository(db);
  const create = vi.fn();
  const confirm = vi.fn();
  const service = new PaymentsService(
    { info: vi.fn(), warn: vi.fn(), error: vi.fn() } as never,
    repo,
    { getOrderSnapshot: () => Promise.resolve({ ...order, status: 'created' }) } as never,
    { paymentIntents: { create, confirm } } as unknown as Stripe,
    {} as never,
    { get: () => 'test_only' } as never,
    db,
  );
  const charge = () => service.charge(buyer);
  const notice = (paymentId: string, kind: 'succeeded' | 'payment_failed', id = intentId) =>
    service.handleStripeEvent({
      type: 'payment_intent.' + kind,
      data: { object: { id, metadata: { paymentId } } },
    } as unknown as Stripe.Event);

  async function check(status: string, id: string | null, events: string[]) {
    const payment = await repo.findByOrderId(order.orderId);
    expect(payment).toMatchObject({ status, stripePaymentIntentId: id });
    const rows = await db
      .select()
      .from(schema.outbox)
      .where(eq(schema.outbox.partitionKey, order.orderId));
    // Concurrent transactions can have the same timestamp. Compare the full multiset.
    const expected = events.map((event) => {
      const topic = 'payments.payment.' + event;
      const data =
        event === 'failed'
          ? {
              orderId: order.orderId,
              userId: order.userId,
              paymentId: payment?.id,
              reason: 'Payment failed',
            }
          : { ...order, paymentId: payment?.id };
      return {
        topic,
        partitionKey: order.orderId,
        published: false,
        traceHeaders: {},
        id: expect.any(String) as unknown,
        createdAt: expect.any(Date) as unknown,
        payload: {
          specversion: '1.0',
          type: topic,
          source: 'payment-service',
          id: expect.any(String) as unknown,
          time: expect.any(String) as unknown,
          datacontenttype: 'application/json',
          data,
        },
      };
    });
    expect(rows).toHaveLength(expected.length);
    for (const row of expected) expect(rows).toContainEqual(row);
  }
  return { order, buyer, repo, create, confirm, service, charge, notice, check };
}

const outcomes = [
  ['processing', processing, 'pending'],
  ['succeeded', { id: intentId, status: 'succeeded' }, 'completed'],
  [
    'declined',
    new Stripe.errors.StripeCardError({ type: 'card_error', code: 'card_declined' }),
    'failed',
  ],
  ['requires_payment_method', { id: intentId, status: 'requires_payment_method' }, 'failed'],
  ['canceled', { id: intentId, status: 'canceled' }, 'failed'],
  [
    'timeout',
    new Stripe.errors.StripeConnectionError({ type: 'api_error', message: 'timeout' }),
    'pending',
  ],
  ['unexpected state', unexpected('processing'), 'pending'],
  [
    'unexpected state without intent',
    new Stripe.errors.StripeInvalidRequestError({
      type: 'invalid_request_error',
      code: 'payment_intent_unexpected_state',
    }),
    'pending',
  ],
  ['already paid', unexpected('succeeded'), 'completed'],
  [
    'idempotency',
    new Stripe.errors.StripeIdempotencyError({ type: 'idempotency_error' }),
    'pending',
  ],
] as const;

for (const initial of Object.values(schema.PAYMENT_STATUS)) {
  for (const kind of ['succeeded', 'payment_failed'] as const) {
    for (const first of ['attempt', 'notice'] as const) {
      it.each(outcomes)(
        initial + ', ' + kind + ', ' + first + ' first, %s',
        async (_, result, outcome) => {
          const { repo, order, charge, confirm, notice, check } = fixture();
          const payment = await repo.create({
            ...order,
            status: initial,
            stripePaymentIntentId: intentId,
          });
          if (result instanceof Error) confirm.mockRejectedValue(result);
          else confirm.mockResolvedValue(result);
          let status: string = initial;
          const events: string[] = [];
          async function attempt() {
            if (status === 'pending' && outcome === 'failed') {
              await expect(charge()).rejects.toMatchObject({
                response: { error: { code: 'PAYMENT_FAILED' } },
              });
              status = 'failed';
            } else {
              if (status === 'pending') {
                status = outcome;
                if (outcome === 'completed') events.push('captured');
              }
              expect(await charge()).toMatchObject({ status, stripePaymentIntentId: intentId });
            }
          }
          async function webhook() {
            await notice(payment.id, kind);
            if (kind === 'succeeded' && (status === 'pending' || status === 'failed')) {
              status = 'completed';
              events.push('captured');
            } else if (kind === 'payment_failed' && status === 'pending') {
              status = 'failed';
              events.push('failed');
            }
          }
          const steps = first === 'attempt' ? [attempt, webhook] : [webhook, attempt];
          for (const step of [...steps, ...steps]) {
            await step();
            await check(status, intentId, events);
          }
          expect(confirm).toHaveBeenCalledTimes(
            initial === 'pending' && first === 'attempt' ? 1 : 0,
          );
        },
      );
    }
  }
}

it('keeps processing on repeat pay and captures once on eventual success', async () => {
  const { charge, create, confirm, notice, check } = fixture();
  create.mockResolvedValue(processing);
  confirm.mockRejectedValue(unexpected('processing'));
  const payment = await charge();
  expect(payment.status).toBe('pending');
  expect(await charge()).toMatchObject({ status: 'pending', stripePaymentIntentId: intentId });
  await check('pending', intentId, ['initiated']);
  await notice(payment.id, 'succeeded');
  await notice(payment.id, 'succeeded');
  await check('completed', intentId, ['initiated', 'captured']);
  expect(create).toHaveBeenCalledTimes(1);
  expect(confirm).toHaveBeenCalledWith(intentId, { payment_method: 'pm_one' });
});

it('keeps the order key after timeout even with a different method', async () => {
  const { buyer, charge, service, create, check, notice } = fixture();
  create
    .mockRejectedValueOnce(new Error('timeout'))
    .mockRejectedValueOnce(new Stripe.errors.StripeIdempotencyError({ type: 'idempotency_error' }));
  const payment = await charge();
  expect(payment.status).toBe('pending');
  expect(await service.charge({ ...buyer, token: 'pm_two' })).toEqual(payment);
  expect(create).toHaveBeenCalledTimes(2);
  for (const method of ['pm_one', 'pm_two']) {
    expect(create).toHaveBeenCalledWith(expect.objectContaining({ payment_method: method }), {
      idempotencyKey: buyer.orderId,
    });
  }
  await check('pending', null, ['initiated']);
  await notice(payment.id, 'payment_failed');
  await notice(payment.id, 'succeeded', 'pi_other');
  await check('failed', intentId, ['initiated', 'failed']);
  await notice(payment.id, 'succeeded');
  await check('completed', intentId, ['initiated', 'failed', 'captured']);
});

it('does not recreate an unknown intent after Stripe can prune the key', async () => {
  const { repo, order, charge, create } = fixture();
  const payment = await repo.create({ ...order, createdAt: new Date(Date.now() - 25 * 3600000) });
  expect(await charge()).toEqual(payment);
  expect(create).not.toHaveBeenCalled();
});

it.each(['processing', 'decline', 'failure notice', 'success notice', 'earlier failure notice'])(
  'serializes success against a concurrent %s',
  async (other) => {
    const { repo, order, charge, confirm, notice, check } = fixture();
    const payment = await repo.create({ ...order, stripePaymentIntentId: intentId });
    confirm.mockResolvedValue({
      id: intentId,
      status: other === 'decline' ? 'requires_payment_method' : 'processing',
    });
    // Hold the row until both writers have read pending and are blocked on UPDATE.
    const lock = await pool.connect();
    await lock.query('BEGIN');
    await lock.query('SELECT id FROM payments WHERE id = $1 FOR UPDATE', [payment.id]);
    const failureFirst = other === 'earlier failure notice';
    const first = notice(payment.id, failureFirst ? 'payment_failed' : 'succeeded');
    const waitForWriters = (count: number) =>
      vi.waitFor(
        async () => {
          const writers = await pool.query(
            "SELECT pid FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query ILIKE 'update %payments%'",
          );
          expect(writers.rowCount).toBe(count);
        },
        { timeout: 5000 },
      );
    let late;
    try {
      await waitForWriters(1);
      late =
        other === 'failure notice'
          ? notice(payment.id, 'payment_failed')
          : other === 'success notice' || failureFirst
            ? notice(payment.id, 'succeeded')
            : charge();
      await waitForWriters(2);
    } finally {
      await lock.query('ROLLBACK');
      lock.release();
    }
    await first;
    const result = await late;
    if (!other.endsWith('notice')) expect(result).toMatchObject({ status: 'completed' });
    await check('completed', intentId, failureFirst ? ['failed', 'captured'] : ['captured']);
  },
);

it.each(outcomes)('first charge with %s', async (_, result, outcome) => {
  const { create, charge, check } = fixture();
  if (result instanceof Error) create.mockRejectedValue(result);
  else create.mockResolvedValue(result);
  const id =
    result instanceof Stripe.errors.StripeError ? (result.payment_intent?.id ?? null) : result.id;
  if (outcome === 'failed') {
    await expect(charge()).rejects.toMatchObject({
      response: { error: { code: 'PAYMENT_FAILED' } },
    });
  } else {
    expect(await charge()).toMatchObject({ status: outcome, stripePaymentIntentId: id });
  }
  await check(outcome, id, outcome === 'completed' ? ['initiated', 'captured'] : ['initiated']);
});
