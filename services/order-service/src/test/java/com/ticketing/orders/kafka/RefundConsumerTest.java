package com.ticketing.orders.kafka;

import com.ticketing.orders.event.RefundCompleted;
import com.ticketing.orders.service.OrderService;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.junit.jupiter.api.Test;
import org.springframework.kafka.support.Acknowledgment;
import tools.jackson.databind.ObjectMapper;

import java.util.UUID;

import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.doThrow;
import static org.mockito.Mockito.inOrder;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verifyNoInteractions;

class RefundConsumerTest {
    private final OrderService service = mock(OrderService.class);
    private final Acknowledgment ack = mock(Acknowledgment.class);
    private final PaymentEventConsumer listener = new PaymentEventConsumer(service, new ObjectMapper());
    private final String event = """
            {"type":"payments.refund.completed","source":"payment-service","time":"2026-01-02T00:00:00Z",
             "data":{"orderId":"%s","userId":"%s","paymentId":"%s","refundId":"%s","amount":2345}}
            """.formatted(UUID.randomUUID(), UUID.randomUUID(), UUID.randomUUID(), UUID.randomUUID());

    private void deliver(String value) {
        listener.onRefundCompleted(new ConsumerRecord<>(RefundCompleted.TOPIC, 0, 1, "private-key", value), ack);
    }

    @Test
    void rejectsOtherEventsAndBadDataWithoutExposingInputOrAcknowledging() {
        for (String bad : new String[]{"{private", null, event.replace("completed", "requested"),
                event.replace("completed", "failed"), event.replace("2345}", "0}"),
                event.replace("orderId\":\"", "orderId\":\"private-")}) {
            assertThatThrownBy(() -> deliver(bad)).hasMessage("Invalid completed refund").hasNoCause();
        }
        verifyNoInteractions(service, ack);
    }

    @Test
    void acknowledgesOnlyAfterTheTransactionReturns() {
        doThrow(new IllegalStateException("rollback")).doNothing().when(service).markRefunded(any());
        assertThatThrownBy(() -> deliver(event)).hasMessage("rollback");
        verifyNoInteractions(ack);
        deliver(event);
        var calls = inOrder(service, ack);
        calls.verify(service, org.mockito.Mockito.times(2)).markRefunded(any());
        calls.verify(ack).acknowledge();
    }
}
