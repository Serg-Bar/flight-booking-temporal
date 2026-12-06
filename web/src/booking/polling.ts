// Pure rules for polling and the countdown, kept separate so they can be tested.
import type { OrderStatus } from '../api';

export const TERMINAL: readonly OrderStatus[] = ['CONFIRMED', 'FAILED', 'EXPIRED'];

export const isTerminal = (status?: OrderStatus) => !!status && TERMINAL.includes(status);

/**
 * How often to poll the order, in ms, or false to stop.
 *
 * - Payment in progress: every second; the result arrives within seconds.
 * - Pending or seats held: every 5 s. Only the user's own actions or expiry
 *   change the order, and expiry is handled by a refetch scheduled for it.
 * - Terminal: never; the order can no longer change.
 * - A change was sent but not answered (awaitingOutcome): every second until
 *   the order shows what happened to it.
 */
export function orderPollInterval(status?: OrderStatus, awaitingOutcome = false): number | false {
  if (awaitingOutcome && !isTerminal(status)) return 1000;
  switch (status) {
    case 'PAYMENT_PROCESSING':
      return 1000;
    case 'PENDING':
    case 'SEATS_HELD':
      return 5000;
    default:
      return false;
  }
}

/**
 * How often to refresh the seat map, in ms, or false to stop.
 *
 * - Pending or seats held: every 5 s, to show other customers' seats.
 * - Terminal, and the map still shows this order holding seats: every second.
 *   A failed or expired order reports its status slightly before the flight
 *   frees its seats, so one refresh at that moment can still see them held.
 *   Without this the map would keep showing released seats as held. It ends
 *   as soon as no seat is this order's, whoever holds the seats by then.
 * - Otherwise: never; the seats can no longer change for this order.
 */
export function seatPollInterval(status?: OrderStatus, mapShowsOwnHold = false): number | false {
  if (status === 'PENDING' || status === 'SEATS_HELD') return 5000;
  if (isTerminal(status) && mapShowsOwnHold) return 1000;
  return false;
}

/**
 * Milliseconds left until expiresAt, measured on the server's clock.
 * The client clock may be off; serverTime and receivedAt give the offset.
 */
export function remainingMs(expiresAt: string, serverTime: string, receivedAt: number, now: number): number {
  const skew = Date.parse(serverTime) - receivedAt; // server clock minus client clock
  return Math.max(0, Date.parse(expiresAt) - (now + skew));
}

export function formatCountdown(ms: number): string {
  const total = Math.ceil(ms / 1000);
  const m = Math.floor(total / 60);
  const s = total % 60;
  return `${m}:${s.toString().padStart(2, '0')}`;
}
