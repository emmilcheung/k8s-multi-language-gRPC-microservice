package com.ticketing.orders.integration;

import com.ticketing.orders.grpc.AutoAssignAndReserveRequest;
import com.ticketing.orders.grpc.GetSeatingPlanRequest;
import com.ticketing.orders.grpc.GetSeatingPlanResponse;
import com.ticketing.orders.grpc.GetTicketResponse;
import com.ticketing.orders.grpc.TicketServiceClient;
import com.ticketing.orders.grpc.VenueServiceGrpc;
import com.ticketing.orders.repository.OrderRepository;
import io.grpc.Status;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.test.web.server.LocalServerPort;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.testcontainers.containers.GenericContainer;
import org.testcontainers.containers.KafkaContainer;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;
import org.testcontainers.utility.DockerImageName;
import tools.jackson.databind.JsonNode;
import tools.jackson.databind.ObjectMapper;

import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.TimeUnit;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyLong;
import static org.mockito.Mockito.when;

/**
 * venue-service answering ABORTED (seats remain, try again) must reach the buyer as that over
 * REST and GraphQL. Only the gRPC stub is faked, so the real client, with its circuit
 * breaker and fallbacks, is in the path.
 */
@SpringBootTest(webEnvironment = SpringBootTest.WebEnvironment.RANDOM_PORT)
@ActiveProfiles("test")
@Testcontainers
class SeatContentionIntegrationTest {

    private static final String MESSAGE = "Other buyers are taking these seats right now. Please try again.";

    private static final String MUTATION = "mutation($input: CreateSeatedOrderInput!) "
            + "{ createSeatedOrder(input: $input) { id } }";

    @Container
    static PostgreSQLContainer<?> postgres = new PostgreSQLContainer<>(
            DockerImageName.parse("postgres:16-alpine"))
            .withDatabaseName("order_test")
            .withUsername("test")
            .withPassword("test");

    @Container
    static KafkaContainer kafka = new KafkaContainer(
            DockerImageName.parse("confluentinc/cp-kafka:7.6.1"));

    @Container
    static GenericContainer<?> redis = new GenericContainer<>(
            DockerImageName.parse("redis:7-alpine")).withExposedPorts(6379);

    @DynamicPropertySource
    static void overrideProperties(DynamicPropertyRegistry registry) {
        registry.add("spring.datasource.url", postgres::getJdbcUrl);
        registry.add("spring.datasource.username", postgres::getUsername);
        registry.add("spring.datasource.password", postgres::getPassword);
        registry.add("spring.datasource.driver-class-name", () -> "org.postgresql.Driver");
        registry.add("spring.kafka.bootstrap-servers", kafka::getBootstrapServers);
        registry.add("redis.url", () -> "redis://" + redis.getHost() + ":" + redis.getMappedPort(6379));
    }

    @MockitoBean(name = "venueServiceStub")
    VenueServiceGrpc.VenueServiceBlockingStub venueStub;

    @MockitoBean
    TicketServiceClient ticketServiceClient;

    @Autowired
    OrderRepository orderRepository;

    @LocalServerPort
    int port;

    private final ObjectMapper mapper = new ObjectMapper();
    private final HttpClient http = HttpClient.newHttpClient();

    private JsonNode post(String path, Object body, int expectedStatus) throws Exception {
        var request = HttpRequest.newBuilder(URI.create("http://localhost:" + port + path))
                .header("Content-Type", "application/json")
                .header("X-User-Id", UUID.randomUUID().toString())
                .POST(HttpRequest.BodyPublishers.ofString(mapper.writeValueAsString(body)))
                .build();
        var response = http.send(request, HttpResponse.BodyHandlers.ofString());
        assertThat(response.statusCode()).as(response.body()).isEqualTo(expectedStatus);
        return mapper.readTree(response.body());
    }

    @Test
    void contendedSeatsAskTheBuyerToTryAgainAndLeaveNoOrder() throws Exception {
        UUID ticketId = UUID.randomUUID();
        String planId = UUID.randomUUID().toString();
        when(ticketServiceClient.getTicket(ticketId)).thenReturn(GetTicketResponse.newBuilder()
                .setTicketId(ticketId.toString()).setSeatingPlanId(planId)
                .setTitle("Concert").setPrice("10.00").setVersion(1).build());
        when(venueStub.withDeadlineAfter(anyLong(), any(TimeUnit.class))).thenReturn(venueStub);
        when(venueStub.getSeatingPlan(any(GetSeatingPlanRequest.class)))
                .thenReturn(GetSeatingPlanResponse.newBuilder().setAssignmentMode("auto").setStatus("active")
                        .setTicketId(ticketId.toString()).setPlanId(planId).build());
        when(venueStub.autoAssignAndReserve(any(AutoAssignAndReserveRequest.class)))
                .thenThrow(Status.ABORTED.asRuntimeException());
        var order = Map.of("ticketId", ticketId.toString(), "planId", planId,
                "sectionId", UUID.randomUUID().toString(), "quantity", 2);

        // More calls than the breaker's window: contention must not open it.
        for (int i = 0; i < 12; i++) {
            JsonNode error = post("/api/orders/seated", order, 409).path("error");
            assertThat(error.path("code").asString()).isEqualTo("SEATS_CONTENDED");
            assertThat(error.path("message").asString()).isEqualTo(MESSAGE);
        }

        JsonNode errors = post("/graphql", Map.of("query", MUTATION, "variables", Map.of("input", order)), 200)
                .path("errors");
        assertThat(errors.size()).as("errors in %s", errors).isEqualTo(1);
        assertThat(errors.path(0).path("message").asString()).isEqualTo(MESSAGE);
        assertThat(errors.path(0).path("extensions").path("code").asString()).isEqualTo("SEATS_CONTENDED");
        assertThat(orderRepository.count()).isZero();
    }

    @Test
    void buyerLimitSurvivesCircuitBreakerAndGraphQl() throws Exception {
        UUID ticketId = UUID.randomUUID();
        String planId = UUID.randomUUID().toString();
        when(ticketServiceClient.getTicket(ticketId)).thenReturn(GetTicketResponse.newBuilder()
                .setTicketId(ticketId.toString()).setSeatingPlanId(planId)
                .setTitle("Concert").setPrice("10.00").setVersion(1).build());
        when(venueStub.withDeadlineAfter(anyLong(), any(TimeUnit.class))).thenReturn(venueStub);
        when(venueStub.getSeatingPlan(any(GetSeatingPlanRequest.class)))
                .thenReturn(GetSeatingPlanResponse.newBuilder().setAssignmentMode("auto").setStatus("active")
                        .setTicketId(ticketId.toString()).setPlanId(planId).build());
        when(venueStub.autoAssignAndReserve(any(AutoAssignAndReserveRequest.class)))
                .thenThrow(Status.FAILED_PRECONDITION.withDescription("per-buyer seat limit reached").asRuntimeException());
        var order = Map.of("ticketId", ticketId.toString(), "planId", planId,
                "sectionId", UUID.randomUUID().toString(), "quantity", 2);

        JsonNode errors = post("/graphql", Map.of("query", MUTATION, "variables", Map.of("input", order)), 200)
                .path("errors");
        assertThat(errors.size()).as("errors in %s", errors).isEqualTo(1);
        assertThat(errors.path(0).path("message").asString()).isEqualTo("Purchase limit exceeded for this ticket");
        assertThat(errors.path(0).path("extensions").path("code").asString()).isEqualTo("PURCHASE_LIMIT");
        assertThat(orderRepository.count()).isZero();
    }
}
