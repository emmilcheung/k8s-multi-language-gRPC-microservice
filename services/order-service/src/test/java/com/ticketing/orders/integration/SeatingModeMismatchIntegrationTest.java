package com.ticketing.orders.integration;

import com.google.protobuf.InvalidProtocolBufferException;
import com.ticketing.orders.grpc.AutoAssignAndReserveResponse;
import com.ticketing.orders.grpc.GetSeatingPlanResponse;
import com.ticketing.orders.grpc.GetTicketResponse;
import com.ticketing.orders.grpc.TicketServiceClient;
import com.ticketing.orders.grpc.VenueServiceClient;
import com.ticketing.orders.repository.OrderRepository;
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

import java.io.IOException;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.time.Instant;
import java.util.HexFormat;
import java.util.List;
import java.util.Map;
import java.util.UUID;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyInt;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.Mockito.when;

/**
 * An order whose shape does not match the seating plan's assignment mode is a
 * client error over both REST and GraphQL.
 */
@SpringBootTest(webEnvironment = SpringBootTest.WebEnvironment.RANDOM_PORT)
@ActiveProfiles("test")
@Testcontainers
class SeatingModeMismatchIntegrationTest {

    /**
     * GetSeatingPlanResponse{plan-1, ticket-1, active, auto, section} as
     * venue-service sends it; its seating_plan_wire_test.go pins the same bytes.
     */
    private static final String SEATING_PLAN_WIRE =
            "0a06706c616e2d3112087469636b65742d311a06616374697665"
                    + "22046175746f2a0773656374696f6e";

    private static final String AUTO_PLAN_MESSAGE =
            "This seating plan uses automatic assignment. Do not provide explicit seat IDs.";
    private static final String MANUAL_PLAN_MESSAGE =
            "This seating plan requires manual seat selection. Use the manual flow with specific seat IDs.";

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

    @MockitoBean
    VenueServiceClient venueServiceClient;

    @MockitoBean
    TicketServiceClient ticketServiceClient;

    @Autowired
    OrderRepository orderRepository;

    @LocalServerPort
    int port;

    private final ObjectMapper mapper = new ObjectMapper();
    private final HttpClient http = HttpClient.newHttpClient();

    private static GetSeatingPlanResponse autoPlan() throws InvalidProtocolBufferException {
        return GetSeatingPlanResponse.parseFrom(HexFormat.of().parseHex(SEATING_PLAN_WIRE));
    }

    private static Map<String, Object> order(Map<String, Object> shape) {
        var order = new java.util.HashMap<String, Object>(shape);
        order.put("ticketId", UUID.randomUUID().toString());
        order.put("planId", UUID.randomUUID().toString());
        order.put("quantity", 1);
        return order;
    }

    private static Map<String, Object> explicitSeats() {
        return order(Map.of("seatIds", List.of(UUID.randomUUID().toString())));
    }

    private static Map<String, Object> sectionOnly() {
        return order(Map.of("sectionId", UUID.randomUUID().toString()));
    }

    private HttpResponse<String> post(String path, Object body) throws IOException, InterruptedException {
        var request = HttpRequest.newBuilder(URI.create("http://localhost:" + port + path))
                .header("Content-Type", "application/json")
                .header("X-User-Id", UUID.randomUUID().toString())
                .POST(HttpRequest.BodyPublishers.ofString(mapper.writeValueAsString(body)))
                .build();
        return http.send(request, HttpResponse.BodyHandlers.ofString());
    }

    private void assertRejectedOverRest(Map<String, Object> order, String message) throws Exception {
        var response = post("/api/orders/seated", order);

        assertThat(response.statusCode()).isEqualTo(400);
        JsonNode error = mapper.readTree(response.body()).path("error");
        assertThat(error.path("code").asString()).isEqualTo("BAD_REQUEST");
        assertThat(error.path("message").asString()).isEqualTo(message);
        assertThat(orderRepository.count()).isZero();
    }

    private void assertRejectedOverGraphQl(Map<String, Object> order, String message) throws Exception {
        var response = post("/graphql", Map.of("query", MUTATION, "variables", Map.of("input", order)));

        JsonNode errors = mapper.readTree(response.body()).path("errors");
        assertThat(errors.size()).as("errors in %s", errors).isEqualTo(1);
        JsonNode error = errors.path(0);
        assertThat(error.path("message").asString()).isEqualTo(message);
        assertThat(error.path("path")).isEqualTo(mapper.readTree("[\"createSeatedOrder\"]"));
        assertThat(error.path("locations").size()).isEqualTo(1);
        assertThat(error.path("extensions")).isEqualTo(
                mapper.readTree("{\"code\":\"BAD_REQUEST\",\"classification\":\"BAD_REQUEST\"}"));
        assertThat(orderRepository.count()).isZero();
    }

    @Test
    void decodesTheModesVenueServiceSends() throws Exception {
        assertThat(autoPlan().getAssignmentMode()).isEqualTo("auto");
        assertThat(autoPlan().getPricingMode()).isEqualTo("section");
    }

    @Test
    void explicitSeatsOnAnAutomaticPlanAreRejectedOverRestAndGraphQl() throws Exception {
        when(venueServiceClient.getSeatingPlan(anyString())).thenReturn(autoPlan());

        assertRejectedOverRest(explicitSeats(), AUTO_PLAN_MESSAGE);
        assertRejectedOverGraphQl(explicitSeats(), AUTO_PLAN_MESSAGE);
    }

    @Test
    void aSectionOrderOnAManualPlanIsRejectedOverRestAndGraphQl() throws Exception {
        when(venueServiceClient.getSeatingPlan(anyString()))
                .thenReturn(autoPlan().toBuilder().setAssignmentMode("manual").build());

        assertRejectedOverRest(sectionOnly(), MANUAL_PLAN_MESSAGE);
        assertRejectedOverGraphQl(sectionOnly(), MANUAL_PLAN_MESSAGE);
    }

    @Test
    void refusedAutomaticAssignmentIsAConflictOverRestAndGraphQl() throws Exception {
        UUID ticketId = UUID.randomUUID();
        String planId = UUID.randomUUID().toString();
        when(ticketServiceClient.getTicket(ticketId)).thenReturn(GetTicketResponse.newBuilder()
                .setTicketId(ticketId.toString()).setSeatingPlanId(planId)
                .setTitle("Concert").setPrice("10.00").setVersion(1).build());
        var request = sectionOnly();
        request.put("ticketId", ticketId.toString());
        request.put("planId", planId);
        when(venueServiceClient.getSeatingPlan(anyString())).thenReturn(autoPlan().toBuilder()
                .setTicketId(ticketId.toString()).setPlanId(planId).build());
        when(venueServiceClient.autoAssignAndReserve(anyString(), anyString(), anyString(),
                any(UUID.class), any(UUID.class), anyInt(), any(Instant.class)))
                .thenReturn(AutoAssignAndReserveResponse.newBuilder().setSuccess(false).build());
        String message = "Not enough seats are available in this section";

        var rest = post("/api/orders/seated", request);
        assertThat(rest.statusCode()).isEqualTo(409);
        JsonNode restError = mapper.readTree(rest.body()).path("error");
        assertThat(restError.path("code").asString()).isEqualTo("CONFLICT");
        assertThat(restError.path("message").asString()).isEqualTo(message);

        var graphql = post("/graphql",
                Map.of("query", MUTATION, "variables", Map.of("input", request)));
        JsonNode errors = mapper.readTree(graphql.body()).path("errors");
        assertThat(errors.size()).as("errors in %s", errors).isEqualTo(1);
        assertThat(errors.path(0).path("message").asString()).isEqualTo(message);
        assertThat(errors.path(0).path("extensions").path("code").asString()).isEqualTo("CONFLICT");
        assertThat(orderRepository.count()).isZero();
    }
}
