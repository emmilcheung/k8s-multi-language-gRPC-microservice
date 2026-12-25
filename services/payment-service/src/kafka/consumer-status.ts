import { Injectable } from '@nestjs/common';

/**
 * Whether the orders consumer is running, for the readiness probe.
 * `absent` means this application was built without a consumer.
 */
@Injectable()
export class OrdersConsumerStatus {
  private state: 'absent' | 'running' | 'stopped' = 'absent';

  markRunning(): void {
    this.state = 'running';
  }

  markStopped(): void {
    this.state = 'stopped';
  }

  assertRunning(): void {
    if (this.state === 'stopped') {
      throw new Error('Kafka consumer is not running');
    }
  }
}
