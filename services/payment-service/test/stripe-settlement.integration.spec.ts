import { createServer } from 'node:http';
import { randomUUID } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { ServiceUnavailableException } from '@nestjs/common';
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

function fixture(client?: Stripe) {
  const order = { orderId: randomUUID(), userId: 'buyer', amount: 1250, currency: 'usd' };
  const buyer = { orderId: order.orderId, userId: order.userId, token: 'pm_one' };
  const repo = new PaymentsRepository(db);
  const retrieve = vi.fn().mockResolvedValue({ id: intentId, status: 'requires_payment_method' });
  const create = vi.fn();
  const confirm = vi.fn();
  const getOrderSnapshot = vi.fn().mockResolvedValue({ ...order, status: 'created' });
  const service = new PaymentsService(
    { info: vi.fn(), warn: vi.fn(), error: vi.fn() } as never,
    repo,
    { getOrderSnapshot } as never,
    client ?? ({ paymentIntents: { create, confirm, retrieve } } as unknown as Stripe),
    {} as never,
    { get: () => 'test_only' } as never,
    db,
  );
  const charge = () => service.charge(buyer);
  const notice = (
    paymentId: string,
    kind: 'succeeded' | 'payment_failed' | 'canceled',
    id = intentId,
  ) =>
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
  return {
    order,
    buyer,
    repo,
    create,
    confirm,
    retrieve,
    getOrderSnapshot,
    service,
    charge,
    notice,
    check,
  };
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
  for (const kind of ['succeeded', 'payment_failed', 'canceled'] as const) {
    for (const first of ['attempt', 'notice'] as const) {
      it.each(outcomes)(
        initial + ', ' + kind + ', ' + first + ' first, %s',
        async (_, result, outcome) => {
          const { repo, order, charge, confirm, retrieve, notice, check } = fixture();
          const payment = await repo.create({
            ...order,
            status: initial,
            updatedAt: new Date(0),
            stripePaymentIntentId: intentId,
          });
          if (result instanceof Error && first === 'attempt' && initial === 'pending') {
            retrieve.mockResolvedValueOnce({
              id: intentId,
              status:
                outcome === 'failed'
                  ? 'requires_payment_method'
                  : outcome === 'completed'
                    ? 'succeeded'
                    : 'processing',
            });
          }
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
            if (kind !== 'succeeded' && status === 'pending') {
              await pool.query(
                "UPDATE payments SET updated_at=now() - interval '8 minutes' WHERE id=$1",
                [payment.id],
              );
            }
            await notice(payment.id, kind);
            if (kind === 'succeeded' && (status === 'pending' || status === 'failed')) {
              status = 'completed';
              events.push('captured');
            } else if (kind !== 'succeeded' && status === 'pending') {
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
  const { charge, create, confirm, retrieve, notice, check } = fixture();
  create.mockResolvedValue(processing);
  confirm.mockRejectedValue(unexpected('processing'));
  retrieve.mockResolvedValue(processing);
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
  expect(await service.charge({ ...buyer, token: 'pm_two' })).toMatchObject({
    status: 'pending',
    id: payment.id,
  });
  expect(create).toHaveBeenCalledTimes(2);
  for (const method of ['pm_one', 'pm_two']) {
    expect(create).toHaveBeenCalledWith(expect.objectContaining({ payment_method: method }), {
      idempotencyKey: buyer.orderId,
    });
  }
  await check('pending', null, ['initiated']);
  await pool.query("UPDATE payments SET updated_at=now() - interval '8 minutes' WHERE id=$1", [
    payment.id,
  ]);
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
    const payment = await repo.create({
      ...order,
      stripePaymentIntentId: intentId,
      updatedAt: new Date(0),
    });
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
  const { create, charge, check, retrieve } = fixture();
  if (result instanceof Stripe.errors.StripeError && result.payment_intent)
    retrieve.mockResolvedValue(result.payment_intent);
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

it.each(['old failure during confirm', 'unexpected state without object'])(
  'Stripe SDK over HTTP: %s',
  async (scenario) => {
    const calls: string[] = [];
    const started = gate();

    const server = createServer((req, res) => {
      calls.push(req.method + ' ' + req.url);
      res.setHeader('Content-Type', 'application/json');
      if (req.method === 'GET') {
        res.end(JSON.stringify({ id: intentId, object: 'payment_intent', status: 'succeeded' }));
      } else if (scenario === 'old failure during confirm') {
        started.resolve();
        // Leave the response open until the SDK times out.
      } else {
        res.writeHead(400);
        res.end(
          JSON.stringify({
            error: {
              type: 'invalid_request_error',
              code: 'payment_intent_unexpected_state',
              message: 'Invalid state',
            },
          }),
        );
      }
    });
    await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve));
    try {
      const address = server.address();
      if (!address || typeof address === 'string') throw new Error('No TCP port');
      const client = new Stripe('fixture_only', {
        host: '127.0.0.1',
        protocol: 'http',
        port: address.port,
        maxNetworkRetries: 0,
        timeout: 500,
      });
      const { repo, order, charge, check, service } = fixture(client);
      const payment = await repo.create({
        ...order,
        stripePaymentIntentId: intentId,
        updatedAt: new Date(0),
      });
      const request = charge();
      if (scenario === 'old failure during confirm') {
        await started.promise;
        const payload = JSON.stringify({
          type: 'payment_intent.payment_failed',
          data: {
            object: {
              id: intentId,
              status: 'requires_payment_method',
              metadata: { paymentId: payment.id },
            },
          },
        });
        const signature = client.webhooks.generateTestHeaderString({
          payload,
          secret: 'test_only',
        });
        const event = service.constructWebhookEvent(payload, signature);
        const rejected = await service.handleStripeEvent(event).catch((err: unknown) => err);

        const result = await request;
        expect(result.status).toBe('completed');
        expect(rejected).toMatchObject({ status: 503 });
      } else {
        expect((await request).status).toBe('completed');
      }
      expect((await charge()).status).toBe('completed');
      expect(calls).toEqual([
        'POST /v1/payment_intents/pi_test/confirm',
        'GET /v1/payment_intents/pi_test',
      ]);
      await check('completed', intentId, ['captured']);
    } finally {
      server.closeAllConnections();
      server.close();
    }
  },
);

function gate() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

it.each(['payment_failed', 'canceled'] as const)(
  'retries %s on read failure and settles a newer success',
  async (kind) => {
    const { repo, order, retrieve, notice, check } = fixture();
    const payment = await repo.create({ ...order, updatedAt: new Date(0) });
    retrieve
      .mockRejectedValueOnce(new Error('offline'))
      .mockResolvedValueOnce(processing)
      .mockResolvedValueOnce({ id: intentId, status: 'succeeded' });
    await expect(notice(payment.id, kind)).rejects.toMatchObject({ status: 503 });
    await check('pending', null, []);
    await notice(payment.id, kind);
    await check('pending', intentId, []);
    await notice(payment.id, kind);
    await check('completed', intentId, ['captured']);
  },
);

it('checks failed payments without creating or confirming another intent', async () => {
  const { repo, order, retrieve, create, confirm, charge, check } = fixture();
  await repo.create({ ...order, status: 'failed', stripePaymentIntentId: intentId });
  retrieve.mockResolvedValue({ id: intentId, status: 'succeeded' });
  expect((await charge()).status).toBe('completed');
  expect(create).not.toHaveBeenCalled();
  expect(confirm).not.toHaveBeenCalled();
  await check('completed', intentId, ['captured']);
});

it('rejects an expired card without an intent but keeps a connection failure pending', async () => {
  const { create, charge, check } = fixture();
  create
    .mockRejectedValueOnce(new Error('expired_card'))
    .mockRejectedValueOnce(
      new Stripe.errors.StripeCardError({ type: 'card_error', code: 'expired_card' }),
    );
  expect((await charge()).status).toBe('pending');
  await expect(charge()).rejects.toMatchObject({ response: { error: { code: 'PAYMENT_FAILED' } } });
  await check('failed', null, ['initiated']);
});

it.each(['notice', 'decline'] as const)(
  'discards an old %s read if another Pay starts before the write',
  async (source) => {
    const { repo, order, retrieve, confirm, charge, notice, check } = fixture();
    const payment = await repo.create({
      ...order,
      stripePaymentIntentId: intentId,
      updatedAt: new Date(0),
    });
    const reading = gate();
    const release = gate();
    retrieve.mockImplementationOnce(async () => {
      reading.resolve();
      await release.promise;
      return { id: intentId, status: 'requires_payment_method' };
    });
    if (source === 'decline') confirm.mockRejectedValueOnce(unexpected('requires_payment_method'));
    confirm.mockResolvedValueOnce(processing);
    const old = source === 'notice' ? notice(payment.id, 'payment_failed') : charge();
    await reading.promise;
    expect((await charge()).status).toBe('pending');
    release.resolve();
    if (source === 'notice') await expect(old).rejects.toMatchObject({ status: 503 });
    else await expect(old).resolves.toMatchObject({ status: 'pending' });
    await check('pending', intentId, []);
    await notice(payment.id, 'succeeded');
    await check('completed', intentId, ['captured']);
  },
);

it('preserves the newer marker when an older processing response arrives', async () => {
  const { repo, order, confirm, charge, check, notice } = fixture();
  const payment = await repo.create({ ...order, stripePaymentIntentId: intentId });
  const sent = gate();
  const release = gate();
  confirm
    .mockImplementationOnce(async () => {
      sent.resolve();
      await release.promise;
      return processing;
    })
    .mockResolvedValueOnce(processing);
  const old = charge();
  await sent.promise;
  const newer = await charge();
  release.resolve();
  expect(await old).toEqual(newer);
  await expect(notice(payment.id, 'canceled')).rejects.toMatchObject({ status: 503 });
  await check('pending', intentId, []);
});

it('keeps a timed out confirmation pending across a negative read until success', async () => {
  const { repo, order, confirm, charge, check, notice, retrieve } = fixture();
  const payment = await repo.create({ ...order, stripePaymentIntentId: intentId });
  confirm.mockRejectedValue(new Error('timeout'));
  expect((await charge()).status).toBe('pending');
  expect(retrieve).toHaveBeenCalledWith(intentId);
  await expect(notice(payment.id, 'payment_failed')).rejects.toMatchObject({ status: 503 });
  await check('pending', intentId, []);
  await notice(payment.id, 'succeeded');
  await check('completed', intentId, ['captured']);
});

it('uses the current intent over an attached failure and tolerates a failed lookup', async () => {
  const { repo, order, confirm, charge, check, retrieve } = fixture();
  await repo.create({ ...order, stripePaymentIntentId: intentId });
  confirm.mockRejectedValue(unexpected('requires_payment_method'));
  retrieve
    .mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValueOnce({ id: intentId, status: 'succeeded' });
  expect((await charge()).status).toBe('pending');
  await check('pending', intentId, []);
  expect((await charge()).status).toBe('completed');
  await check('completed', intentId, ['captured']);
});

it.each(['processing', 'requires_payment_method', 'succeeded'])(
  'returns the winner when a %s reply follows a success notice',
  async (status) => {
    const { repo, order, charge, check, confirm, notice } = fixture();
    const payment = await repo.create({ ...order, stripePaymentIntentId: intentId });
    const sent = gate();
    const release = gate();
    confirm.mockImplementationOnce(async () => {
      sent.resolve();
      await release.promise;
      return { id: intentId, status };
    });
    const attempt = charge();
    await sent.promise;
    await notice(payment.id, 'succeeded');
    release.resolve();
    expect((await attempt).status).toBe('completed');
    await check('completed', intentId, ['captured']);
  },
);

it('allocates distinct millisecond markers even when the database clock is behind', async () => {
  const { repo, order } = fixture();
  const payment = await repo.create({ ...order, updatedAt: new Date(Date.now() + 60000) });
  const first = await repo.beginAttempt(payment);
  const second = await repo.beginAttempt(payment);
  expect(first?.updatedAt.getTime()).toBe(payment.updatedAt.getTime() + 1);
  expect(second?.updatedAt.getTime()).toBe(payment.updatedAt.getTime() + 2);
});

it('does not send a confirm when a failure won after Pay read pending', async () => {
  const { repo, order, confirm, charge, notice, check } = fixture();
  const payment = await repo.create({
    ...order,
    stripePaymentIntentId: intentId,
    updatedAt: new Date(0),
  });
  const begin = repo.beginAttempt.bind(repo);
  vi.spyOn(repo, 'beginAttempt').mockImplementationOnce(async (row) => {
    await notice(payment.id, 'payment_failed');
    return begin(row);
  });
  expect((await charge()).status).toBe('failed');
  expect(confirm).not.toHaveBeenCalled();
  await check('failed', intentId, ['failed']);
});

function lookupFailed() {
  return new ServiceUnavailableException({
    error: { code: 'ORDER_LOOKUP_FAILED', message: 'Unable to verify order state' },
  });
}

// order-service reports an expired order as cancelled. 'expired' stands for any
// other status that cannot be paid.
const orderStates = ['created', 'awaiting_payment', 'cancelled', 'expired', 'unreadable'];
const storedIntents = [
  'no intent',
  'processing',
  'requires_payment_method',
  'succeeded',
  'unreadable intent',
];

for (const state of orderStates) {
  for (const stored of storedIntents) {
    it.each([1, 2])(
      'retries a pending payment: order ' + state + ', ' + stored + ', %d click(s)',
      async (clicks) => {
        const { order, repo, create, confirm, retrieve, getOrderSnapshot, charge, check } =
          fixture();
        const id = stored === 'no intent' ? null : intentId;
        await repo.create({ ...order, stripePaymentIntentId: id });
        if (state === 'unreadable') getOrderSnapshot.mockRejectedValue(lookupFailed());
        else getOrderSnapshot.mockResolvedValue({ ...order, status: state });
        if (stored === 'unreadable intent') retrieve.mockRejectedValue(new Error('offline'));
        else retrieve.mockResolvedValue({ id: intentId, status: stored });
        create.mockResolvedValue(processing);
        if (stored === 'succeeded') confirm.mockRejectedValue(unexpected('succeeded'));
        else confirm.mockResolvedValue(processing);

        const results = await Promise.allSettled(Array.from({ length: clicks }, () => charge()));

        const payable = state === 'created' || state === 'awaiting_payment';
        const completed = stored === 'succeeded' && state !== 'unreadable';
        const error =
          state === 'unreadable'
            ? 'ORDER_LOOKUP_FAILED'
            : !payable && !completed
              ? 'ORDER_NOT_PAYABLE'
              : null;
        for (const result of results) {
          expect(result).toMatchObject(
            error
              ? { status: 'rejected', reason: { response: { error: { code: error } } } }
              : {
                  status: 'fulfilled',
                  value: { status: completed ? 'completed' : 'pending' },
                },
          );
        }
        await check(
          completed ? 'completed' : 'pending',
          error ? id : intentId,
          completed ? ['captured'] : [],
        );

        if (!payable) {
          expect(create).not.toHaveBeenCalled();
          expect(confirm).not.toHaveBeenCalled();
        } else if (id) {
          expect(create).not.toHaveBeenCalled();
          expect(confirm).toHaveBeenCalledWith(intentId, { payment_method: 'pm_one' });
        } else {
          expect(create).toHaveBeenCalled();
          for (const [, options] of create.mock.calls) {
            expect(options).toEqual({ idempotencyKey: order.orderId });
          }
        }
      },
    );
  }
}

it('lets the buyer try again once the order can be read', async () => {
  const { order, repo, create, getOrderSnapshot, charge, check } = fixture();
  await repo.create(order);
  getOrderSnapshot.mockRejectedValueOnce(lookupFailed());
  create.mockResolvedValue(processing);
  await expect(charge()).rejects.toMatchObject({ status: 503 });
  expect(create).not.toHaveBeenCalled();
  expect((await charge()).status).toBe('pending');
  expect(create).toHaveBeenCalledTimes(1);
  await check('pending', intentId, []);
});

it('completes on a success notice after refusing to retry a closed order', async () => {
  const { order, repo, getOrderSnapshot, charge, notice, check } = fixture();
  const payment = await repo.create({ ...order, stripePaymentIntentId: intentId });
  getOrderSnapshot.mockResolvedValue({ ...order, status: 'cancelled' });
  await expect(charge()).rejects.toMatchObject({ status: 409 });
  await notice(payment.id, 'succeeded');
  await check('completed', intentId, ['captured']);
});

it('completes a payment whose intent was stored while its closed order was read', async () => {
  const { order, repo, retrieve, getOrderSnapshot, charge, check } = fixture();
  const payment = await repo.create(order);
  getOrderSnapshot.mockImplementationOnce(async () => {
    await pool.query('UPDATE payments SET stripe_payment_intent_id=$1 WHERE id=$2', [
      intentId,
      payment.id,
    ]);
    return { ...order, status: 'cancelled' };
  });
  retrieve.mockResolvedValue({ id: intentId, status: 'succeeded' });
  expect((await charge()).status).toBe('completed');
  await check('completed', intentId, ['captured']);
});
