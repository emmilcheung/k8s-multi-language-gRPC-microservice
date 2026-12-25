package com.ticketing.orders.integration;

import com.ticketing.orders.grpc.TicketServiceClient;
import com.ticketing.orders.entity.OutboxMessage;
import com.ticketing.orders.outbox.OutboxMessagePublisher;
import com.ticketing.orders.repository.OutboxRepository;
import com.ticketing.orders.repository.OrderTicketRepository;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;
import org.testcontainers.utility.DockerImageName;

import java.math.BigDecimal;
import java.util.UUID;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.clearInvocations;
import static org.mockito.Mockito.timeout;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

/**
 * A pass over unverified ticket copies reads them from ticket-service one by one, so it can
 * take very long. The other scheduled jobs, the outbox relay above all, must not wait for it.
 */
@SpringBootTest(properties = {
        "spring.kafka.listener.auto-startup=false",
        "outbox.relay.poll-interval-ms=100",
        "order.ticket-replica.reconcile-interval-ms=100"})
@DirtiesContext // stops this context from polling its containers once they are gone
@Testcontainers
class TicketReplicaSchedulingIntegrationTest {

    @Container
    static PostgreSQLContainer<?> postgres = new PostgreSQLContainer<>(
            DockerImageName.parse("postgres:16-alpine"));

    @DynamicPropertySource
    static void overrideProperties(DynamicPropertyRegistry registry) {
        registry.add("spring.datasource.url", postgres::getJdbcUrl);
        registry.add("spring.datasource.username", postgres::getUsername);
        registry.add("spring.datasource.password", postgres::getPassword);
        registry.add("spring.kafka.bootstrap-servers", () -> "localhost:1");
    }

    @MockitoBean
    TicketServiceClient ticketServiceClient;

    @MockitoBean
    OutboxMessagePublisher publisher;

    @Autowired
    OrderTicketRepository ticketRepository;

    @Autowired
    OutboxRepository outboxRepository;

    @Test
    void outboxRelayKeepsRunning_andNoSecondPassStarts_whileALookupHangs() throws Exception {
        CountDownLatch lookupStarted = new CountDownLatch(1);
        CountDownLatch release = new CountDownLatch(1);
        when(ticketServiceClient.getTicket(any())).thenAnswer(call -> {
            lookupStarted.countDown();
            release.await();
            throw new IllegalStateException("released");
        });
        try {
            ticketRepository.insertIfAbsent(UUID.randomUUID(), "unverified", new BigDecimal("10.00"));
            assertThat(lookupStarted.await(10, TimeUnit.SECONDS)).isTrue();

            clearInvocations(publisher);
            outboxRepository.save(new OutboxMessage("orders.order.created", "{}", "key"));

            // The publisher is a mock, so the row stays unpublished and every poll offers it again.
            verify(publisher, timeout(10_000).atLeast(5)).publishOne(any());
            verify(ticketServiceClient).getTicket(any());
        } finally {
            release.countDown();
        }
    }
}
