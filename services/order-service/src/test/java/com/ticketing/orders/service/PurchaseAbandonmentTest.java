package com.ticketing.orders.service;

import com.ticketing.orders.grpc.TicketServiceGrpc;
import java.net.ServerSocket;
import io.grpc.ServerBuilder;
import io.grpc.Server;
import io.grpc.ManagedChannelBuilder;
import io.grpc.ManagedChannel;
import io.grpc.ConnectivityState;
import com.ticketing.orders.grpc.ReleaseResult;
import com.ticketing.orders.grpc.TicketServiceClient;
import com.ticketing.orders.grpc.VenueServiceClient;
import com.ticketing.orders.repository.AbandonedPurchases;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.extension.ExtendWith;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.EnumSource;
import org.mockito.Mock;
import org.mockito.junit.jupiter.MockitoExtension;

import java.time.Duration;
import java.util.List;
import java.util.Optional;
import java.util.UUID;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.stream.Stream;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyInt;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.Mockito.atMost;
import static org.mockito.Mockito.doAnswer;
import static org.mockito.Mockito.inOrder;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoInteractions;
import static org.mockito.Mockito.when;

@ExtendWith(MockitoExtension.class)
class PurchaseAbandonmentTest {

    @Mock AbandonedPurchases abandonedPurchases;
    @Mock TicketServiceClient ticketServiceClient;
    @Mock VenueServiceClient venueServiceClient;

    private final UUID userId = UUID.randomUUID();
    private static final String KEY = "given-up-key-1";
    private final UUID reservationId = IdempotencyKeys.reservationId(userId, KEY);

    private PurchaseAbandonment abandonment() {
        return new PurchaseAbandonment(abandonedPurchases, ticketServiceClient, venueServiceClient, 15);
    }

    @Test
    void abandon_shouldReleaseWhateverIsHeld_whenNoOrderWasMade() {
        when(abandonedPurchases.abandon(reservationId, userId)).thenReturn(Optional.empty());

        assertThat(abandonment().abandon(userId, KEY).orderId()).isNull();

        verify(ticketServiceClient).releaseReservation(reservationId, "ABANDONED");
        verify(venueServiceClient).releaseSeatReservation(reservationId, "ABANDONED");
    }

    @Test
    void abandon_shouldReleaseNothing_whenTheOrderExists() {
        UUID orderId = UUID.randomUUID();
        when(abandonedPurchases.abandon(reservationId, userId)).thenReturn(Optional.of(orderId));

        assertThat(abandonment().abandon(userId, KEY).orderId()).isEqualTo(orderId);

        verifyNoInteractions(ticketServiceClient, venueServiceClient);
    }

    @Test
    void abandon_shouldAnswer_whenAReleaseHangs() {
        when(abandonedPurchases.abandon(reservationId, userId)).thenReturn(Optional.empty());
        var hung = new CountDownLatch(1);
        doAnswer(invocation -> {
            hung.await(30, TimeUnit.SECONDS);
            return ReleaseResult.FAILED;
        })
                .when(ticketServiceClient).releaseReservation(any(), anyString());

        long started = System.nanoTime();
        assertThat(abandonment().abandon(userId, KEY).orderId()).isNull();

        // The shop gives up on an answer after 5 seconds.
        assertThat(TimeUnit.NANOSECONDS.toSeconds(System.nanoTime() - started)).isLessThan(4);
        hung.countDown();
    }

    private void due(UUID... ids) {
        when(abandonedPurchases.claimDueReleases(Duration.ofMinutes(16), Duration.ofSeconds(30), 100))
                .thenReturn(List.of(ids));
    }

    @ParameterizedTest
    @EnumSource(value = ReleaseResult.class, names = "RELEASED", mode = EnumSource.Mode.EXCLUDE)
    void retry_shouldKeepThePurchase_whenNoReleaseIsConfirmed(ReleaseResult result) {
        due(reservationId);
        when(ticketServiceClient.releaseReservation(reservationId, "ABANDONED")).thenReturn(result);
        when(venueServiceClient.releaseSeatReservation(reservationId, "ABANDONED"))
                .thenReturn(ReleaseResult.NOTHING_HELD);

        abandonment().retryReleases();

        verify(abandonedPurchases, never()).markReleased(any());
    }

    @Test
    void retry_shouldFinishThePurchase_whenAServiceConfirmsTheRelease() {
        due(reservationId);
        when(ticketServiceClient.releaseReservation(reservationId, "ABANDONED"))
                .thenReturn(ReleaseResult.UNREACHABLE);
        when(venueServiceClient.releaseSeatReservation(reservationId, "ABANDONED"))
                .thenReturn(ReleaseResult.RELEASED);

        abandonment().retryReleases();

        verify(abandonedPurchases).markReleased(reservationId);
    }

    private static List<UUID> purchases(int count) {
        return Stream.generate(UUID::randomUUID).limit(count).toList();
    }

    /** What the claim hands out, batch by batch, until nothing is due. */
    @SafeVarargs
    private void dueInBatches(List<UUID> first, List<UUID>... rest) {
        when(abandonedPurchases.claimDueReleases(Duration.ofMinutes(16), Duration.ofSeconds(30), 100))
                .thenReturn(first, rest);
    }

    private void bothAnswer(ReleaseResult ticket, ReleaseResult venue) {
        when(ticketServiceClient.releaseReservation(any(), anyString())).thenReturn(ticket);
        when(venueServiceClient.releaseSeatReservation(any(), anyString())).thenReturn(venue);
    }

    @Test
    void retry_shouldGetThroughEverythingDue_inOneRound() {
        dueInBatches(purchases(100), purchases(100), purchases(7));
        bothAnswer(ReleaseResult.NOTHING_HELD, ReleaseResult.RELEASED);

        abandonment().retryReleases();

        verify(ticketServiceClient, times(207)).releaseReservation(any(), anyString());
        verify(abandonedPurchases, times(207)).markReleased(any());
    }

    @Test
    void retry_shouldReleaseOnlySoManyAtOnce() {
        dueInBatches(purchases(40));
        var running = new AtomicInteger();
        var most = new AtomicInteger();
        when(ticketServiceClient.releaseReservation(any(), anyString())).thenAnswer(invocation -> {
            most.accumulateAndGet(running.incrementAndGet(), Math::max);
            Thread.sleep(20);
            running.decrementAndGet();
            return ReleaseResult.NOTHING_HELD;
        });
        when(venueServiceClient.releaseSeatReservation(any(), anyString()))
                .thenReturn(ReleaseResult.NOTHING_HELD);

        abandonment().retryReleases();

        assertThat(most.get()).isBetween(2, PurchaseAbandonment.RETRY_CONCURRENCY);
    }

    @Test
    void retry_shouldStopAskingAServiceThatIsDown_andGoOnWithTheOther() {
        dueInBatches(purchases(100), purchases(100), List.of());
        bothAnswer(ReleaseResult.UNREACHABLE, ReleaseResult.RELEASED);

        abandonment().retryReleases();

        verify(ticketServiceClient, atMost(
                PurchaseAbandonment.UNANSWERED_LIMIT + PurchaseAbandonment.RETRY_CONCURRENCY - 1))
                .releaseReservation(any(), anyString());
        verify(venueServiceClient, times(200)).releaseSeatReservation(any(), anyString());
    }

    @Test
    void retry_shouldClaimNoMore_whenBothServicesAreDown() {
        dueInBatches(purchases(100), purchases(100));
        bothAnswer(ReleaseResult.UNREACHABLE, ReleaseResult.UNREACHABLE);

        abandonment().retryReleases();

        verify(abandonedPurchases, times(1)).claimDueReleases(any(), any(), anyInt());
    }

    /** One record can be answered "unavailable" every time while the service is up. */
    @Test
    void retry_shouldNotHoldUpTheRest_whenOnePurchaseIsAlwaysUnanswered() {
        List<UUID> due = purchases(30);
        dueInBatches(due);
        bothAnswer(ReleaseResult.RELEASED, ReleaseResult.NOTHING_HELD);
        when(ticketServiceClient.releaseReservation(due.get(0), "ABANDONED"))
                .thenReturn(ReleaseResult.UNREACHABLE);

        abandonment().retryReleases();

        verify(ticketServiceClient, times(30)).releaseReservation(any(), anyString());
    }

    @Test
    void retry_shouldReconnectBeforeARoundThatHasWork_andNotOtherwise() {
        dueInBatches(List.of(), purchases(1));
        bothAnswer(ReleaseResult.RELEASED, ReleaseResult.NOTHING_HELD);
        PurchaseAbandonment abandonment = abandonment();

        abandonment.retryReleases();
        verify(ticketServiceClient, never()).reconnect();

        abandonment.retryReleases();
        var order = inOrder(ticketServiceClient);
        order.verify(ticketServiceClient).reconnect();
        order.verify(ticketServiceClient).releaseReservation(any(), anyString());
        verify(venueServiceClient).reconnect();
    }

    @Test
    void reconnect_shouldConnectAtOnce_whenTheServiceIsBackDuringTheBackoff() throws Exception {
        int port;
        try (ServerSocket socket = new ServerSocket(0)) {
            port = socket.getLocalPort();
        }
        ManagedChannel channel = ManagedChannelBuilder.forAddress("127.0.0.1", port).usePlaintext().build();
        Server server = null;
        try {
            // Refused until the wait between attempts has grown to seconds.
            long until = System.nanoTime() + TimeUnit.SECONDS.toNanos(5);
            while (System.nanoTime() < until) {
                channel.getState(true);
                Thread.sleep(50);
            }
            server = ServerBuilder.forPort(port).build().start();
            assertThat(channel.getState(false)).isEqualTo(ConnectivityState.TRANSIENT_FAILURE);

            new TicketServiceClient(TicketServiceGrpc.newBlockingStub(channel)).reconnect();

            assertThat(channel.getState(false)).isEqualTo(ConnectivityState.READY);
        } finally {
            channel.shutdownNow();
            if (server != null) {
                server.shutdownNow();
            }
        }
    }
}
