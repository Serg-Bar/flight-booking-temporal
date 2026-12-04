// Thin client for the REST API. Types mirror the Go JSON responses.

export type OrderStatus =
  | 'PENDING'
  | 'SEATS_HELD'
  | 'PAYMENT_PROCESSING'
  | 'CONFIRMED'
  | 'FAILED'
  | 'EXPIRED';

export interface Flight {
  id: string;
  from: string;
  to: string;
  departure: string;
  rows: number;
  columns: string;
}

export interface Seat {
  id: string;
  status: 'available' | 'held' | 'booked';
  mine?: boolean;
}

export interface Order {
  orderId: string;
  flightId: string;
  status: OrderStatus;
  seats: string[];
  /** Counts applied seat changes; sent back with the next seat change. */
  version: number;
  expiresAt?: string;
  failureReason?: string;
  confirmationCode?: string;
  serverTime: string;
  /** Client clock when the response arrived; used with serverTime for skew. */
  receivedAt: number;
}

export class ApiError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
    public seats: string[] = [],
  ) {
    super(message);
  }
}

/**
 * Whether a failed change (seat selection or payment) may still have been
 * applied. A 4xx response is a definite "no". Anything else is not: a timeout
 * (504), a server-side failure, or a network error after the request was sent.
 * The caller must then read the order status instead of reporting a failure.
 */
export function outcomeUnknown(e: unknown): boolean {
  return !(e instanceof ApiError) || e.status >= 500;
}

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(path, {
    method,
    headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    const e = data?.error ?? {};
    throw new ApiError(res.status, e.code ?? 'unknown', e.message ?? res.statusText, e.seats ?? []);
  }
  return data as T;
}

const withReceivedAt = (o: Omit<Order, 'receivedAt'>): Order => ({ ...o, receivedAt: Date.now() });

export const api = {
  flights: () => request<Flight[]>('GET', '/api/flights'),
  seats: (flightId: string, orderId?: string) =>
    request<Seat[]>(
      'GET',
      `/api/flights/${flightId}/seats${orderId ? `?orderId=${encodeURIComponent(orderId)}` : ''}`,
    ),
  createOrder: (flightId: string) => request<Order>('POST', '/api/orders', { flightId }).then(withReceivedAt),
  order: (orderId: string) => request<Order>('GET', `/api/orders/${orderId}`).then(withReceivedAt),
  /** version is the order version the selection was based on; a stale one is refused. */
  setSeats: (orderId: string, seats: string[], version: number) =>
    request<Order>('PUT', `/api/orders/${orderId}/seats`, { seats, version }).then(withReceivedAt),
  pay: (orderId: string, code: string) =>
    request<Order>('POST', `/api/orders/${orderId}/payment`, { code }).then(withReceivedAt),
};
