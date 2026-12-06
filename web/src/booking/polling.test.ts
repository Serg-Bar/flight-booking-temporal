import { describe, expect, it } from 'vitest';
import type { Seat } from '../api';
import { formatCountdown, isTerminal, orderPollInterval, remainingMs, seatPollInterval } from './polling';
import { showsOwnHold } from './seats';

describe('orderPollInterval', () => {
  it('polls fast while payment is processing', () => {
    expect(orderPollInterval('PAYMENT_PROCESSING')).toBe(1000);
  });
  it('polls slowly while the user is choosing seats', () => {
    expect(orderPollInterval('PENDING')).toBe(5000);
    expect(orderPollInterval('SEATS_HELD')).toBe(5000);
  });
  it('polls fast while a change has been sent but not answered', () => {
    expect(orderPollInterval('SEATS_HELD', true)).toBe(1000);
    expect(orderPollInterval('PENDING', true)).toBe(1000);
    expect(orderPollInterval('CONFIRMED', true)).toBe(false);
  });
  it('stops at terminal statuses', () => {
    for (const s of ['CONFIRMED', 'FAILED', 'EXPIRED'] as const) {
      expect(orderPollInterval(s)).toBe(false);
      expect(isTerminal(s)).toBe(true);
    }
  });
});

describe('seatPollInterval', () => {
  it('refreshes only while seats can change', () => {
    expect(seatPollInterval('SEATS_HELD')).toBe(5000);
    expect(seatPollInterval('PAYMENT_PROCESSING')).toBe(false);
    expect(seatPollInterval('CONFIRMED')).toBe(false);
  });
  it('keeps refreshing after the order ends while the map still shows its hold', () => {
    for (const s of ['CONFIRMED', 'FAILED', 'EXPIRED'] as const) {
      expect(seatPollInterval(s, true)).toBe(1000);
      expect(seatPollInterval(s, false)).toBe(false);
    }
  });
  it('stops once the released seats are another order’s, without waiting for them to be free', () => {
    const takenAtOnce: Seat[] = [
      { id: '7C', status: 'held', mine: false },
      { id: '7D', status: 'booked', mine: false },
    ];
    for (const s of ['FAILED', 'EXPIRED'] as const) {
      expect(seatPollInterval(s, showsOwnHold(takenAtOnce))).toBe(false);
    }
  });
  it('does not treat the order’s own hold as stale while it is still open', () => {
    expect(seatPollInterval('PAYMENT_PROCESSING', true)).toBe(false);
    expect(seatPollInterval('SEATS_HELD', true)).toBe(5000);
  });
});

describe('remainingMs', () => {
  const serverTime = '2026-01-01T12:00:00Z';
  const expiresAt = '2026-01-01T12:15:00Z';
  const serverMs = Date.parse(serverTime);

  it('counts down from the server time', () => {
    expect(remainingMs(expiresAt, serverTime, serverMs, serverMs)).toBe(15 * 60_000);
    expect(remainingMs(expiresAt, serverTime, serverMs, serverMs + 60_000)).toBe(14 * 60_000);
  });

  it('corrects for a client clock that runs ahead', () => {
    const clientAhead = serverMs + 5 * 60_000; // client clock is 5 minutes fast
    expect(remainingMs(expiresAt, serverTime, clientAhead, clientAhead)).toBe(15 * 60_000);
  });

  it('never goes below zero', () => {
    expect(remainingMs(expiresAt, serverTime, serverMs, serverMs + 20 * 60_000)).toBe(0);
  });
});

describe('formatCountdown', () => {
  it('formats minutes and seconds', () => {
    expect(formatCountdown(15 * 60_000)).toBe('15:00');
    expect(formatCountdown(61_000)).toBe('1:01');
    expect(formatCountdown(500)).toBe('0:01');
    expect(formatCountdown(0)).toBe('0:00');
  });
});
