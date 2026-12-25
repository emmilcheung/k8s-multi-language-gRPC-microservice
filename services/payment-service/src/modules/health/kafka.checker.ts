import { Injectable } from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { Kafka } from 'kafkajs';
import { buildKafkaClientOptions } from '../../kafka/kafka.config';
import { within } from '../../kafka/bounded-wait';

/** A probe running at shutdown holds the HTTP server open until it answers. */
const PING_LIMIT_MS = 5_000;

@Injectable()
export class KafkaChecker {
  constructor(private readonly config: ConfigService) {}

  async ping(): Promise<void> {
    await within(this.fetchMetadata(), PING_LIMIT_MS);
  }

  private async fetchMetadata(): Promise<void> {
    const admin = new Kafka(buildKafkaClientOptions(this.config, 'payment-service-health')).admin();

    try {
      await admin.connect();
      await admin.fetchTopicMetadata({ topics: [] });
    } finally {
      await admin.disconnect().catch(() => undefined);
    }
  }
}
