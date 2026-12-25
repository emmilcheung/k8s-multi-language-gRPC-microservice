package com.ticketing.orders.config;

import org.apache.kafka.common.TopicPartition;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Primary;
import org.springframework.kafka.annotation.EnableKafka;
import org.springframework.kafka.core.KafkaAdmin;
import org.springframework.kafka.core.KafkaOperations;
import org.springframework.kafka.core.KafkaTemplate;
import org.springframework.kafka.listener.CommonErrorHandler;
import org.springframework.kafka.listener.DeadLetterPublishingRecoverer;
import org.springframework.kafka.listener.DefaultErrorHandler;
import org.springframework.kafka.support.KafkaUtils;
import org.springframework.kafka.support.LoggingProducerListener;
import org.springframework.kafka.support.ProducerListener;
import org.springframework.util.backoff.BackOff;
import org.springframework.util.backoff.ExponentialBackOff;

import java.time.Duration;
import java.util.Map;

/**
 * Kafka consumer error handling and dead-letter topic configuration.
 *
 * Policy (AGENTS.md §3.5):
 * - On processing failure: three retries after the first delivery, with exponential
 *   back-off (1 s, 2 s, 4 s).
 * - After retries exhausted: route to the Dead Letter Topic (<original-topic>.dlq), then
 *   commit the record's offset.
 * - Never silently discard a message.
 *
 * Note: NewTopic @Beans are intentionally omitted — they trigger KafkaAdmin
 * initialisation which blocks at startup when the broker is unreachable (local dev
 * with Kafka disabled). Topics, including the .dlq ones, are provisioned from
 * infra/helm/files/topics.yaml; managed Kafka does not auto-create them.
 */
@Configuration
@EnableKafka
public class KafkaConfig {

    // Keys and payloads can hold customer data, and Spring Kafka prints the whole record
    // when it logs a failed send at DEBUG.
    static {
        KafkaUtils.setProducerRecordFormatter(
                record -> "topic=" + record.topic() + " partition=" + record.partition());
    }

    /** Injected from {@code spring.kafka.bootstrap-servers} / {@code KAFKA_BROKERS} env var. */
    @Value("${spring.kafka.bootstrap-servers}")
    private String bootstrapServers;

    /**
     * Override the auto-configured KafkaAdmin with one that never blocks at startup.
     * {@code autoCreate = false} means it will not attempt to create topics on
     * application startup. This prevents the context refresh from blocking/timing out
     * when the Kafka broker is unavailable (e.g. local dev with Kafka disabled).
     *
     * Previously hardcoded to "localhost:9092" — now reads from spring.kafka.bootstrap-servers
     * so it works in all environments.
     */
    @Bean
    @Primary
    public KafkaAdmin kafkaAdmin() {
        KafkaAdmin admin = new KafkaAdmin(Map.of(
                "bootstrap.servers", bootstrapServers,
                "request.timeout.ms", "1000",
                "default.api.timeout.ms", "1000"
        ));
        admin.setAutoCreate(false);
        admin.setFatalIfBrokerNotAvailable(false);
        return admin;
    }

    /**
     * Logs a failed send with its topic, partition and cause, but without key and payload.
     * It replaces Boot's default listener, so it covers every send through the template:
     * the outbox relay and the .dlq publish.
     */
    @Bean
    public ProducerListener<Object, Object> kafkaProducerListener() {
        LoggingProducerListener<Object, Object> listener = new LoggingProducerListener<>();
        listener.setIncludeContents(false);
        return listener;
    }

    // ── Error handler with DLQ ────────────────────────────────────────────────

    /** Suffix of the dead-letter topic provisioned next to every consumed topic. */
    public static final String DLQ_SUFFIX = ".dlq";

    /** Longest the consumer thread waits for the broker to acknowledge a dead-letter publish. */
    static final Duration DLQ_SEND_TIMEOUT = Duration.ofSeconds(30);

    /**
     * Global error handler applied to all @KafkaListener containers.
     *
     * Three retries after the first delivery, with exponential back-off starting at 1 s and
     * doubling each time (1 s, 2 s, 4 s). After the last retry the message is forwarded to
     * "<original-topic>.dlq".
     */
    @Bean
    public CommonErrorHandler kafkaErrorHandler(KafkaTemplate<String, String> kafkaTemplate) {
        ExponentialBackOff backOff = new ExponentialBackOff(1_000L, 2.0);
        backOff.setMaxAttempts(3);

        return deadLetterErrorHandler(kafkaTemplate, backOff);
    }

    /**
     * Builds the retry-then-dead-letter handler.
     *
     * <p>The destination is {@code <topic>.dlq} with <em>no fixed partition</em>. The .dlq
     * topics have fewer partitions (3) than their sources (6 to 12), so the source partition
     * number is not a valid target for a record from partition 5 or higher. Spring's default
     * only copes by looking up the topic's partitions for every dead-lettered record; with no
     * partition the producer picks one from the record key, so records with the same key
     * stay together, with no lookup. The original topic, partition and offset travel in the
     * {@code kafka_dlt-original-*} headers, next to the exception headers.
     *
     * <p>Once the .dlq topic has acknowledged the record, its offset is committed, so a
     * restart or rebalance does not dead-letter it again. Without this the offset moves only
     * when a later record on the same partition is processed. Spring applies it only with
     * ack mode {@code MANUAL_IMMEDIATE} (set in {@code application.yml}) and ignores it
     * otherwise. A .dlq can still hold duplicates, for example when an acknowledgement is
     * lost, or the offset commit fails or the service stops after the publish and a rebalance
     * redelivers the record; deduplicate by the original topic, partition and offset.
     *
     * <p>If publishing to the .dlq topic fails (broker down, topic missing, no acknowledgement
     * within {@link #DLQ_SEND_TIMEOUT}), the recoverer throws. The error handler then does not
     * commit the record: it seeks back to it and runs the retry cycle again, logging the
     * failure each time. The record is never skipped, so nothing is lost; the partition stays
     * blocked until the .dlq topic accepts the record, and the other partitions of the same
     * consumer are delayed while this one retries. That is deliberate: a missing .dlq
     * topic is an operations fault that should be visible as consumer lag and error logs.
     */
    public static DefaultErrorHandler deadLetterErrorHandler(KafkaOperations<String, String> operations,
                                                      BackOff backOff) {
        DeadLetterPublishingRecoverer recoverer = new DeadLetterPublishingRecoverer(
                operations,
                (record, exception) -> new TopicPartition(record.topic() + DLQ_SUFFIX, -1));
        recoverer.setFailIfSendResultIsError(true);
        recoverer.setWaitForSendResultTimeout(DLQ_SEND_TIMEOUT);

        DefaultErrorHandler errorHandler = new DefaultErrorHandler(recoverer, backOff);
        errorHandler.setCommitRecovered(true);
        return errorHandler;
    }
}
