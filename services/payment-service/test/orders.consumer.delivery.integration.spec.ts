/**
 * Delivery guarantees of the production OrdersConsumer against a real broker.
 *
 * The consumer reaches the broker through a TCP proxy, so the test can make the
 * broker unreachable for it while still producing and reading offsets directly.
 */
import * as net from 'net';
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { GenericContainer, Wait } from 'testcontainers';
import { v4 as uuidv4 } from 'uuid';
import { ConfigResourceTypes, Kafka, logLevel, type Admin, type Producer } from 'kafkajs';

import { OrdersConsumer } from '../src/kafka/orders.consumer';
import { OrdersConsumerStatus } from '../src/kafka/consumer-status';
import { HealthController } from '../src/modules/health/health.controller';

const TOPIC = 'orders.order.created';
const DLQ_TOPIC = `${TOPIC}.dlq`;
const UNFULFILLABLE_TOPIC = 'orders.order.unfulfillable';
const GROUP = 'payment-service';
const DIRECT_PORT = 19094;
const BROKER_PORT = 19095;
const PROXY_PORT = 19096;
const PARTITIONS = 3;

let kafkaContainer: Awaited<ReturnType<GenericContainer['start']>>;
let admin: Admin;
let producer: Producer;
const running: OrdersConsumer[] = [];

// ── Broker reachability ──────────────────────────────────────────────────────

const sockets = new Set<net.Socket>();
let proxy: net.Server | null = null;

async function startProxy(): Promise<void> {
  proxy = net.createServer((client) => {
    const upstream = net.connect(BROKER_PORT, 'localhost');
    for (const socket of [client, upstream]) {
      sockets.add(socket);
      socket.on('error', () => undefined);
      socket.on('close', () => {
        sockets.delete(socket);
        client.destroy();
        upstream.destroy();
      });
    }
    client.pipe(upstream).pipe(client);
  });
  await new Promise<void>((resolve) => proxy!.listen(PROXY_PORT, resolve));
}

async function stopProxy(): Promise<void> {
  const server = proxy;
  proxy = null;
  if (!server) return;
  const closed = new Promise((resolve) => server.close(resolve));
  for (const socket of sockets) socket.destroy();
  await closed;
}

// ── Helpers ──────────────────────────────────────────────────────────────────

const pause = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

/** The deadline is generous on purpose: it bounds a failure, not the speed. */
async function until(what: string, check: () => unknown, timeoutMs = 45_000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (!(await check())) {
    if (Date.now() > deadline) throw new Error(`Timed out waiting for ${what}`);
    await pause(100);
  }
}

async function committed(partition: number, topic = TOPIC): Promise<string> {
  const [result] = await admin.fetchOffsets({ groupId: GROUP, topics: [topic] });
  return result.partitions.find((p) => p.partition === partition)!.offset;
}

async function copiesIn(topic: string): Promise<number> {
  const offsets = await admin.fetchTopicOffsets(topic);
  return offsets.reduce((total, p) => total + Number(p.high) - Number(p.low), 0);
}

const USER_MARKER = '7f3a7f3a-0000-4000-8000-7f3a7f3a7f3a';
const labels = new Map<string, string>();

/** An order id for a readable label, which the harness reports back. */
function orderIdFor(label: string): string {
  const orderId = uuidv4();
  labels.set(orderId, label);
  return orderId;
}

function orderCreated(label: string) {
  return { data: { orderId: orderIdFor(label), userId: USER_MARKER, amount: 918273 } };
}

async function produce(partition: number, orderId: string): Promise<void> {
  await producer.send({
    topic: TOPIC,
    messages: [{ partition, value: JSON.stringify(orderCreated(orderId)) }],
  });
}

interface Harness {
  consumer: OrdersConsumer;
  /** Order ids in the order they reached the payments service. */
  seen: string[];
  logs: string[];
  health: HealthController;
  ready: () => Promise<boolean>;
}

function buildConsumer(
  handle: (orderId: string) => void = () => undefined,
  onWarn: () => void = () => undefined,
): Harness {
  const seen: string[] = [];
  const logs: string[] = [];
  const record = (...args: unknown[]) => void logs.push(JSON.stringify(args));
  const logger = {
    info: record,
    error: record,
    warn: (...args: unknown[]) => {
      record(...args);
      onWarn();
    },
  };
  const config = {
    get: (_key: string, fallback: string) => fallback,
    getOrThrow: () => `localhost:${PROXY_PORT}`,
  };
  const payments = {
    processOrderCreatedEvent: (event: { orderId: string }) => {
      const label = labels.get(event.orderId)!;
      seen.push(label);
      return new Promise<void>((resolve) => {
        handle(label);
        resolve();
      });
    },
    processOrderUnfulfillableEvent: () => Promise.resolve(),
  };
  const status = new OrdersConsumerStatus();
  const consumer = new OrdersConsumer(logger as never, config as never, payments as never, status);
  // Database and broker checks pass, so readiness shows only the consumer.
  const health = new HealthController(
    { execute: () => Promise.resolve() } as never,
    { ping: () => Promise.resolve() } as never,
    { verify: () => Promise.resolve() } as never,
    status,
  );
  const ready = async () => {
    let code = 0;
    const response = {
      status: (value: number) => {
        code = value;
        return response;
      },
      json: () => response,
    };
    await health.ready(response as never);
    return code === 200;
  };
  return { consumer, seen, logs, health, ready };
}

async function start(harness: Harness): Promise<Harness> {
  running.push(harness.consumer);
  await Promise.resolve(harness.consumer.onModuleInit());
  return harness;
}

async function started(harness: Harness): Promise<Harness> {
  await start(harness);
  await until('the consumer to join its group', async () => {
    const { groups } = await admin.describeGroups([GROUP]);
    return groups[0].state === 'Stable' && groups[0].members.length > 0;
  });
  return harness;
}

async function stopAll(): Promise<void> {
  await Promise.all(running.splice(0).map((consumer) => consumer.onModuleDestroy()));
}

beforeAll(async () => {
  kafkaContainer = await new GenericContainer('apache/kafka:3.7.0')
    .withExposedPorts(
      { container: 9092, host: BROKER_PORT },
      { container: 9094, host: DIRECT_PORT },
    )
    .withEnvironment({
      KAFKA_NODE_ID: '1',
      KAFKA_PROCESS_ROLES: 'broker,controller',
      KAFKA_LISTENERS: 'PLAINTEXT://:9092,DIRECT://:9094,CONTROLLER://:9093',
      KAFKA_ADVERTISED_LISTENERS: `PLAINTEXT://localhost:${PROXY_PORT},DIRECT://localhost:${DIRECT_PORT}`,
      KAFKA_LISTENER_SECURITY_PROTOCOL_MAP:
        'CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT,DIRECT:PLAINTEXT',
      KAFKA_CONTROLLER_QUORUM_VOTERS: '1@localhost:9093',
      KAFKA_CONTROLLER_LISTENER_NAMES: 'CONTROLLER',
      KAFKA_INTER_BROKER_LISTENER_NAME: 'DIRECT',
      KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR: '1',
      KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR: '1',
      KAFKA_TRANSACTION_STATE_LOG_MIN_ISR: '1',
      KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS: '0',
    })
    .withWaitStrategy(Wait.forLogMessage('Kafka Server started').withStartupTimeout(90_000))
    .start();

  process.env['KAFKAJS_NO_PARTITIONER_WARNING'] = '1';
  const kafka = new Kafka({
    brokers: [`localhost:${DIRECT_PORT}`],
    logLevel: logLevel.NOTHING,
  });
  admin = kafka.admin();
  producer = kafka.producer();
  await admin.connect();
  await producer.connect();
}, 150_000);

afterAll(async () => {
  await producer?.disconnect();
  await admin?.disconnect();
  await kafkaContainer?.stop();
});

const TOPICS = [TOPIC, DLQ_TOPIC, UNFULFILLABLE_TOPIC, `${UNFULFILLABLE_TOPIC}.dlq`];

beforeEach(async () => {
  await startProxy();
  // Topic and group deletion are asynchronous, hence the retried create.
  await admin.deleteGroups([GROUP]).catch(() => undefined);
  const existing = await admin.listTopics();
  const stale = TOPICS.filter((topic) => existing.includes(topic));
  if (stale.length) await admin.deleteTopics({ topics: stale });
  await until('topics to be recreated', async () => {
    try {
      // False when they exist already; leadership is checked separately.
      await admin.createTopics({
        waitForLeaders: false,
        topics: TOPICS.map((topic) => ({ topic, numPartitions: PARTITIONS })),
      });
      await Promise.all(TOPICS.map((topic) => admin.fetchTopicOffsets(topic)));
      return true;
    } catch {
      return false;
    }
  });
});

afterEach(async () => {
  await stopAll();
  await stopProxy();
});

// ── Tests ────────────────────────────────────────────────────────────────────

describe('OrdersConsumer delivery', () => {
  it('orders consumer should handle records produced while it was down when a partition has no committed offset', async () => {
    const first = await started(buildConsumer());
    await produce(0, 'live');
    await until('the first commit', async () => (await committed(0)) === '1');
    await stopAll();
    expect(await committed(1)).toBe('-1');

    await produce(0, 'down-on-committed-partition');
    await produce(1, 'down-on-new-partition');
    const second = await started(buildConsumer());

    await until('both records', () => second.seen.length >= 2);
    await until('the commits', async () => (await committed(1)) === '1');
    expect(first.seen).toEqual(['live']);
    expect([...second.seen].sort()).toEqual([
      'down-on-committed-partition',
      'down-on-new-partition',
    ]);
    expect(await committed(0)).toBe('2');
  });

  it('orders consumer should neither commit nor skip a record while its DLQ refuses it', async () => {
    const setDlqLimit = (bytes: string) =>
      admin.alterConfigs({
        validateOnly: false,
        resources: [
          {
            type: ConfigResourceTypes.TOPIC,
            name: DLQ_TOPIC,
            configEntries: [{ name: 'max.message.bytes', value: bytes }],
          },
        ],
      });
    await setDlqLimit('1');
    const poison = (orderId: string) => {
      if (orderId === 'poison') {
        throw new Error(`Failed query, params: ${USER_MARKER},918273`);
      }
    };
    const attempts = (harness: Harness) => harness.seen.filter((id) => id === 'poison').length;

    const first = await started(buildConsumer(poison));
    await produce(0, 'poison');
    await produce(0, 'behind-poison');
    await produce(1, 'other-partition');

    // Two rounds of three attempts: it was fetched again after the DLQ refused it.
    await until(
      'a second round, or a commit',
      async () => attempts(first) >= 6 || (await committed(0)) !== '-1',
    );
    expect(await committed(0)).toBe('-1');
    expect(await committed(1)).toBe('1');
    expect(await copiesIn(DLQ_TOPIC)).toBe(0);
    expect(first.seen).not.toContain('behind-poison');
    expect(await first.ready()).toBe(true);
    await stopAll();
    expect(await committed(0)).toBe('-1');

    const second = await started(buildConsumer(poison));
    await until('the record to be tried after a restart', () => attempts(second) >= 3);
    expect(await committed(0)).toBe('-1');

    await setDlqLimit('1048588');
    await until('the partition to drain', async () => (await committed(0)) === '2');
    expect(await copiesIn(DLQ_TOPIC)).toBe(1);
    expect(second.seen.filter((id) => id === 'behind-poison')).toHaveLength(1);

    // Nothing from the event body reaches the logs.
    const logs = [...first.logs, ...second.logs].join('\n');
    expect(logs).not.toContain(USER_MARKER);
    expect(logs).not.toContain('918273');
  });

  it('orders consumer should start consuming by itself when the broker was unreachable at startup', async () => {
    await stopProxy();
    const harness = await start(buildConsumer());
    await produce(0, 'produced-during-outage');

    expect(await harness.ready()).toBe(false);
    expect(harness.health.live()).toEqual({ status: 'ok' });
    await until('a few failed attempts', () => harness.logs.length >= 3);
    expect(harness.seen).toEqual([]);

    await startProxy();

    await until('the record', () => harness.seen.includes('produced-during-outage'));
    await until('readiness', () => harness.ready());
    await until('the commit', async () => (await committed(0)) === '1');
  });

  it('orders consumer should start a new consumer when KafkaJS stops it for a non-retriable error', async () => {
    let thrown = false;
    let failures = 1;
    const harness = await started(
      buildConsumer(
        () => {
          if (failures-- > 0) throw new Error('transient');
        },
        () => {
          if (thrown) return;
          thrown = true;
          // KafkaJS never retries a TypeError; it stops the consumer.
          throw new TypeError('not retriable');
        },
      ),
    );

    await produce(0, 'crashes-the-consumer');

    await until('the commit', async () => (await committed(0)) === '1');
    expect(harness.seen).toEqual(['crashes-the-consumer', 'crashes-the-consumer']);
    await until('readiness', () => harness.ready());
  });

  it('orders consumer should neither commit nor dead-letter a record when shut down mid-retry', async () => {
    let shutdown: Promise<void> | undefined;
    const first: Harness = buildConsumer(() => {
      shutdown = first.consumer.onModuleDestroy();
      throw new Error('database unavailable');
    });
    await started(first);
    await produce(0, 'interrupted');

    await until('the shutdown to begin', () => shutdown !== undefined);
    await shutdown;
    running.splice(0);
    expect(first.seen).toEqual(['interrupted']);
    expect(await committed(0)).toBe('-1');
    expect(await copiesIn(DLQ_TOPIC)).toBe(0);

    const second = await started(buildConsumer());
    await until('the commit', async () => (await committed(0)) === '1');
    expect(second.seen).toEqual(['interrupted']);
    expect(await copiesIn(DLQ_TOPIC)).toBe(0);
  });
});
