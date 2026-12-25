package com.ticketing.orders.integration;

import com.ticketing.orders.entity.OutboxMessage;
import com.ticketing.orders.repository.OutboxRepository;
import com.ticketing.orders.service.OrderService;
import org.apache.kafka.clients.admin.AdminClient;
import org.apache.kafka.clients.admin.NewTopic;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.extension.ExtendWith;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.test.system.CapturedOutput;
import org.springframework.boot.test.system.OutputCaptureExtension;
import org.springframework.kafka.core.KafkaTemplate;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.testcontainers.containers.KafkaContainer;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;
import org.testcontainers.utility.DockerImageName;

import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.function.BooleanSupplier;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.doThrow;

/**
 * A publish that fails must be visible to operators without the record's key or payload
 * reaching the logs, which can hold customer data. Spring Kafka logs at DEBUG here, so the
 * check also covers an operator turning that on.
 */
@SpringBootTest(properties = {
        "logging.level.org.springframework.kafka=DEBUG",
        "outbox.relay.poll-interval-ms=500"
})
@ExtendWith(OutputCaptureExtension.class)
@DirtiesContext
@Testcontainers
class FailedPublishLoggingIntegrationTest {

    private static final String SOURCE = "payments.payment.failed";
    private static final String OUTBOX_TOPIC = "orders.order.created";
    private static final String KEY = "secret-key-5b1f";
    private static final String PAYLOAD = "secret-payload-9c2e";

    @Container
    static PostgreSQLContainer<?> postgres = new PostgreSQLContainer<>(
            DockerImageName.parse("postgres:16-alpine"));

    @Container
    static KafkaContainer kafka = new KafkaContainer(DockerImageName.parse("confluentinc/cp-kafka:7.6.1"))
            .withEnv("KAFKA_AUTO_CREATE_TOPICS_ENABLE", "false");

    @DynamicPropertySource
    static void overrideProperties(DynamicPropertyRegistry registry) throws Exception {
        registry.add("spring.datasource.url", postgres::getJdbcUrl);
        registry.add("spring.datasource.username", postgres::getUsername);
        registry.add("spring.datasource.password", postgres::getPassword);
        registry.add("spring.kafka.bootstrap-servers", kafka::getBootstrapServers);
        // Both destinations reject every record.
        try (var admin = AdminClient.create(Map.of("bootstrap.servers", kafka.getBootstrapServers()))) {
            admin.createTopics(List.of(
                    new NewTopic(SOURCE, 1, (short) 1),
                    new NewTopic(SOURCE + ".dlq", 1, (short) 1).configs(Map.of("max.message.bytes", "1")),
                    new NewTopic(OUTBOX_TOPIC, 1, (short) 1).configs(Map.of("max.message.bytes", "1"))
            )).all().get();
        }
    }

    @MockitoBean
    OrderService orderService;

    @Autowired
    KafkaTemplate<String, String> kafkaTemplate;

    @Autowired
    OutboxRepository outboxRepository;

    @Test
    void failedDlqPublish_logsWhereAndWhy_withoutKeyOrPayload(CapturedOutput output) throws Exception {
        doThrow(new IllegalStateException("rejected")).when(orderService).markPaymentFailed(any());
        String value = "{\"data\":{\"orderId\":\"%s\",\"note\":\"%s\"}}".formatted(UUID.randomUUID(), PAYLOAD);

        kafkaTemplate.send(SOURCE, 0, KEY, value).get();

        String recovererLine = "Dead-letter publication to " + SOURCE + ".dlq failed for: " + SOURCE + "-0@0";
        await(() -> output.getAll().contains(recovererLine), 60_000);
        assertThat(output.getAll())
                .contains(recovererLine)
                .contains("RecordTooLargeException")
                .contains("Exception thrown when sending a message to topic " + SOURCE + ".dlq")
                .doesNotContain(KEY)
                .doesNotContain(PAYLOAD);
    }

    @Test
    void failedOutboxPublish_logsWhereAndWhy_withoutKeyOrPayload(CapturedOutput output) throws Exception {
        outboxRepository.save(new OutboxMessage(OUTBOX_TOPIC, "{\"note\":\"%s\"}".formatted(PAYLOAD), KEY));

        await(() -> output.getAll().contains("Failed to publish outbox message"), 60_000);
        assertThat(output.getAll())
                .contains("Failed to publish outbox message")
                .contains("topic=" + OUTBOX_TOPIC)
                .contains("RecordTooLargeException")
                .doesNotContain(KEY)
                .doesNotContain(PAYLOAD);
    }

    private static void await(BooleanSupplier condition, long timeoutMs) throws InterruptedException {
        long deadline = System.nanoTime() + timeoutMs * 1_000_000;
        while (!condition.getAsBoolean() && System.nanoTime() < deadline) {
            Thread.sleep(100);
        }
    }
}
