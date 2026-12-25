import { Injectable, OnModuleInit, OnModuleDestroy } from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { InjectPinoLogger, PinoLogger } from 'nestjs-pino';
import { Kafka, Consumer, EachBatchPayload, KafkaMessage, Producer } from 'kafkajs';
import * as net from 'net';
import { setTimeout as delay } from 'timers/promises';
import { PaymentsService } from '../modules/payments/payments.service';
import { withKafkaConsumerSpan, withKafkaProducerSpan } from './trace-context';
import { buildKafkaClientOptions, getKafkaBrokers } from './kafka.config';
import { OrdersConsumerStatus } from './consumer-status';
import { safeErrorFields } from '../common/logging/safe-error';
import { orderCreatedSchema, orderUnfulfillableSchema } from './order-events';

const ORDER_CREATED_TOPIC = 'orders.order.created';
const ORDER_UNFULFILLABLE_TOPIC = 'orders.order.unfulfillable';
const TOPICS = [ORDER_CREATED_TOPIC, ORDER_UNFULFILLABLE_TOPIC];
const MAX_RETRIES = 3;
const DLQ_REDELIVERY_DELAY_MS = 5_000;
const HEARTBEAT_EVERY_MS = 3_000;
const MAX_CONNECT_DELAY_MS = 30_000;

/** The paths are the schema's own keys, never anything taken from the record. */
function invalid(error: { issues: { path: PropertyKey[] }[] }): { invalidFields: string[] } {
  return { invalidFields: error.issues.map((issue) => issue.path.map(String).join('.')) };
}

@Injectable()
export class OrdersConsumer implements OnModuleInit, OnModuleDestroy {
  private consumer: Consumer | null = null;
  private producer: Producer | null = null;
  private connecting: Promise<void> = Promise.resolve();
  /** Aborted on shutdown; cuts short every wait. */
  private readonly shutdown = new AbortController();
  private readonly resumeTimers = new Set<NodeJS.Timeout>();

  constructor(
    @InjectPinoLogger(OrdersConsumer.name)
    private readonly logger: PinoLogger,
    private readonly config: ConfigService,
    private readonly paymentsService: PaymentsService,
    private readonly status: OrdersConsumerStatus,
  ) {
    this.status.markStopped();
  }

  /**
   * Connects in the background, so the application starts (and stays live)
   * without a broker. Readiness reports the consumer until it has joined.
   */
  onModuleInit() {
    this.connecting = this.connectUntilStarted();
  }

  async onModuleDestroy() {
    this.shutdown.abort();
    for (const timer of this.resumeTimers) clearTimeout(timer);
    this.resumeTimers.clear();
    await this.connecting;
    await this.disconnect();
    this.status.markStopped();
  }

  private get stopping(): boolean {
    return this.shutdown.signal.aborted;
  }

  private async connectUntilStarted(): Promise<void> {
    for (let attempt = 1; !this.stopping; attempt++) {
      try {
        await this.startConsumer();
        return;
      } catch (err) {
        await this.disconnect();
        const retryInMs = Math.min(1000 * 2 ** (attempt - 1), MAX_CONNECT_DELAY_MS);
        this.logger.warn(
          { attempt, retryInMs, err: err instanceof Error ? err.message : String(err) },
          'Kafka consumer could not start — retrying',
        );
        await this.wait(retryInMs);
      }
    }
  }

  private async startConsumer(): Promise<void> {
    // The Kafka clients must only be constructed once a broker accepts TCP
    // connections: KafkaJS can throw an uncatchable error after exhausting its
    // retries against a broker that stays unreachable (e.g. local development
    // with Kafka disabled).
    if (!(await this.isAnyBrokerReachable())) {
      throw new Error('Kafka broker unreachable');
    }

    const kafka = new Kafka(buildKafkaClientOptions(this.config, 'payment-service'));
    const consumer = kafka.consumer({ groupId: 'payment-service' });
    this.consumer = consumer;
    this.producer = kafka.producer();

    consumer.on(consumer.events.GROUP_JOIN, () => this.status.markRunning());
    consumer.on(consumer.events.STOP, () => this.status.markStopped());
    consumer.on(consumer.events.CRASH, ({ payload }) => {
      this.status.markStopped();
      // KafkaJS restarts by itself after errors it considers retriable, and
      // otherwise leaves the consumer stopped for good.
      if (!payload.restart) this.restart();
      // KafkaJS schedules its restart right after this event; a shutdown that is
      // already under way has to cancel it once it exists.
      else if (this.stopping) setImmediate(() => void consumer.disconnect().catch(() => undefined));
    });

    await this.producer.connect();
    await consumer.connect();
    // Read from the earliest retained record when the group has no committed
    // offset, so nothing produced while the service was away is skipped.
    await consumer.subscribe({ topics: TOPICS, fromBeginning: true });
    await consumer.run({
      // Offsets are resolved one record at a time in handleBatch.
      eachBatchAutoResolve: false,
      eachBatch: (payload) => this.handleBatch(payload),
    });
    this.logger.info({ topics: TOPICS }, 'Kafka consumer started');
  }

  private restart(): void {
    this.connecting = this.connecting.then(async () => {
      this.logger.error('Kafka consumer crashed — starting a new one');
      await this.disconnect();
      await this.wait(DLQ_REDELIVERY_DELAY_MS);
      await this.connectUntilStarted();
    });
  }

  private async disconnect(): Promise<void> {
    const { consumer, producer } = this;
    this.consumer = null;
    this.producer = null;
    try {
      await consumer?.disconnect();
    } catch {
      /* ignore if never connected */
    }
    try {
      await producer?.disconnect();
    } catch {
      /* ignore if never connected */
    }
  }

  private async wait(ms: number): Promise<void> {
    await delay(ms, undefined, { signal: this.shutdown.signal }).catch(() => undefined);
  }

  /** Resolves true as soon as one broker accepts a TCP connection within 1 second. */
  private async isAnyBrokerReachable(): Promise<boolean> {
    const probes = getKafkaBrokers(this.config).map((broker) => {
      const [host, port] = broker.split(':');
      return new Promise<void>((resolve, reject) => {
        const socket = new net.Socket();
        const done = (reachable: boolean) => {
          socket.destroy();
          if (reachable) resolve();
          else reject(new Error('unreachable'));
        };
        socket.setTimeout(1000);
        socket.once('connect', () => done(true));
        socket.once('error', () => done(false));
        socket.once('timeout', () => done(false));
        socket.connect(Number(port || 9092), host);
      });
    });
    return Promise.any(probes).then(
      () => true,
      () => false,
    );
  }

  /**
   * Resolves (and so commits) a record only once it has been processed or
   * dead-lettered. Otherwise its partition is paused and the record is fetched
   * again later, while other partitions carry on. Nothing is thrown to KafkaJS,
   * which would stop the consumer on errors it considers not retriable.
   */
  private async handleBatch(payload: EachBatchPayload): Promise<void> {
    const { topic, partition } = payload.batch;
    // Keeps the group membership alive however long one record takes. A failed
    // heartbeat (rebalance) surfaces again on the runner's own calls.
    const keepAlive = setInterval(
      () => void payload.heartbeat().catch(() => undefined),
      HEARTBEAT_EVERY_MS,
    );
    try {
      for (const message of payload.batch.messages) {
        if (!payload.isRunning() || payload.isStale() || this.stopping) return;

        if (!(await this.handleMessage(topic, message))) {
          if (!this.stopping) {
            this.logger.error(
              { topic, partition, offset: message.offset, retryInMs: DLQ_REDELIVERY_DELAY_MS },
              'Record not handled — holding the partition and trying it again',
            );
            this.resumeLater(payload.pause());
          }
          return;
        }

        payload.resolveOffset(message.offset);
        await payload.heartbeat();
      }
    } finally {
      clearInterval(keepAlive);
    }
  }

  private resumeLater(resume: () => void): void {
    const timer = setTimeout(() => {
      this.resumeTimers.delete(timer);
      try {
        resume();
      } catch {
        // The consumer was replaced meanwhile; a new one starts unpaused.
      }
    }, DLQ_REDELIVERY_DELAY_MS);
    this.resumeTimers.add(timer);
  }

  /** True once the record may be committed. */
  private async handleMessage(topic: string, message: KafkaMessage): Promise<boolean> {
    return withKafkaConsumerSpan(`kafka consume ${topic}`, message.headers, async () => {
      const raw = message.value?.toString();
      if (!raw) {
        // No producer writes these, so keep the copy: its key and headers are
        // all that is left to trace where it came from.
        this.logger.error({ topic }, 'Empty Kafka message — routing to DLQ');
        return this.sendToDlq(topic, message, 'EMPTY_MESSAGE');
      }

      let parsed: unknown;
      try {
        parsed = JSON.parse(raw);
      } catch {
        this.logger.error({ topic }, 'Failed to parse Kafka message — routing to DLQ');
        return this.sendToDlq(topic, message, 'PARSE_ERROR');
      }

      const handle = this.handlerFor(topic, parsed);
      if ('invalidFields' in handle) {
        // Field names only: the values are untrusted.
        this.logger.error(
          { topic, invalidFields: handle.invalidFields },
          'Invalid event payload — routing to DLQ',
        );
        return this.sendToDlq(topic, message, 'INVALID_PAYLOAD');
      }

      for (let attempt = 1; attempt <= MAX_RETRIES; attempt++) {
        try {
          await handle.run();
          return true;
        } catch (err) {
          const retryInMs = Math.min(1000 * 2 ** (attempt - 1), 8000);
          this.logger.warn(
            { attempt, topic, orderId: handle.orderId, ...safeErrorFields(err) },
            'Processing failed',
          );
          if (attempt < MAX_RETRIES) {
            await this.wait(retryInMs);
          }
          if (this.stopping) return false;
        }
      }

      this.logger.error(
        { topic, orderId: handle.orderId },
        'All retries exhausted — routing to DLQ',
      );
      return this.sendToDlq(topic, message, 'MAX_RETRIES_EXCEEDED');
    });
  }

  /** Validates the payload for its topic; invalid ones belong in the DLQ. */
  private handlerFor(
    topic: string,
    parsed: unknown,
  ): { orderId: string; run: () => Promise<void> } | { invalidFields: string[] } {
    if (topic === ORDER_UNFULFILLABLE_TOPIC) {
      const result = orderUnfulfillableSchema.safeParse(parsed);
      if (!result.success) return invalid(result.error);
      const { data } = result.data;
      return {
        orderId: data.orderId,
        run: () => this.paymentsService.processOrderUnfulfillableEvent(data),
      };
    }
    const result = orderCreatedSchema.safeParse(parsed);
    if (!result.success) return invalid(result.error);
    const { data } = result.data;
    return {
      orderId: data.orderId,
      run: () => this.paymentsService.processOrderCreatedEvent(data),
    };
  }

  /** False when the DLQ did not accept the record. */
  private async sendToDlq(topic: string, message: KafkaMessage, reason: string): Promise<boolean> {
    const dlqTopic = `${topic}.dlq`;
    try {
      await withKafkaProducerSpan(`kafka publish ${dlqTopic}`, undefined, async (headers) => {
        if (!this.producer) throw new Error('Kafka producer is not connected');
        await this.producer.send({
          topic: dlqTopic,
          messages: [
            {
              key: message.key,
              value: message.value,
              headers: { ...message.headers, ...headers, 'x-dlq-reason': reason },
            },
          ],
        });
      });
      return true;
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Unknown';
      this.logger.error({ topic: dlqTopic, err: msg }, 'Failed to send message to DLQ');
      return false;
    }
  }
}
