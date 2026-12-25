package com.ticketing.orders.config;

import org.springframework.beans.factory.config.BeanDefinition;
import org.springframework.context.annotation.ClassPathScanningCandidateComponentProvider;
import org.springframework.core.type.filter.AnnotationTypeFilter;
import org.springframework.kafka.annotation.KafkaListener;
import org.springframework.stereotype.Component;
import org.yaml.snakeyaml.Yaml;

import java.io.IOException;
import java.io.InputStream;
import java.lang.reflect.Method;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.TreeSet;

/**
 * Test support: the topics order-service consumes (read from its {@code @KafkaListener}
 * annotations) and the topic layout the deployment provisions (read from
 * {@code infra/helm/files/topics.yaml}, the single declaration used by the kafka-topics Job).
 */
public final class ProvisionedTopics {

    private static final Path TOPICS_FILE = Path.of("..", "..", "infra", "helm", "files", "topics.yaml");

    private ProvisionedTopics() {
    }

    /** Every topic named by a {@code @KafkaListener} in the kafka package. */
    public static TreeSet<String> consumedTopics() throws ClassNotFoundException {
        TreeSet<String> topics = new TreeSet<>();
        var scanner = new ClassPathScanningCandidateComponentProvider(false);
        scanner.addIncludeFilter(new AnnotationTypeFilter(Component.class));
        for (BeanDefinition bd : scanner.findCandidateComponents("com.ticketing.orders.kafka")) {
            Class<?> type = Class.forName(bd.getBeanClassName());
            for (Method m : type.getDeclaredMethods()) {
                KafkaListener listener = m.getAnnotation(KafkaListener.class);
                if (listener != null) {
                    topics.addAll(List.of(listener.topics()));
                }
            }
        }
        return topics;
    }

    /** Topic name to partition count, as declared in topics.yaml. */
    @SuppressWarnings("unchecked")
    public static Map<String, Integer> partitionsByTopic() throws IOException {
        try (InputStream in = Files.newInputStream(TOPICS_FILE)) {
            Map<String, Object> doc = new Yaml().load(in);
            Map<String, Integer> result = new LinkedHashMap<>();
            for (Map<String, Object> topic : (List<Map<String, Object>>) doc.get("topics")) {
                result.put((String) topic.get("name"), ((Number) topic.get("partitions")).intValue());
            }
            return result;
        }
    }
}
