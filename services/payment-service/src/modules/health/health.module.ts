import { Module } from '@nestjs/common';
import { HealthController } from './health.controller';
import { KafkaChecker } from './kafka.checker';
import { SchemaChecker, SchemaStartupVerifier } from './schema.checker';
import { OrdersConsumerStatus } from '../../kafka/consumer-status';

@Module({
  controllers: [HealthController],
  providers: [KafkaChecker, SchemaChecker, SchemaStartupVerifier, OrdersConsumerStatus],
  exports: [OrdersConsumerStatus],
})
export class HealthModule {}
