package com.ticketing.orders.config;

import org.junit.jupiter.api.Test;

import java.util.Map;

import static org.assertj.core.api.Assertions.assertThat;

/**
 * Every topic order-service consumes must have its {@code .dlq} declared in
 * {@code infra/helm/files/topics.yaml}. Managed Kafka does not auto-create topics, so a
 * missing dead-letter topic would block the consumer on the first failed record.
 */
class DeadLetterTopicsProvisionedTest {

    @Test
    void everyConsumedTopicHasADeclaredDeadLetterTopic() throws Exception {
        Map<String, Integer> declared = ProvisionedTopics.partitionsByTopic();
        var consumed = ProvisionedTopics.consumedTopics();

        assertThat(consumed).as("topics found on @KafkaListener methods").isNotEmpty();
        for (String topic : consumed) {
            assertThat(declared).as("source topic " + topic).containsKey(topic);
            assertThat(declared).as("dead-letter topic for " + topic)
                    .containsKey(topic + KafkaConfig.DLQ_SUFFIX);
        }
    }
}
