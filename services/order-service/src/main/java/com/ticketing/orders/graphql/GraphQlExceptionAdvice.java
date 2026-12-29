package com.ticketing.orders.graphql;

import com.ticketing.orders.exception.BadRequestException;
import com.ticketing.orders.exception.ConflictException;
import com.ticketing.orders.exception.OrderTotalTooHighException;
import com.ticketing.orders.exception.PurchaseLimitException;
import com.ticketing.orders.exception.SeatContentionException;
import graphql.GraphQLError;
import graphql.GraphqlErrorBuilder;
import graphql.schema.DataFetchingEnvironment;
import org.springframework.graphql.data.method.annotation.GraphQlExceptionHandler;
import org.springframework.graphql.execution.ErrorType;
import org.springframework.web.bind.annotation.ControllerAdvice;

import java.util.Map;

/**
 * GraphQL counterpart of the REST {@code GlobalExceptionHandler}: a request the
 * service rejects is reported as a client error carrying the same code and
 * message as the REST response, not as {@code INTERNAL_ERROR}.
 */
@ControllerAdvice
public class GraphQlExceptionAdvice {

    @GraphQlExceptionHandler
    public GraphQLError handleBadRequest(BadRequestException ex, DataFetchingEnvironment env) {
        // Built from the environment so the error carries the field's path; without
        // it graphql-java adds a second error for the non-null field.
        return GraphqlErrorBuilder.newError(env)
                .errorType(ErrorType.BAD_REQUEST)
                .message(ex.getMessage())
                .extensions(Map.of("code", "BAD_REQUEST"))
                .build();
    }

    @GraphQlExceptionHandler
    public GraphQLError handlePurchaseLimit(PurchaseLimitException ex, DataFetchingEnvironment env) {
        return GraphqlErrorBuilder.newError(env)
                .errorType(ErrorType.BAD_REQUEST)
                .message(ex.getReason())
                .extensions(Map.of("code", "PURCHASE_LIMIT"))
                .build();
    }

    @GraphQlExceptionHandler
    public GraphQLError handleOrderTotalTooHigh(OrderTotalTooHighException ex, DataFetchingEnvironment env) {
        return GraphqlErrorBuilder.newError(env)
                .errorType(ErrorType.BAD_REQUEST)
                .message(ex.getMessage())
                .extensions(Map.of("code", "ORDER_TOTAL_TOO_HIGH"))
                .build();
    }

    @GraphQlExceptionHandler
    public GraphQLError handleConflict(ConflictException ex, DataFetchingEnvironment env) {
        // ErrorType has no CONFLICT; the code extension is what tells it apart.
        return GraphqlErrorBuilder.newError(env)
                .errorType(ErrorType.BAD_REQUEST)
                .message(ex.getMessage())
                .extensions(Map.of("code", "CONFLICT"))
                .build();
    }

    @GraphQlExceptionHandler
    public GraphQLError handleSeatContention(SeatContentionException ex, DataFetchingEnvironment env) {
        return GraphqlErrorBuilder.newError(env)
                .errorType(ErrorType.BAD_REQUEST)
                .message(ex.getMessage())
                .extensions(Map.of("code", "SEATS_CONTENDED"))
                .build();
    }
}
