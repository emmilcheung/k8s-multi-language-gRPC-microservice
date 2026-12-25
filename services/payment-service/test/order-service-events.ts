/**
 * orders.order.created values as order-service writes them, produced by
 * serialising its OrderCreatedEvent class with its Jackson version. There is no
 * `amount` and no `currency`; a general-admission order has `seatIds: null`.
 */
function orderCreated(data: Record<string, unknown>) {
  return {
    data,
    datacontenttype: 'application/json',
    id: 'a2ec36ad-fe17-4698-a773-6bf09d342925',
    source: 'order-service',
    specversion: '1.0',
    time: '2026-12-25T07:47:06.804621Z',
    type: 'orders.order.created',
  };
}

const common = {
  userId: 'a1b2c3d4-0000-4000-8000-1234567890ab',
  ticketId: '7c9e6679-7425-40de-944b-e07fc1f90ae7',
  ticketTitle: 'Arena Night',
  expiresAt: '2099-12-25T15:07:25.886821+08:00',
  version: 0,
  quantity: 2,
};

export const GENERAL_ADMISSION_CREATED = orderCreated({
  ...common,
  orderId: '3f8b0c1e-9a4d-4c7b-8f21-5d6e7a8b9c0d',
  ticketPrice: 50.0,
  reservationId: '0d9f1b7a-2c4e-4f8a-9b1d-3e5f7a9c1b2d',
  seatIds: null,
});

export const SEATED_CREATED = orderCreated({
  ...common,
  orderId: '9b2d4f6a-1c3e-4a5b-8d7f-0e1a2b3c4d5e',
  ticketPrice: 120.0,
  reservationId: '1e0a2c8b-3d5f-4a9b-8c2e-4f6a8b0d2c3e',
  seatIds: ['5a1e2b3c-4d5e-4f60-8a9b-0c1d2e3f4a5b', '6b2f3c4d-5e6f-4071-9bac-1d2e3f4a5b6c'],
});
