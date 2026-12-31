package com.ticketing.orders.service;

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

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.Mockito.doAnswer;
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

    @Test
    void retry_shouldAskAServiceThatIsDownOnlyOnceARound() {
        due(UUID.randomUUID(), UUID.randomUUID(), UUID.randomUUID());
        when(ticketServiceClient.releaseReservation(any(), anyString())).thenReturn(ReleaseResult.UNREACHABLE);
        when(venueServiceClient.releaseSeatReservation(any(), anyString())).thenReturn(ReleaseResult.RELEASED);

        abandonment().retryReleases();

        verify(ticketServiceClient, times(1)).releaseReservation(any(), anyString());
        verify(venueServiceClient, times(3)).releaseSeatReservation(any(), anyString());
    }
}

