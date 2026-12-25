package com.ticketing.orders.integration;

import com.ticketing.orders.config.KafkaConfig;
import com.ticketing.orders.config.ProvisionedTopics;
import org.apache.kafka.clients.admin.AdminClient;
import org.apache.kafka.clients.admin.NewTopic;
import org.apache.kafka.clients.consumer.ConsumerConfig;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.apache.kafka.clients.consumer.KafkaConsumer;
import org.apache.kafka.clients.producer.ProducerConfig;
import org.apache.kafka.common.header.Header;
import org.apache.kafka.common.serialization.StringDeserializer;
import org.apache.kafka.common.serialization.StringSerializer;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.Test;
import org.springframework.kafka.core.DefaultKafkaConsumerFactory;
import org.springframework.kafka.core.DefaultKafkaProducerFactory;
import org.springframework.kafka.core.KafkaTemplate;
import org.springframework.kafka.listener.ConcurrentMessageListenerContainer;
import org.springframework.kafka.listener.ContainerProperties;
import org.springframework.util.backoff.FixedBackOff;
import org.testcontainers.containers.KafkaContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;
import org.testcontainers.utility.DockerImageName;

import java.nio.ByteBuffer;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.function.BooleanSupplier;

import static org.assertj.core.api.Assertions.assertThat;

/**
 * Dead-letter routing against a real broker laid out like the managed environment:
 * topic auto-creation OFF, source topics with 6 or 8 partitions and every {@code .dlq}
 * topic with 3 (read from {@code infra/helm/files/topics.yaml}).
 *
 * <p>Uses the production error handler ({@link KafkaConfig#deadLetterErrorHandler}) with a
 * short back-off and the same three retries after the first delivery; the full application
 * context is not needed. Committed offsets and the production retry timing are covered by
 * {@code DeadLetterOffsetIntegrationTest}.
 */
@Testcontainers
class DeadLetterRoutingIntegrationTest {

    private static final String POISON = "poison-";

    @Container
    static KafkaContainer kafka = new KafkaContainer(DockerImageName.parse("confluentinc/cp-kafka:7.6.1"))
            .withEnv("KAFKA_AUTO_CREATE_TOPICS_ENABLE", "false");

    private static DefaultKafkaProducerFactory<String, String> producerFactory;
    private static KafkaTemplate<String, String> template;
    private static final List<ConcurrentMessageListenerContainer<String, String>> containers = new ArrayList<>();

    @BeforeAll
    static void createProvisionedTopics() throws Exception {
        Map<String, Integer> layout = ProvisionedTopics.partitionsByTopic();
        List<NewTopic> topics = new ArrayList<>();
        for (String source : ProvisionedTopics.consumedTopics()) {
            topics.add(new NewTopic(source, layout.get(source), (short) 1));
            topics.add(new NewTopic(source + ".dlq", layout.get(source + ".dlq"), (short) 1));
        }
        try (AdminClient admin = AdminClient.create(Map.of("bootstrap.servers", kafka.getBootstrapServers()))) {
            admin.createTopics(topics).all().get();
        }
        // Short timeouts so a missing .dlq topic fails the publish in seconds, not minutes.
        producerFactory = new DefaultKafkaProducerFactory<>(Map.of(
                ProducerConfig.BOOTSTRAP_SERVERS_CONFIG, kafka.getBootstrapServers(),
                ProducerConfig.KEY_SERIALIZER_CLASS_CONFIG, StringSerializer.class,
                ProducerConfig.VALUE_SERIALIZER_CLASS_CONFIG, StringSerializer.class,
                ProducerConfig.ACKS_CONFIG, "all",
                ProducerConfig.MAX_BLOCK_MS_CONFIG, 2_000,
                ProducerConfig.REQUEST_TIMEOUT_MS_CONFIG, 2_000,
                ProducerConfig.DELIVERY_TIMEOUT_MS_CONFIG, 4_000));
        template = new KafkaTemplate<>(producerFactory);
    }

    @AfterAll
    static void stop() {
        containers.forEach(ConcurrentMessageListenerContainer::stop);
        // The factory owns the producer. Left open, it keeps contacting the stopped broker
        // while later test classes run.
        if (producerFactory != null) {
            producerFactory.destroy();
        }
    }

    @Test
    void failedRecordFromEveryConsumedTopic_reachesDlq_fromTheHighestSourcePartition() throws Exception {
        Map<String, Integer> layout = ProvisionedTopics.partitionsByTopic();
        for (String topic : ProvisionedTopics.consumedTopics()) {
            int sourcePartitions = layout.get(topic);
            int dlqPartitions = layout.get(topic + ".dlq");
            assertThat(sourcePartitions).as(topic).isGreaterThan(dlqPartitions);
            int highPartition = sourcePartitions - 1;

            List<String> processed = new CopyOnWriteArrayList<>();
            startListener(topic, processed, new AtomicInteger());

            String key = "key-" + UUID.randomUUID();
            String poison = POISON + UUID.randomUUID();
            String healthy = "healthy-" + UUID.randomUUID();
            long offset = template.send(topic, highPartition, key, poison).get().getRecordMetadata().offset();
            template.send(topic, highPartition, key, healthy).get();

            ConsumerRecord<String, String> dead = awaitRecord(topic + ".dlq", poison);
            assertThat(dead).as("poison from %s partition %d reaches %s.dlq", topic, highPartition, topic).isNotNull();
            assertThat(dead.key()).isEqualTo(key);
            assertThat(dead.value()).isEqualTo(poison);
            assertThat(header(dead, "kafka_dlt-original-topic")).isEqualTo(topic);
            assertThat(partitionHeader(dead)).isEqualTo(highPartition);
            assertThat(offsetHeader(dead)).isEqualTo(offset);
            assertThat(dead.headers().lastHeader("kafka_dlt-exception-fqcn")).isNotNull();

            // The consumer moved on to the next record on the same partition.
            await(() -> processed.contains(healthy), 15_000);
            assertThat(processed).contains(healthy);
        }
    }

    @Test
    void whenTheDlqTopicIsMissing_theRecordIsNotSkipped_andIsDeadLetteredOnceTheTopicExists() throws Exception {
        String topic = "test.no-dlq-yet." + UUID.randomUUID();
        try (AdminClient admin = AdminClient.create(Map.of("bootstrap.servers", kafka.getBootstrapServers()))) {
            admin.createTopics(List.of(new NewTopic(topic, 6, (short) 1))).all().get();
        }
        List<String> processed = new CopyOnWriteArrayList<>();
        AtomicInteger deliveries = new AtomicInteger();
        startListener(topic, processed, deliveries);

        String key = "key-" + UUID.randomUUID();
        String poison = POISON + UUID.randomUUID();
        String healthy = "healthy-" + UUID.randomUUID();
        template.send(topic, 5, key, poison).get();
        template.send(topic, 5, key, healthy).get();

        // Each failed publish restarts the retry cycle: the poison record keeps being redelivered
        // (more than the 1 + 3 attempts of a single cycle) and the next record is held back.
        await(() -> deliveries.get() > 4, 40_000);
        assertThat(deliveries.get()).as("poison record redelivered after a failed dead-letter publish")
                .isGreaterThan(4);
        assertThat(processed).as("record behind the blocked one is not consumed").doesNotContain(healthy);

        try (AdminClient admin = AdminClient.create(Map.of("bootstrap.servers", kafka.getBootstrapServers()))) {
            admin.createTopics(List.of(new NewTopic(topic + ".dlq", 3, (short) 1))).all().get();
        }
        ConsumerRecord<String, String> dead = awaitRecord(topic + ".dlq", poison);
        assertThat(dead).as("record dead-lettered once the topic exists").isNotNull();
        assertThat(dead.key()).isEqualTo(key);
        await(() -> processed.contains(healthy), 30_000);
        assertThat(processed).contains(healthy);
    }

    // ── helpers ───────────────────────────────────────────────────────────────

    private static void startListener(String topic, List<String> processed, AtomicInteger deliveries) {
        var consumerFactory = new DefaultKafkaConsumerFactory<String, String>(Map.of(
                ConsumerConfig.BOOTSTRAP_SERVERS_CONFIG, kafka.getBootstrapServers(),
                ConsumerConfig.GROUP_ID_CONFIG, "test-" + UUID.randomUUID(),
                ConsumerConfig.AUTO_OFFSET_RESET_CONFIG, "earliest",
                ConsumerConfig.ENABLE_AUTO_COMMIT_CONFIG, false,
                ConsumerConfig.KEY_DESERIALIZER_CLASS_CONFIG, StringDeserializer.class,
                ConsumerConfig.VALUE_DESERIALIZER_CLASS_CONFIG, StringDeserializer.class));
        var props = new ContainerProperties(topic);
        props.setMessageListener((org.springframework.kafka.listener.MessageListener<String, String>) record -> {
            deliveries.incrementAndGet();
            if (record.value().startsWith(POISON)) {
                throw new IllegalStateException("cannot process " + record.value());
            }
            processed.add(record.value());
        });
        var container = new ConcurrentMessageListenerContainer<>(consumerFactory, props);
        // Same retry count as production (3 retries), short fixed delay instead of 1s/2s/4s.
        container.setCommonErrorHandler(KafkaConfig.deadLetterErrorHandler(template, new FixedBackOff(50L, 3)));
        container.start();
        containers.add(container);
    }

    private static ConsumerRecord<String, String> awaitRecord(String dlqTopic, String value) {
        var props = Map.<String, Object>of(
                ConsumerConfig.BOOTSTRAP_SERVERS_CONFIG, kafka.getBootstrapServers(),
                ConsumerConfig.GROUP_ID_CONFIG, "probe-" + UUID.randomUUID(),
                ConsumerConfig.AUTO_OFFSET_RESET_CONFIG, "earliest",
                ConsumerConfig.KEY_DESERIALIZER_CLASS_CONFIG, StringDeserializer.class,
                ConsumerConfig.VALUE_DESERIALIZER_CLASS_CONFIG, StringDeserializer.class);
        try (var probe = new KafkaConsumer<String, String>(props)) {
            probe.subscribe(List.of(dlqTopic));
            long deadline = System.currentTimeMillis() + 45_000;
            while (System.currentTimeMillis() < deadline) {
                for (var r : probe.poll(Duration.ofMillis(500))) {
                    if (value.equals(r.value())) {
                        return r;
                    }
                }
            }
        }
        return null;
    }

    private static String header(ConsumerRecord<?, ?> record, String name) {
        Header h = record.headers().lastHeader(name);
        return h == null ? null : new String(h.value(), StandardCharsets.UTF_8);
    }

    private static int partitionHeader(ConsumerRecord<?, ?> record) {
        return ByteBuffer.wrap(record.headers().lastHeader("kafka_dlt-original-partition").value()).getInt();
    }

    private static long offsetHeader(ConsumerRecord<?, ?> record) {
        return ByteBuffer.wrap(record.headers().lastHeader("kafka_dlt-original-offset").value()).getLong();
    }

    private static void await(BooleanSupplier condition, long timeoutMs) throws InterruptedException {
        long deadline = System.currentTimeMillis() + timeoutMs;
        while (!condition.getAsBoolean() && System.currentTimeMillis() < deadline) {
            Thread.sleep(100);
        }
    }
}
