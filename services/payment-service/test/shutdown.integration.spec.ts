/**
 * The built service as a process: SIGTERM, and a broker that comes up late.
 * The tests share one broker: absent for the first ones, gone after the last.
 */
import { afterAll, afterEach, beforeAll, describe, expect, it } from 'vitest';
import { PostgreSqlContainer, type StartedPostgreSqlContainer } from '@testcontainers/postgresql';
import { GenericContainer, Wait } from 'testcontainers';
import { Kafka, logLevel } from 'kafkajs';
import { Client } from 'pg';
import { spawn, execFileSync, type ChildProcess } from 'node:child_process';
import * as fs from 'node:fs';
import * as net from 'node:net';
import * as path from 'node:path';
import { randomUUID } from 'node:crypto';

const SERVICE_DIR = path.join(__dirname, '..');
// Inside node_modules so that the build resolves its dependencies.
const BUILD_DIR = path.join(SERVICE_DIR, 'node_modules/.cache/shutdown-build');
const KAFKA_PORT = 19097;
const BROKER = `localhost:${KAFKA_PORT}`;
const TOPIC = 'orders.order.created';

let pgContainer: StartedPostgreSqlContainer;
let kafkaContainer: Awaited<ReturnType<GenericContainer['start']>> | undefined;
let db: Client;
let mainDir: string;
let service: Service | undefined;

interface Service {
  process: ChildProcess;
  url: string;
  output: () => string;
  exited: Promise<{ code: number | null; signal: NodeJS.Signals | null }>;
}

/** The image builds `src` alone; here other files in the root nest it one level. */
function mainOf(buildDir: string): string {
  const nested = path.join(buildDir, 'src');
  return fs.existsSync(path.join(nested, 'main.js')) ? nested : buildDir;
}

beforeAll(async () => {
  execFileSync(
    'pnpm',
    ['exec', 'tsc', '-p', 'tsconfig.build.json', '--outDir', BUILD_DIR, '--incremental', 'false'],
    { cwd: SERVICE_DIR, stdio: 'inherit' },
  );
  mainDir = mainOf(BUILD_DIR);
  // The assets `nest build` copies.
  fs.cpSync(path.join(SERVICE_DIR, 'src'), mainDir, {
    recursive: true,
    filter: (file) => fs.statSync(file).isDirectory() || file.endsWith('.graphql'),
  });

  pgContainer = await new PostgreSqlContainer('postgres:16-alpine').start();
  db = new Client({ connectionString: pgContainer.getConnectionUri() });
  await db.connect();
  const migrationsDir = path.join(SERVICE_DIR, 'migrations');
  for (const file of fs.readdirSync(migrationsDir).sort()) {
    if (file.endsWith('.sql')) {
      await db.query(fs.readFileSync(path.join(migrationsDir, file), 'utf-8'));
    }
  }
}, 180_000);

afterEach(() => {
  service?.process.kill('SIGKILL');
  service = undefined;
});

afterAll(async () => {
  await db?.end();
  await kafkaContainer?.stop();
  await pgContainer?.stop();
  fs.rmSync(BUILD_DIR, { recursive: true, force: true });
});

async function freePort(): Promise<number> {
  const server = net.createServer();
  await new Promise<void>((resolve) => server.listen(0, resolve));
  const { port } = server.address() as net.AddressInfo;
  await new Promise((resolve) => server.close(resolve));
  return port;
}

async function until(what: string, check: () => Promise<boolean>, timeoutMs = 60_000) {
  const deadline = Date.now() + timeoutMs;
  while (!(await check().catch(() => false))) {
    if (Date.now() > deadline) {
      throw new Error(`Timed out waiting for ${what}\n${service?.output().slice(-4000) ?? ''}`);
    }
    await new Promise((resolve) => setTimeout(resolve, 200));
  }
}

/** Starts the service as the image does, with tracing preloaded. */
async function startService(): Promise<Service> {
  const port = await freePort();
  const child = spawn(
    process.execPath,
    ['--require', path.join(mainDir, 'tracing.js'), path.join(mainDir, 'main.js')],
    {
      cwd: BUILD_DIR,
      env: {
        PATH: process.env['PATH'],
        NODE_ENV: 'test',
        // No collector runs here, and the SDK would export to localhost without this.
        OTEL_SDK_DISABLED: 'true',
        PORT: String(port),
        DATABASE_URL: pgContainer.getConnectionUri(),
        STRIPE_SECRET_KEY: 'test_mock',
        KAFKA_BROKERS: BROKER,
        KAFKAJS_NO_PARTITIONER_WARNING: '1',
        ORDER_SERVICE_URL: 'http://localhost:1',
        ATTENDANCE_SERVICE_URL: 'http://localhost:1',
      },
      stdio: ['ignore', 'pipe', 'pipe'],
    },
  );
  let output = '';
  child.stdout.on('data', (chunk: Buffer) => (output += chunk.toString()));
  child.stderr.on('data', (chunk: Buffer) => (output += chunk.toString()));
  service = {
    process: child,
    url: `http://localhost:${port}`,
    output: () => output,
    exited: new Promise((resolve) => child.on('exit', (code, signal) => resolve({ code, signal }))),
  };
  await until('liveness', async () => (await fetch(`${service!.url}/healthz/live`)).ok);
  return service;
}

/** After a signal, expects exit 0 within the chart's grace period. */
async function expectCleanExit(running: Service): Promise<void> {
  const exit = await Promise.race([
    running.exited,
    new Promise((resolve) => setTimeout(resolve, 30_000, 'still running after 30s').unref()),
  ]);
  expect(exit, running.output().slice(-4000)).toEqual({ code: 0, signal: null });
  expect(running.output()).not.toMatch(/Cannot use a pool|Shutdown timed out/);
}

async function ready(running: Service): Promise<boolean> {
  return (await fetch(`${running.url}/healthz/ready`)).ok;
}

async function insertOutboxRow(): Promise<string> {
  const id = randomUUID();
  await db.query(`INSERT INTO outbox (id, topic, partition_key, payload) VALUES ($1, $2, $3, $4)`, [
    id,
    'payments.payment.captured',
    randomUUID(),
    { id },
  ]);
  return id;
}

async function published(id: string): Promise<boolean> {
  const { rows } = await db.query('SELECT published FROM outbox WHERE id = $1', [id]);
  return (rows[0] as { published: boolean }).published;
}

async function startKafka(): Promise<void> {
  if (kafkaContainer) return;
  kafkaContainer = await new GenericContainer('apache/kafka:3.7.0')
    .withExposedPorts({ container: 9092, host: KAFKA_PORT })
    .withEnvironment({
      KAFKA_NODE_ID: '1',
      KAFKA_PROCESS_ROLES: 'broker,controller',
      KAFKA_LISTENERS: 'PLAINTEXT://:9092,CONTROLLER://:9093',
      KAFKA_ADVERTISED_LISTENERS: `PLAINTEXT://${BROKER}`,
      KAFKA_LISTENER_SECURITY_PROTOCOL_MAP: 'CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT',
      KAFKA_CONTROLLER_QUORUM_VOTERS: '1@localhost:9093',
      KAFKA_CONTROLLER_LISTENER_NAMES: 'CONTROLLER',
      KAFKA_INTER_BROKER_LISTENER_NAME: 'PLAINTEXT',
      KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR: '1',
      KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR: '1',
      KAFKA_TRANSACTION_STATE_LOG_MIN_ISR: '1',
      KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS: '0',
    })
    .withWaitStrategy(Wait.forLogMessage('Kafka Server started').withStartupTimeout(90_000))
    .start();
}

function kafkaClient(): Kafka {
  return new Kafka({ brokers: [BROKER], logLevel: logLevel.NOTHING });
}

/** Queries of the service that are held up behind a table lock. */
async function blockedQueries(): Promise<number> {
  const { rows } = await db.query(
    `SELECT count(*)::int AS n FROM pg_stat_activity WHERE wait_event_type = 'Lock'`,
  );
  return (rows[0] as { n: number }).n;
}

describe('payment-service process', () => {
  it('should exit 0 on SIGTERM when no broker is reachable', async () => {
    const running = await startService();

    running.process.kill('SIGTERM');

    await expectCleanExit(running);
  });

  it('should publish waiting outbox rows once a broker comes up late', async () => {
    const running = await startService();
    const id = await insertOutboxRow();
    await until('a failed relay connection', () =>
      Promise.resolve(running.output().includes('Outbox relay could not connect')),
    );
    expect(await ready(running)).toBe(false);
    expect(await published(id)).toBe(false);

    await startKafka();

    await until('the row to be published', () => published(id));
    await until('readiness', () => ready(running));
    expect(running.output().match(/Outbox relay Kafka producer connected/g)).toHaveLength(1);
    running.process.kill('SIGTERM');
    await expectCleanExit(running);
  }, 180_000);

  it('should finish running requests and the record before closing Postgres', async () => {
    await startKafka();
    const running = await startService();
    await until('readiness', () => ready(running));
    const orderId = randomUUID();
    const lock = new Client({ connectionString: pgContainer.getConnectionUri() });
    await lock.connect();
    const producer = kafkaClient().producer();
    await producer.connect();
    try {
      await lock.query('BEGIN');
      await lock.query('LOCK TABLE payments, saved_payment_methods IN ACCESS EXCLUSIVE MODE');
      await producer.send({
        topic: TOPIC,
        messages: [
          { value: JSON.stringify({ data: { orderId, userId: randomUUID(), amount: 2500 } }) },
        ],
      });
      const response = fetch(`${running.url}/api/payments/methods`, {
        headers: { 'x-user-id': randomUUID() },
      }).then((res) => res.status);
      response.catch(() => undefined);
      const query = fetch(`${running.url}/graphql`, {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'x-user-id': randomUUID() },
        body: JSON.stringify({ query: `{ payment(id: "${randomUUID()}") { id } }` }),
      }).then((res) => res.json());
      query.catch(() => undefined);
      await until('the record and both requests', async () => (await blockedQueries()) === 3);

      running.process.kill('SIGTERM');
      await until('the shutdown to start', () =>
        Promise.resolve(running.output().includes('SIGTERM received')),
      );
      await new Promise((resolve) => setTimeout(resolve, 1000));
      expect(running.process.exitCode).toBeNull();
      await lock.query('COMMIT');

      expect(await response).toBe(200);
      expect(await query).toEqual({ data: { payment: null } });
      await expectCleanExit(running);
      // With a healthy broker the group is left properly.
      expect(running.output()).not.toContain('abandoned');
    } finally {
      await lock.end();
      await producer.disconnect();
    }

    const { rows } = await db.query('SELECT status FROM payments WHERE order_id = $1', [orderId]);
    expect(rows).toEqual([{ status: 'completed' }]);
    // The record's offset was committed, so no instance processes it again.
    const admin = kafkaClient().admin();
    await admin.connect();
    const [offsets] = await admin.fetchOffsets({ groupId: 'payment-service', topics: [TOPIC] });
    await admin.disconnect();
    expect(offsets.partitions.map((p) => p.offset)).toEqual(['1']);
  }, 180_000);

  it('should exit 0 on SIGINT', async () => {
    const running = await startService();

    running.process.kill('SIGINT');

    await expectCleanExit(running);
    expect(running.output()).toContain('SIGINT received');
  });

  it('should exit 0 and keep the row when the broker stops answering', async () => {
    await startKafka();
    const running = await startService();
    await until('readiness', () => ready(running));
    execFileSync('docker', ['pause', kafkaContainer!.getId()]);
    try {
      const id = await insertOutboxRow();
      // Long enough for the relay to be in the middle of sending it.
      await new Promise((resolve) => setTimeout(resolve, 1500));

      running.process.kill('SIGTERM');

      await expectCleanExit(running);
      expect(await published(id)).toBe(false);
      await db.query('DELETE FROM outbox WHERE id = $1', [id]);
    } finally {
      execFileSync('docker', ['unpause', kafkaContainer!.getId()]);
    }
  }, 180_000);

  it('should exit 0 on SIGTERM while waiting to join a group with a dead member', async () => {
    await startKafka();
    const dead = await startService();
    await until('readiness', () => ready(dead));
    dead.process.kill('SIGKILL');
    await dead.exited;
    const running = await startService();
    const admin = kafkaClient().admin();
    await admin.connect();
    // The broker waits for the dead member until its session expires.
    await until('the join to be waiting', async () => {
      const { groups } = await admin.describeGroups(['payment-service']);
      return groups[0]?.state === 'PreparingRebalance';
    });

    running.process.kill('SIGTERM');

    await expectCleanExit(running);
    // Both members have to expire before a later instance can join.
    await until(
      'the group to empty',
      async () => (await admin.describeGroups(['payment-service'])).groups[0]?.state === 'Empty',
      90_000,
    );
    await admin.disconnect();
  }, 180_000);

  it('should exit 0 on SIGTERM when the broker has gone away', async () => {
    await startKafka();
    const running = await startService();
    await until('readiness', () => ready(running));
    await kafkaContainer!.stop();
    kafkaContainer = undefined;
    const id = await insertOutboxRow();
    // Long enough for the relay to be in the middle of sending it.
    await new Promise((resolve) => setTimeout(resolve, 2000));

    const signalled = Date.now();
    running.process.kill('SIGTERM');

    await expectCleanExit(running);
    console.log(`shutdown without a broker took ${Date.now() - signalled}ms`);
    expect(await published(id)).toBe(false);
  }, 180_000);
});
