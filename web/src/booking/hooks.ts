import { useEffect, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { api, ApiError, type Order, type OrderStatus } from '../api';
import { orderPollInterval, remainingMs, seatPollInterval } from './polling';
import { showsOwnHold } from './seats';

/**
 * The order, polled at a rate that depends on its status (see orderPollInterval).
 * Polling stops at a terminal status and pauses while the tab is hidden.
 * awaitingOutcome speeds it up while a change has been sent but not answered.
 */
export function useOrder(orderId: string, awaitingOutcome = false) {
  const query = useQuery({
    queryKey: ['order', orderId],
    queryFn: () => api.order(orderId),
    refetchInterval: (q) => orderPollInterval(q.state.data?.status, awaitingOutcome),
    retry: (count, err) => count < 3 && !(err instanceof ApiError && err.status === 404),
  });

  // Expiry time is known in advance, so fetch right after it instead of polling fast.
  const order = query.data;
  const { refetch } = query;
  useEffect(() => {
    if (order?.status !== 'SEATS_HELD' || !order.expiresAt) return;
    const ms = remainingMs(order.expiresAt, order.serverTime, order.receivedAt, Date.now());
    const timer = setTimeout(() => void refetch(), ms + 750);
    return () => clearTimeout(timer);
  }, [order?.status, order?.expiresAt, order?.serverTime, order?.receivedAt, refetch]);

  return query;
}

/**
 * The flight's seat map as this order sees it (see seatPollInterval). After the
 * order ends, the map is refreshed until it no longer shows the order holding seats.
 */
export function useSeats(flightId: string, orderId: string, status?: OrderStatus) {
  return useQuery({
    queryKey: ['seats', flightId, orderId],
    queryFn: () => api.seats(flightId, orderId),
    refetchInterval: (q) => seatPollInterval(status, showsOwnHold(q.state.data)),
  });
}

/**
 * Milliseconds left on the seat hold, ticking locally once a second.
 * The time is read at render; the interval only triggers re-renders, so the
 * first value after seats are reserved is already correct.
 */
export function useCountdown(order?: Order): number | undefined {
  const [, setTick] = useState(0);
  const running = order?.status === 'SEATS_HELD' && !!order.expiresAt;

  useEffect(() => {
    if (!running) return;
    const id = setInterval(() => setTick((t) => t + 1), 1000);
    return () => clearInterval(id);
  }, [running]);

  if (!running || !order?.expiresAt) return undefined;
  return remainingMs(order.expiresAt, order.serverTime, order.receivedAt, Date.now());
}
