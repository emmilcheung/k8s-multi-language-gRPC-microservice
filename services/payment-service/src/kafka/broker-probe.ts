import { ConfigService } from '@nestjs/config';
import * as net from 'net';
import { getKafkaBrokers } from './kafka.config';

/**
 * Resolves true as soon as one broker accepts a TCP connection within 1 second.
 *
 * Kafka clients must only be constructed once it does: KafkaJS can throw an
 * uncatchable error after exhausting its retries against a broker that stays
 * unreachable (e.g. local development with Kafka disabled).
 */
export function isAnyBrokerReachable(config: ConfigService): Promise<boolean> {
  const probes = getKafkaBrokers(config).map((broker) => {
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
