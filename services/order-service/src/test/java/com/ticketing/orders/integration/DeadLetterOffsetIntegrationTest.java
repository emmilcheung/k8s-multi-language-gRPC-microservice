package com.ticketing.orders.integration;

import com.ticketing.orders.config.ProvisionedTopics;
import com.ticketing.orders.repository.OrderTicketRepository;
import com.ticketing.orders.service.OrderService;
import org.apache.kafka.clients.admin.AdminClient;
import org.apache.kafka.clients.admin.AlterConfigOp;
import org.apache.kafka.clients.admin.ConfigEntry;
import org.apache.kafka.clients.admin.ConsumerGroupDescription;
import org.apache.kafka.clients.admin.NewTopic;
import org.apache.kafka.clients.consumer.ConsumerInterceptor;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.apache.kafka.clients.consumer.ConsumerRecords;
import org.apache.kafka.clients.consumer.KafkaConsumer;
import org.apache.kafka.clients.consumer.OffsetAndMetadata;
import org.apache.kafka.common.GroupState;
import org.apache.kafka.common.TopicPartition;
import org.apache.kafka.common.config.ConfigResource;
import org.apache.kafka.common.serialization.StringDeserializer;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.kafka.config.KafkaListenerEndpointRegistry;
import org.springframework.kafka.core.KafkaTemplate;
import org.springframework.kafka.listener.CommonErrorHandler;
import org.springframework.kafka.listener.MessageListenerContainer;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.util.ReflectionTestUtils;
import org.springframework.util.backoff.BackOff;
import org.springframework.util.backoff.BackOffExecution;
import org.testcontainers.containers.KafkaContainer;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;
import org.testcontainers.utility.DockerImageName;

import java.time.Duration;
import java.util.ArrayList;
import java.util.Collection;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.CopyOnWriteArrayList;

import static org.assertj.core.api.Assertions.assertThat;
import static org.awaitility.Awaitility.await;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.doAnswer;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;

/**
 * Committed offsets of the {@code order-service} group around dead-lettering, using the
 * application's own listeners, error handler, retry timing and {@code application.yml}
 * (no test profile), against a real broker with topic auto-creation off.
 *
 * <p>All listeners take one record at a time, so there is no batch listener to cover; the
 * closest case, a poison record fetched in the same poll as valid ones, is tested.
 *
 * <p>The retry schedule is read from the application's error handler. Measured delays are
 * only held to a lower bound, because a pause in the JVM or a slow machine lengthens them.
 * Every other time limit is a generous guard that fails the test when it is reached.
 *
 * <p>A dead-letter publish is made to fail by lowering {@code max.message.bytes} on the
 * {@code .dlq} topic, so the broker itself rejects the record.
 */
@SpringBootTest
@DirtiesContext
@Testcontainers
class DeadLetterOffsetIntegrationTest {

    /** Far longer than any step needs; reaching it means something is broken. */
    private static final Duration GUARD = Duration.ofSeconds(120);

    private static final String GROUP = "order-service";
    private static final String EXPIRATION = "expiration.order.expiration_complete";
    private static final String CAPTURED = "payments.payment.captured";
    private static final String INITIATED = "payments.payment.initiated";
    private static final String FAILED = "payments.payment.failed";
    private static final String TICKET_CREATED = "tickets.ticket.created";

    @Container
    static PostgreSQLContainer<?> postgres = new PostgreSQLContainer<>(
            DockerImageName.parse("postgres:16-alpine"));

    @Container
    static KafkaContainer kafka = new KafkaContainer(DockerImageName.parse("confluentinc/cp-kafka:7.6.1"))
            .withEnv("KAFKA_AUTO_CREATE_TOPICS_ENABLE", "false");

    private static AdminClient admin;

    @DynamicPropertySource
    static void overrideProperties(DynamicPropertyRegistry registry) {
        registry.add("spring.datasource.url", postgres::getJdbcUrl);
        registry.add("spring.datasource.username", postgres::getUsername);
        registry.add("spring.datasource.password", postgres::getPassword);
        registry.add("spring.kafka.bootstrap-servers", kafka::getBootstrapServers);
        registry.add("spring.kafka.consumer.properties.interceptor.classes", PollRecorder.class::getName);
    }

    @BeforeAll
    static void createProvisionedTopics() throws Exception {
        admin = AdminClient.create(Map.of("bootstrap.servers", kafka.getBootstrapServers()));
        Map<String, Integer> layout = ProvisionedTopics.partitionsByTopic();
        List<NewTopic> topics = new ArrayList<>();
        for (String source : ProvisionedTopics.consumedTopics()) {
            topics.add(new NewTopic(source, layout.get(source), (short) 1));
            topics.add(new NewTopic(source + ".dlq", layout.get(source + ".dlq"), (short) 1));
        }
        admin.createTopics(topics).all().get();
    }

    @AfterAll
    static void closeAdmin() {
        admin.close();
    }

    /** The listeners stay real; the service behind the order events is a mock that succeeds by default. */
    @MockitoBean
    OrderService orderService;

    @Autowired
    OrderTicketRepository orderTicketRepository;

    @Autowired
    JdbcTemplate jdbc;

    @Autowired
    KafkaTemplate<String, String> kafkaTemplate;

    @Autowired
    KafkaListenerEndpointRegistry registry;

    @Autowired
    CommonErrorHandler errorHandler;

    @BeforeEach
    void awaitStableGroup() throws Exception {
        startListeners();
    }

    /** A test that fails part-way must not leave a .dlq rejecting records for the next one. */
    @AfterEach
    void acceptRecordsOnEveryDlq() throws Exception {
        for (String topic : ProvisionedTopics.consumedTopics()) {
            rejectRecordsOn(topic + ".dlq", false);
        }
    }

    @Test
    void deadLetteredLastRecord_isCommitted_andNotDeadLetteredAgainAfterRestart() throws Exception {
        var topics = ProvisionedTopics.consumedTopics();
        int partition = 0;

        // The expiration poison is valid JSON that the service rejects, so each delivery can be timed.
        UUID rejected = UUID.randomUUID();
        List<Long> deliveries = new CopyOnWriteArrayList<>();
        doAnswer(invocation -> {
            deliveries.add(System.nanoTime());
            throw new IllegalStateException("rejected");
        }).when(orderService).expireOrder(rejected);

        Map<String, String> poisons = new LinkedHashMap<>();
        for (String topic : topics) {
            for (int i = 0; i < 3; i++) {
                send(topic, partition, validEvent(topic, UUID.randomUUID()));
            }
            String poison = topic.equals(EXPIRATION) ? orderEvent(rejected) : "{not-json " + UUID.randomUUID();
            assertThat(send(topic, partition, poison)).isEqualTo(3L);
            poisons.put(topic, poison);
        }

        for (String topic : topics) {
            awaitDlqCopy(topic, poisons.get(topic));
            assertCommitted(topic, partition, 4);
        }

        // Production schedule: the first delivery, then three retries after 1, 2 and 4 seconds.
        assertThat(retrySchedule()).containsExactly(1_000L, 2_000L, 4_000L, BackOffExecution.STOP);
        assertThat(deliveries).hasSize(4);
        assertThat(seconds(deliveries, 1)).isGreaterThanOrEqualTo(0.9);
        assertThat(seconds(deliveries, 2)).isGreaterThanOrEqualTo(1.9);
        assertThat(seconds(deliveries, 3)).isGreaterThanOrEqualTo(3.9);

        stopListeners();
        for (String topic : topics) {
            assertThat(committed(topic, partition)).as("committed %s after stop", topic).isEqualTo(4L);
        }
        startListeners();

        // A record behind the poison one: once it is committed, the consumer has read past the poison.
        for (String topic : topics) {
            send(topic, partition, validEvent(topic, UUID.randomUUID()));
        }
        for (String topic : topics) {
            assertCommitted(topic, partition, 5);
            assertThat(copiesInDlq(topic, poisons.get(topic))).as("copies in %s.dlq", topic).isEqualTo(1);
        }
        assertThat(deliveries).as("poison record not redelivered").hasSize(4);
    }

    @Test
    void poisonFetchedBetweenValidRecords_isDeadLetteredOnce_andEveryOffsetIsCommitted() throws Exception {
        var topics = ProvisionedTopics.consumedTopics();
        int partition = 1;
        stopListeners();

        Map<String, List<UUID>> valid = new LinkedHashMap<>();
        Map<String, String> poisons = new LinkedHashMap<>();
        for (String topic : topics) {
            UUID before = UUID.randomUUID();
            UUID after = UUID.randomUUID();
            String poison = "{not-json " + UUID.randomUUID();
            send(topic, partition, validEvent(topic, before));
            send(topic, partition, poison);
            send(topic, partition, validEvent(topic, after));
            valid.put(topic, List.of(before, after));
            poisons.put(topic, poison);
        }
        PollRecorder.POLLS.clear();
        startListeners();

        for (String topic : topics) {
            awaitDlqCopy(topic, poisons.get(topic));
            assertCommitted(topic, partition, 3);
            assertThat(PollRecorder.firstPollWith(topic, partition, 1))
                    .as("offsets of %s in the poll that fetched the poison record", topic)
                    .contains(0L, 1L, 2L);
            assertThat(copiesInDlq(topic, poisons.get(topic))).as("copies in %s.dlq", topic).isEqualTo(1);
        }
        for (UUID id : valid.get(CAPTURED)) {
            verify(orderService, times(1)).markComplete(id, null, null);
        }
        for (UUID id : valid.get(INITIATED)) {
            verify(orderService, times(1)).markAwaitingPayment(id);
        }
        for (UUID id : valid.get(FAILED)) {
            verify(orderService, times(1)).markPaymentFailed(id);
        }
        for (UUID id : valid.get(EXPIRATION)) {
            verify(orderService, times(1)).expireOrder(id);
        }
        assertThat(orderTicketRepository.findAllById(valid.get(TICKET_CREATED))).hasSize(2);
    }

    @Test
    void failedDlqPublish_leavesTheOffsetUncommitted_acrossARestart() throws Exception {
        String topic = FAILED;
        int partition = 2;
        UUID rejected = UUID.randomUUID();
        UUID follower = UUID.randomUUID();
        List<Long> deliveries = new CopyOnWriteArrayList<>();
        doAnswer(invocation -> {
            deliveries.add(System.nanoTime());
            throw new IllegalStateException("rejected");
        }).when(orderService).markPaymentFailed(rejected);

        rejectRecordsOn(topic + ".dlq", true);
        String poison = orderEvent(rejected);
        send(topic, partition, orderEvent(UUID.randomUUID()));
        send(topic, partition, poison);
        send(topic, partition, orderEvent(follower));

        // A fifth delivery means the first cycle ended with a failed publish and a new one began.
        await("a second retry cycle").atMost(GUARD).until(() -> deliveries.size() >= 5);
        assertCommitted(topic, partition, 1);

        stopListeners();
        assertThat(committed(topic, partition)).isEqualTo(1L);
        int beforeRestart = deliveries.size();
        startListeners();
        await("redelivery after restart").atMost(GUARD).until(() -> deliveries.size() > beforeRestart);
        assertThat(committed(topic, partition)).isEqualTo(1L);
        assertThat(copiesInDlq(topic, poison)).isZero();
        verify(orderService, times(0)).markPaymentFailed(follower);

        rejectRecordsOn(topic + ".dlq", false);
        assertCommitted(topic, partition, 3);
        assertThat(copiesInDlq(topic, poison)).isEqualTo(1);
        verify(orderService, times(1)).markPaymentFailed(follower);
    }

    @Test
    void ticketWriteFailingAtDatabaseCommit_isNotCommittedBeforeItIsDeadLettered() throws Exception {
        String topic = TICKET_CREATED;
        int partition = 2;
        rejectRecordsOn(topic + ".dlq", true);
        send(topic, partition, validEvent(topic, UUID.randomUUID()));
        // A deferred constraint: the insert succeeds and the transaction fails when it commits.
        jdbc.execute("""
                CREATE OR REPLACE FUNCTION reject_at_commit() RETURNS trigger AS $$
                BEGIN
                    IF NEW.price = 99.99 THEN RAISE EXCEPTION 'rejected at commit'; END IF;
                    RETURN NULL;
                END $$ LANGUAGE plpgsql""");
        jdbc.execute("""
                CREATE CONSTRAINT TRIGGER reject_at_commit AFTER INSERT ON order_tickets
                DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_at_commit()""");
        String poison = ticketEvent(UUID.randomUUID(), "99.99");
        send(topic, partition, poison);

        assertCommitted(topic, partition, 1);
        long observeUntil = System.currentTimeMillis() + 3_000;
        while (System.currentTimeMillis() < observeUntil) {
            assertThat(committed(topic, partition)).as("offset of an unsaved ticket").isEqualTo(1L);
            Thread.sleep(100);
        }

        rejectRecordsOn(topic + ".dlq", false);
        assertCommitted(topic, partition, 2);
        assertThat(copiesInDlq(topic, poison)).isEqualTo(1);
    }

    // ── helpers ───────────────────────────────────────────────────────────────

    private static String validEvent(String topic, UUID id) {
        if (topic.equals("payments.refund.completed")) {
            return """
                    {"type":"payments.refund.completed","source":"payment-service","time":"2026-01-02T00:00:00Z",
                     "data":{"orderId":"%s","userId":"%s","paymentId":"%s","refundId":"%s","amount":2345}}
                    """.formatted(id, UUID.randomUUID(), UUID.randomUUID(), UUID.randomUUID());
        }
        return topic.startsWith("tickets.") ? ticketEvent(id, "10.00") : orderEvent(id);
    }

    private static String orderEvent(UUID orderId) {
        return "{\"data\":{\"orderId\":\"%s\"}}".formatted(orderId);
    }

    private static String ticketEvent(UUID id, String price) {
        return "{\"data\":{\"id\":\"%s\",\"title\":\"t\",\"price\":\"%s\",\"version\":1}}".formatted(id, price);
    }

    private long send(String topic, int partition, String value) throws Exception {
        return kafkaTemplate.send(topic, partition, "key", value).get().getRecordMetadata().offset();
    }

    private void stopListeners() {
        registry.getListenerContainers().forEach(MessageListenerContainer::stop);
    }

    private void startListeners() throws Exception {
        Collection<MessageListenerContainer> containers = registry.getListenerContainers();
        containers.stream().filter(c -> !c.isRunning()).forEach(MessageListenerContainer::start);
        await("a stable consumer group with every listener").atMost(GUARD).untilAsserted(() -> {
            ConsumerGroupDescription group = describeGroup();
            assertThat(group.groupState()).isEqualTo(GroupState.STABLE);
            assertThat(group.members()).hasSameSizeAs(containers);
        });
    }

    private static ConsumerGroupDescription describeGroup() {
        try {
            return admin.describeConsumerGroups(List.of(GROUP)).all().get().get(GROUP);
        } catch (Exception e) {
            throw new IllegalStateException(e);
        }
    }

    /** The group's committed offset for one partition, or -1 if it never committed one. */
    private static long committed(String topic, int partition) {
        try {
            OffsetAndMetadata offset = admin.listConsumerGroupOffsets(GROUP)
                    .partitionsToOffsetAndMetadata().get()
                    .get(new TopicPartition(topic, partition));
            return offset == null ? -1 : offset.offset();
        } catch (Exception e) {
            throw new IllegalStateException(e);
        }
    }

    private static void assertCommitted(String topic, int partition, long expected) {
        await("committed offset").atMost(GUARD).untilAsserted(() -> assertThat(committed(topic, partition))
                .as("committed offset of %s-%d", topic, partition)
                .isEqualTo(expected));
    }

    private static void awaitDlqCopy(String sourceTopic, String value) {
        await("record in " + sourceTopic + ".dlq").atMost(GUARD).untilAsserted(() ->
                assertThat(copiesInDlq(sourceTopic, value)).as("copies in %s.dlq", sourceTopic).isEqualTo(1));
    }

    /** The waits the application's error handler takes between deliveries, ending in STOP. */
    private List<Long> retrySchedule() {
        Object tracker = ReflectionTestUtils.getField(errorHandler, "failureTracker");
        BackOffExecution execution = ((BackOff) ReflectionTestUtils.getField(tracker, "backOff")).start();
        List<Long> waits = new ArrayList<>();
        do {
            waits.add(execution.nextBackOff());
        } while (waits.getLast() != BackOffExecution.STOP && waits.size() < 10);
        return waits;
    }

    /** Reads the whole .dlq topic and counts the records carrying exactly this value. */
    private static long copiesInDlq(String sourceTopic, String value) {
        try (var consumer = new KafkaConsumer<>(
                Map.<String, Object>of("bootstrap.servers", kafka.getBootstrapServers()),
                new StringDeserializer(), new StringDeserializer())) {
            List<TopicPartition> partitions = consumer.partitionsFor(sourceTopic + ".dlq").stream()
                    .map(p -> new TopicPartition(p.topic(), p.partition()))
                    .toList();
            consumer.assign(partitions);
            consumer.seekToBeginning(partitions);
            Map<TopicPartition, Long> ends = consumer.endOffsets(partitions);
            long copies = 0;
            long deadline = System.nanoTime() + GUARD.toNanos();
            while (partitions.stream().anyMatch(p -> consumer.position(p) < ends.get(p))) {
                assertThat(System.nanoTime()).as("reading %s.dlq to its end", sourceTopic).isLessThan(deadline);
                for (ConsumerRecord<String, String> record : consumer.poll(Duration.ofMillis(200))) {
                    if (value.equals(record.value())) {
                        copies++;
                    }
                }
            }
            return copies;
        }
    }

    private static void rejectRecordsOn(String topic, boolean reject) throws Exception {
        var entry = new ConfigEntry("max.message.bytes", "1");
        var op = new AlterConfigOp(entry, reject ? AlterConfigOp.OpType.SET : AlterConfigOp.OpType.DELETE);
        admin.incrementalAlterConfigs(Map.of(
                new ConfigResource(ConfigResource.Type.TOPIC, topic), List.of(op))).all().get();
    }

    private static double seconds(List<Long> nanos, int retry) {
        return (nanos.get(retry) - nanos.get(retry - 1)) / 1e9;
    }

    /** Records which offsets each of the application's consumers fetched in one poll. */
    public static class PollRecorder implements ConsumerInterceptor<String, String> {

        static final List<Map<TopicPartition, List<Long>>> POLLS = new CopyOnWriteArrayList<>();

        static List<Long> firstPollWith(String topic, int partition, long offset) {
            TopicPartition key = new TopicPartition(topic, partition);
            return POLLS.stream()
                    .map(poll -> poll.getOrDefault(key, List.of()))
                    .filter(offsets -> offsets.contains(offset))
                    .findFirst()
                    .orElse(List.of());
        }

        @Override
        public ConsumerRecords<String, String> onConsume(ConsumerRecords<String, String> records) {
            Map<TopicPartition, List<Long>> poll = new LinkedHashMap<>();
            records.forEach(record -> poll
                    .computeIfAbsent(new TopicPartition(record.topic(), record.partition()), p -> new ArrayList<>())
                    .add(record.offset()));
            POLLS.add(poll);
            return records;
        }

        @Override
        public void onCommit(Map<TopicPartition, OffsetAndMetadata> offsets) {
        }

        @Override
        public void close() {
        }

        @Override
        public void configure(Map<String, ?> configs) {
        }
    }
}
