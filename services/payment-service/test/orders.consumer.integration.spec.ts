/**
 * Integration tests for OrdersConsumer with real Kafka + PostgreSQL.
 */
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { PostgreSqlContainer, type StartedPostgreSqlContainer } from '@testcontainers/postgresql';
import { GenericContainer, Wait } from 'testcontainers';
import { Test } from '@nestjs/testing';
import { INestApplication, ValidationPipe } from '@nestjs/common';
import { ConfigModule, ConfigService } from '@nestjs/config';
import { Logger, LoggerModule } from 'nestjs-pino';
import { z } from 'zod';
import { Pool } from 'pg';
import * as fs from 'fs';
import * as path from 'path';
import { Kafka, type Consumer } from 'kafkajs';
import { v4 as uuidv4 } from 'uuid';

import { GlobalExceptionFilter } from '../src/common/filters/global-exception.filter';
import { DatabaseModule, PG_POOL } from '../src/database/database.module';
import { endPool } from './end-pool';
import { GENERAL_ADMISSION_CREATED, SEATED_CREATED } from './order-service-events';
import { PaymentsModule } from '../src/modules/payments/payments.module';
import { OutboxRelayService } from '../src/modules/payments/outbox-relay.service';
import { HealthModule } from '../src/modules/health/health.module';
import { OrdersConsumer } from '../src/kafka/orders.consumer';
import { OrdersConsumerStatus } from '../src/kafka/consumer-status';
import { PaymentsService } from '../src/modules/payments/payments.service';
import { STRIPE_CLIENT } from '../src/modules/payments/stripe.constants';

const TOPIC = 'orders.order.created';
const DLQ_TOPIC = `${TOPIC}.dlq`;
const UNFULFILLABLE_TOPIC = 'orders.order.unfulfillable';
const UNFULFILLABLE_DLQ_TOPIC = `${UNFULFILLABLE_TOPIC}.dlq`;
// Date.parse reads all of these, as a time in the future.
const LOOSE_EXPIRIES = ['expires-9999', 'card 4242', '2099-02-30T00:00:00Z'];

let pgContainer: StartedPostgreSqlContainer;
let kafkaContainer: Awaited<ReturnType<GenericContainer['start']>>;
let app: INestApplication;
let pool: Pool;
const logLines: string[] = [];

const mockStripe = {
  paymentIntents: {
    create: ({ metadata }: { metadata: Record<string, string> }) =>
      Promise.resolve({ id: `mock_pi_${metadata.orderId ?? 'unknown'}` }),
  },
};

beforeAll(async () => {
  pgContainer = await new PostgreSqlContainer('postgres:16-alpine')
    .withDatabase('payments_test')
    .withUsername('payments_user')
    .withPassword('payments_pass')
    .start();

  kafkaContainer = await new GenericContainer('apache/kafka:3.7.0')
    .withExposedPorts({ container: 9092, host: 19093 })
    .withEnvironment({
      KAFKA_NODE_ID: '1',
      KAFKA_PROCESS_ROLES: 'broker,controller',
      KAFKA_LISTENERS: 'PLAINTEXT://:9092,CONTROLLER://:9093',
      KAFKA_ADVERTISED_LISTENERS: 'PLAINTEXT://localhost:19093',
      KAFKA_LISTENER_SECURITY_PROTOCOL_MAP: 'CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT',
      KAFKA_CONTROLLER_QUORUM_VOTERS: '1@localhost:9093',
      KAFKA_CONTROLLER_LISTENER_NAMES: 'CONTROLLER',
      KAFKA_INTER_BROKER_LISTENER_NAME: 'PLAINTEXT',
      KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR: '1',
      KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR: '1',
      KAFKA_TRANSACTION_STATE_LOG_MIN_ISR: '1',
      KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS: '0',
      KAFKA_AUTO_CREATE_TOPICS_ENABLE: 'true',
    })
    .withWaitStrategy(Wait.forLogMessage('Kafka Server started').withStartupTimeout(90_000))
    .start();

  const databaseUrl = pgContainer.getConnectionUri();
  const kafkaBroker = 'localhost:19093';

  process.env['DATABASE_URL'] = databaseUrl;
  process.env['STRIPE_SECRET_KEY'] = 'test_mock';
  process.env['KAFKA_BROKERS'] = kafkaBroker;
  process.env['KAFKAJS_NO_PARTITIONER_WARNING'] = '1';
  process.env['NODE_ENV'] = 'test';

  pool = new Pool({ connectionString: databaseUrl });
  const migrationsDir = path.join(__dirname, '../migrations');
  for (const file of fs
    .readdirSync(migrationsDir)
    .filter((f) => f.endsWith('.sql'))
    .sort()) {
    await pool.query(fs.readFileSync(path.join(migrationsDir, file), 'utf-8'));
  }

  const kafka = new Kafka({
    clientId: 'payments-consumer-it-admin',
    brokers: [kafkaBroker],
  });
  const admin = kafka.admin();
  await admin.connect();
  await admin.createTopics({
    waitForLeaders: true,
    topics: [
      { topic: TOPIC, numPartitions: 1, replicationFactor: 1 },
      { topic: DLQ_TOPIC, numPartitions: 1, replicationFactor: 1 },
      { topic: UNFULFILLABLE_TOPIC, numPartitions: 1, replicationFactor: 1 },
      { topic: UNFULFILLABLE_DLQ_TOPIC, numPartitions: 1, replicationFactor: 1 },
    ],
  });
  await admin.disconnect();

  const moduleRef = await Test.createTestingModule({
    imports: [
      ConfigModule.forRoot({
        isGlobal: true,
        validate: (config: Record<string, unknown>) => {
          const result = z
            .object({
              DATABASE_URL: z.string(),
              DB_POOL_MAX: z.coerce.number().int().positive().default(12),
              STRIPE_SECRET_KEY: z.string(),
              KAFKA_BROKERS: z.string(),
              NODE_ENV: z.string().default('test'),
            })
            .safeParse(config);
          if (!result.success) throw new Error(result.error.message);
          return result.data;
        },
        ignoreEnvFile: true,
      }),
      // The real logger, writing to memory.
      LoggerModule.forRoot({
        pinoHttp: [{ level: 'debug' }, { write: (line: string) => void logLines.push(line) }],
      }),
      DatabaseModule,
      PaymentsModule,
      HealthModule,
    ],
    providers: [OrdersConsumer],
  })
    .overrideProvider(STRIPE_CLIENT)
    .useValue(mockStripe)
    .overrideProvider(OutboxRelayService)
    .useValue({ onModuleInit: async () => {}, onModuleDestroy: async () => {} })
    .compile();

  app = moduleRef.createNestApplication();
  app.useGlobalPipes(
    new ValidationPipe({ whitelist: true, forbidNonWhitelisted: true, transform: true }),
  );
  app.useGlobalFilters(new GlobalExceptionFilter(app.get(Logger)));

  await app.init();
}, 120_000);

afterAll(async () => {
  if (app) await endPool(app.get<Pool>(PG_POOL), () => app.close());
  if (pool) await endPool(pool);
  await kafkaContainer?.stop();
  await pgContainer?.stop();
});

beforeEach(async () => {
  await pool.query('DELETE FROM outbox');
  await pool.query('DELETE FROM refunds');
  await pool.query('DELETE FROM payments');
  await pool.query('DELETE FROM saved_payment_methods');
  await pool.query('DELETE FROM payment_customers');
});

function buildOrderCreatedEvent(
  overrides: Partial<{ orderId: string; userId: string; amount: number }> = {},
) {
  return {
    specversion: '1.0',
    type: TOPIC,
    source: 'order-service',
    id: randomId(),
    time: new Date().toISOString(),
    datacontenttype: 'application/json',
    data: {
      orderId: overrides.orderId ?? randomId(),
      userId: overrides.userId ?? randomId(),
      amount: overrides.amount ?? 2500,
      currency: 'usd',
    },
  };
}

function randomId(): string {
  return uuidv4();
}

async function publish(topic: string, payload: unknown): Promise<void> {
  const kafka = new Kafka({
    clientId: 'payments-consumer-it-publisher',
    brokers: [process.env['KAFKA_BROKERS']!],
  });
  const producer = kafka.producer();
  await producer.connect();
  await producer.send({ topic, messages: [{ value: JSON.stringify(payload) }] });
  await producer.disconnect();
}

async function consumeOne(topic: string, timeoutMs = 10_000): Promise<string | null> {
  const kafka = new Kafka({
    clientId: 'payments-consumer-it-reader',
    brokers: [process.env['KAFKA_BROKERS']!],
  });
  const consumer: Consumer = kafka.consumer({
    groupId: `payments-consumer-it-${topic}-${Date.now()}`,
  });

  await consumer.connect();
  await consumer.subscribe({ topic, fromBeginning: true });

  return new Promise<string | null>((resolve) => {
    let settled = false;
    const finish = (value: string | null) => {
      if (settled) {
        return;
      }
      settled = true;
      resolve(value);
      void consumer.disconnect().catch(() => undefined);
    };

    const timer = setTimeout(() => {
      finish(null);
    }, timeoutMs);

    void consumer
      .run({
        eachMessage: ({ message }) => {
          clearTimeout(timer);
          finish(message.value?.toString() ?? null);
          return Promise.resolve();
        },
      })
      .catch(() => {
        clearTimeout(timer);
        finish(null);
      });
  });
}

async function copiesIn(topic: string): Promise<number> {
  const admin = new Kafka({ brokers: [process.env['KAFKA_BROKERS']!] }).admin();
  await admin.connect();
  const offsets = await admin.fetchTopicOffsets(topic);
  await admin.disconnect();
  return offsets.reduce((total, p) => total + Number(p.high) - Number(p.low), 0);
}

/** The headers of every record in the topic, as one string. */
async function headersIn(topic: string): Promise<string> {
  const expected = await copiesIn(topic);
  const kafka = new Kafka({ brokers: [process.env['KAFKA_BROKERS']!] });
  const consumer = kafka.consumer({ groupId: `payments-headers-it-${uuidv4()}` });
  await consumer.connect();
  await consumer.subscribe({ topic, fromBeginning: true });
  const seen: string[] = [];
  await new Promise<void>((resolve, reject) => {
    void consumer
      .run({
        eachMessage: ({ message }) => {
          seen.push(
            Object.entries(message.headers ?? {})
              .map(([name, value]) => `${name}=${String(value)}`)
              .join(),
          );
          if (seen.length === expected) resolve();
          return Promise.resolve();
        },
      })
      .catch(reject);
  });
  await consumer.disconnect();
  return seen.join('\n');
}

async function waitForPayment(orderId: string, timeoutMs = 10_000): Promise<boolean> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const { rowCount } = await pool.query('SELECT 1 FROM payments WHERE order_id = $1', [orderId]);
    if ((rowCount ?? 0) > 0) {
      return true;
    }
    await new Promise((resolve) => setTimeout(resolve, 150));
  }
  return false;
}

describe('OrdersConsumer integration', () => {
  it('processes orders.order.created in mock mode and persists payment row', async () => {
    const event = buildOrderCreatedEvent();
    await publish(TOPIC, event);

    const found = await waitForPayment(event.data.orderId);
    expect(found).toBe(true);

    const result = await pool.query(
      'SELECT order_id, user_id, amount, currency, status FROM payments WHERE order_id = $1',
      [event.data.orderId],
    );

    expect(result.rowCount).toBe(1);
    expect(result.rows[0]).toMatchObject({
      order_id: event.data.orderId,
      user_id: event.data.userId,
      amount: event.data.amount,
      currency: 'usd',
      status: 'completed',
    });
  });

  // Mock mode completes a payment for an event that carries an amount. The real
  // events carry none: the buyer has yet to pay.
  it.each([
    ['general-admission', GENERAL_ADMISSION_CREATED],
    ['seated', SEATED_CREATED],
  ])(
    'should observe a real %s order.created without paying or dead-lettering',
    async (_, event) => {
      const dlqBefore = await copiesIn(DLQ_TOPIC);
      logLines.length = 0;

      await publish(TOPIC, event);
      // One partition: a later record's payment shows the real one is finished.
      const marker = buildOrderCreatedEvent();
      await publish(TOPIC, marker);
      expect(await waitForPayment(marker.data.orderId)).toBe(true);

      expect(await copiesIn(DLQ_TOPIC)).toBe(dlqBefore);
      expect((await pool.query('SELECT order_id FROM payments')).rows).toEqual([
        { order_id: marker.data.orderId },
      ]);
      expect(logLines.join('')).toContain('awaiting_explicit_charge');
    },
  );

  it('routes invalid payload to DLQ', async () => {
    await publish(TOPIC, { bad: 'payload' });

    const dlqMessage = await consumeOne(DLQ_TOPIC);
    expect(dlqMessage).toBeTruthy();
  });

  /** Waits until each DLQ has gained the given number of copies. */
  async function deadLettered(
    expected: number[],
    publishing: () => Promise<void>,
  ): Promise<string> {
    const dlqs = [DLQ_TOPIC, UNFULFILLABLE_DLQ_TOPIC];
    const before = await Promise.all(dlqs.map(copiesIn));
    logLines.length = 0;
    await publishing();
    await expect
      .poll(async () => (await Promise.all(dlqs.map(copiesIn))).map((n, i) => n - before[i]), {
        timeout: 45_000,
      })
      .toEqual(expected);
    return logLines.join('');
  }

  it.each([
    ['a malformed object', { private: 'OBJECT_SENTINEL' }, 'OBJECT_SENTINEL'],
    ['a malformed string', 'string-sentinel', 'string-sentinel'],
  ])(
    'orders consumer should dead-letter without logging it when an order id is %s',
    async (_name, orderId, sentinel) => {
      const logs = await deadLettered([1, 1], async () => {
        await publish(TOPIC, { data: { orderId, userId: randomId(), amount: 100 } });
        await publish(UNFULFILLABLE_TOPIC, { data: { orderId, reason: 'ORDER_CANCELLED' } });
      });

      expect(logs).not.toContain(sentinel);
      // Dead-lettered at once: nothing was handed on to be processed or retried.
      expect(logs.match(/Invalid event payload/g)).toHaveLength(2);
      expect(logs).not.toContain('Processing');
    },
  );

  it.each([
    ['a malformed object', { private: 'OBJECT_SENTINEL' }, 'OBJECT_SENTINEL'],
    ['a malformed string', 'string-sentinel', 'string-sentinel'],
  ])(
    'orders consumer should dead-letter without logging it when another field is %s',
    async (_name, bad, sentinel) => {
      const paid = await seedPayment('completed');

      const logs = await deadLettered([3, 1], async () => {
        const data = { orderId: randomId(), userId: randomId(), amount: 100 };
        await publish(TOPIC, { data: { ...data, userId: bad } });
        await publish(TOPIC, { data: { ...data, amount: bad } });
        await publish(TOPIC, { data: { ...data, currency: bad } });
        await publish(UNFULFILLABLE_TOPIC, { data: { orderId: paid, reason: bad } });
      });

      expect(logs).not.toContain(sentinel);
      expect(logs.match(/Invalid event payload/g)).toHaveLength(4);
      expect(await refundsFor(paid)).toEqual([]);
    },
  );

  it('orders consumer should dead-letter once, without quoting it, when the expiry is not a real date-time', async () => {
    const orderIds = LOOSE_EXPIRIES.map(() => randomId());

    const logs = await deadLettered([LOOSE_EXPIRIES.length, 0], async () => {
      for (const [i, expiresAt] of LOOSE_EXPIRIES.entries()) {
        const data = { orderId: orderIds[i], userId: randomId(), amount: 100, expiresAt };
        await publish(TOPIC, { data });
      }
    });

    const headers = await headersIn(DLQ_TOPIC);
    for (const expiresAt of LOOSE_EXPIRIES) {
      expect(logs).not.toContain(expiresAt);
      expect(headers).not.toContain(expiresAt);
    }
    expect(logs.match(/Invalid event payload/g)).toHaveLength(LOOSE_EXPIRIES.length);
    expect(logs).not.toContain('Processing');
    for (const orderId of orderIds) expect(await paymentsFor(orderId)).toEqual([]);
  });

  it('orders consumer should refund once when the unfulfillable event is delivered five times', async () => {
    const orderId = randomId();
    await pool.query(
      `INSERT INTO payments (order_id, user_id, amount, currency, status)
       VALUES ($1, $2, 4200, 'usd', 'completed')`,
      [orderId, randomId()],
    );
    const event = {
      specversion: '1.0',
      type: UNFULFILLABLE_TOPIC,
      source: 'order-service',
      id: randomId(),
      time: new Date().toISOString(),
      datacontenttype: 'application/json',
      data: { orderId, userId: randomId(), reason: 'RESERVATION_RELEASED' },
    };
    for (let i = 0; i < 5; i++) {
      await publish(UNFULFILLABLE_TOPIC, event);
    }

    // Wait for the first refund, then give the remaining deliveries (same
    // partition, consumed in order) time to hit the one-live-refund index.
    const deadline = Date.now() + 10_000;
    while (Date.now() < deadline) {
      const { rowCount } = await pool.query('SELECT 1 FROM refunds WHERE order_id = $1', [orderId]);
      if ((rowCount ?? 0) > 0) break;
      await new Promise((resolve) => setTimeout(resolve, 150));
    }
    await new Promise((resolve) => setTimeout(resolve, 2_000));

    const { rows } = await pool.query('SELECT reason FROM refunds WHERE order_id = $1', [orderId]);
    expect(rows).toEqual([{ reason: 'Order could not be fulfilled (RESERVATION_RELEASED)' }]);
  });

  it('orders consumer should dead-letter an unfulfillable event when no payment exists for the order', async () => {
    await publish(UNFULFILLABLE_TOPIC, {
      data: { orderId: randomId(), reason: 'ORDER_CANCELLED' },
    });

    // Retried with back-off (1s + 2s) before it is dead-lettered.
    const dlqMessage = await consumeOne(UNFULFILLABLE_DLQ_TOPIC, 15_000);
    expect(dlqMessage).toBeTruthy();
  });

  it.each([
    ['null', null],
    ['zero-length', ''],
  ])('should dead-letter a record with a %s value, keeping its key', async (_, value) => {
    const before = await copiesIn(DLQ_TOPIC);
    const producer = new Kafka({ brokers: [process.env['KAFKA_BROKERS']!] }).producer();
    await producer.connect();
    await producer.send({ topic: TOPIC, messages: [{ key: 'empty-record', value }] });
    await producer.disconnect();

    await vi.waitFor(async () => expect(await copiesIn(DLQ_TOPIC)).toBe(before + 1), {
      timeout: 10_000,
    });
    expect(await headersIn(DLQ_TOPIC)).toContain('x-dlq-reason=EMPTY_MESSAGE');
  });
});

// ── Replay ───────────────────────────────────────────────────────────────────
// With no committed offset the consumer reads up to seven days of retained
// events again, for orders that have moved on since.

const PAYMENT_STATES = ['completed', 'refunded', 'failed', 'pending'] as const;

async function seedPayment(status: (typeof PAYMENT_STATES)[number]): Promise<string> {
  const orderId = randomId();
  await pool.query(
    `INSERT INTO payments (order_id, user_id, amount, currency, status)
     VALUES ($1, $2, 4200, 'usd', $3)`,
    [orderId, randomId(), status],
  );
  return orderId;
}

async function paymentsFor(orderId: string): Promise<string[]> {
  const { rows } = await pool.query<{ status: string }>(
    'SELECT status FROM payments WHERE order_id = $1',
    [orderId],
  );
  return rows.map((row) => row.status);
}

async function refundsFor(orderId: string): Promise<string[]> {
  const { rows } = await pool.query<{ status: string }>(
    'SELECT status FROM refunds WHERE order_id = $1 ORDER BY status',
    [orderId],
  );
  return rows.map((row) => row.status);
}

const inOneHour = () => new Date(Date.now() + 3_600_000).toISOString();
const anHourAgo = () => new Date(Date.now() - 3_600_000).toISOString();

describe.each([
  { mode: 'mock', key: 'sk_test_mock' },
  { mode: 'real', key: 'sk_test_replay' },
])('replayed events in $mode mode', ({ mode, key }) => {
  let payments: PaymentsService;

  beforeEach(() => {
    const config = app.get(ConfigService);
    const get = config.get.bind(config) as (name: string) => unknown;
    vi.spyOn(config, 'get').mockImplementation((name: string) =>
      name === 'STRIPE_SECRET_KEY' ? key : get(name),
    );
    payments = app.get(PaymentsService);
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it.each(PAYMENT_STATES)(
    'order.created should charge nothing when the payment is already %s',
    async (status) => {
      const orderId = await seedPayment(status);

      await payments.processOrderCreatedEvent({ orderId, userId: randomId(), amount: 4200 });

      expect(await paymentsFor(orderId)).toEqual([status]);
      expect((await pool.query('SELECT 1 FROM outbox')).rowCount).toBe(0);
    },
  );

  it('order.created should charge nothing when an unpaid order has expired', async () => {
    const orderId = randomId();

    await payments.processOrderCreatedEvent({
      orderId,
      userId: randomId(),
      amount: 4200,
      expiresAt: anHourAgo(),
    });

    expect(await paymentsFor(orderId)).toEqual([]);
    expect((await pool.query('SELECT 1 FROM outbox')).rowCount).toBe(0);
  });

  // An order cancelled inside its payment window looks like a live one here. In
  // mock mode it is charged, and order-service then asks for the refund.
  it('order.created should charge an unexpired unpaid order only in mock mode', async () => {
    const orderId = randomId();
    const event = { orderId, userId: randomId(), amount: 4200, expiresAt: inOneHour() };

    await payments.processOrderCreatedEvent(event);
    await payments.processOrderCreatedEvent(event);

    expect(await paymentsFor(orderId)).toEqual(mode === 'mock' ? ['completed'] : []);
  });

  it.each(['not-a-date', '', ...LOOSE_EXPIRIES])(
    'order.created should charge nothing when the expiry is "%s"',
    async (expiresAt) => {
      const orderId = randomId();

      await payments.processOrderCreatedEvent({
        orderId,
        userId: randomId(),
        amount: 4200,
        expiresAt,
      });

      expect(await paymentsFor(orderId)).toEqual([]);
      expect((await pool.query('SELECT 1 FROM outbox')).rowCount).toBe(0);
    },
  );

  it('order.created should still charge in mock mode when the expiry has nanoseconds and an offset', async () => {
    const orderId = randomId();

    await payments.processOrderCreatedEvent({
      orderId,
      userId: randomId(),
      amount: 4200,
      expiresAt: '2099-01-01T08:00:00.123456789+08:00',
    });

    expect(await paymentsFor(orderId)).toEqual(mode === 'mock' ? ['completed'] : []);
  });

  it('unfulfillable should queue one refund for a captured payment however often it arrives', async () => {
    const orderId = await seedPayment('completed');
    const event = { orderId, reason: 'ORDER_EXPIRED' };

    await payments.processOrderUnfulfillableEvent(event);
    await payments.processOrderUnfulfillableEvent(event);
    expect(await refundsFor(orderId)).toEqual(['requested']);

    for (const status of ['processing', 'completed']) {
      await pool.query('UPDATE refunds SET status = $1 WHERE order_id = $2', [status, orderId]);
      await payments.processOrderUnfulfillableEvent(event);
      expect(await refundsFor(orderId)).toEqual([status]);
    }
  });

  // A failed refund has returned no money, so asking again is not a second one.
  it('unfulfillable should queue the refund again when the earlier one failed', async () => {
    const orderId = await seedPayment('completed');
    const event = { orderId, reason: 'ORDER_EXPIRED' };
    await payments.processOrderUnfulfillableEvent(event);
    await pool.query(`UPDATE refunds SET status = 'failed' WHERE order_id = $1`, [orderId]);

    await payments.processOrderUnfulfillableEvent(event);

    expect(await refundsFor(orderId)).toEqual(['failed', 'requested']);
  });

  it.each(['refunded', 'failed', 'pending'] as const)(
    'unfulfillable should refund nothing when the payment is %s',
    async (status) => {
      const orderId = await seedPayment(status);

      await payments.processOrderUnfulfillableEvent({ orderId, reason: 'ORDER_CANCELLED' });

      expect(await refundsFor(orderId)).toEqual([]);
    },
  );

  it('unfulfillable should fail, for the DLQ, when the order was never paid', async () => {
    const orderId = randomId();

    await expect(
      payments.processOrderUnfulfillableEvent({ orderId, reason: 'ORDER_CANCELLED' }),
    ).rejects.toThrow('No payment found');
    expect(await refundsFor(orderId)).toEqual([]);
  });
});

describe('OrdersConsumer replay after a lost offset', () => {
  it('should charge and refund nothing more when it reads retained events again', async () => {
    const consumers: OrdersConsumer[] = [app.get(OrdersConsumer)];
    const admin = new Kafka({ brokers: [process.env['KAFKA_BROKERS']!] }).admin();
    await admin.connect();

    const paid = await seedPayment('completed');
    const refunded = await seedPayment('refunded');
    const owed = await seedPayment('completed');
    const expired = randomId();
    for (const orderId of [paid, refunded, expired]) {
      const event = buildOrderCreatedEvent({ orderId });
      await publish(TOPIC, { ...event, data: { ...event.data, expiresAt: anHourAgo() } });
    }
    for (const orderId of [refunded, owed]) {
      await publish(UNFULFILLABLE_TOPIC, { data: { orderId, reason: 'ORDER_EXPIRED' } });
    }

    const caughtUp = async () => {
      for (const topic of [TOPIC, UNFULFILLABLE_TOPIC]) {
        const [{ partitions }] = await admin.fetchOffsets({
          groupId: 'payment-service',
          topics: [topic],
        });
        const [{ high }] = await admin.fetchTopicOffsets(topic);
        if (partitions[0].offset !== high) return false;
      }
      return true;
    };
    const snapshot = async () => ({
      paid: [await paymentsFor(paid), await refundsFor(paid)],
      refunded: [await paymentsFor(refunded), await refundsFor(refunded)],
      owed: [await paymentsFor(owed), await refundsFor(owed)],
      expired: [await paymentsFor(expired), await refundsFor(expired)],
    });
    const expected = {
      paid: [['completed'], []],
      refunded: [['refunded'], []],
      owed: [['completed'], ['requested']],
      expired: [[], []],
    };

    await expect.poll(caughtUp, { timeout: 45_000 }).toBe(true);
    expect(await snapshot()).toEqual(expected);

    // Lose the offsets, then start a new consumer as a new pod would.
    await consumers[0].onModuleDestroy();
    await admin.deleteGroups(['payment-service']);
    const logger = { info: () => {}, warn: () => {}, error: () => {} };
    const replaying = new OrdersConsumer(
      logger as never,
      app.get(ConfigService),
      app.get(PaymentsService),
      new OrdersConsumerStatus(),
    );
    replaying.onModuleInit();
    try {
      await expect.poll(caughtUp, { timeout: 45_000 }).toBe(true);
      expect(await snapshot()).toEqual(expected);
    } finally {
      await replaying.onModuleDestroy();
      await admin.disconnect();
    }
  });
});
