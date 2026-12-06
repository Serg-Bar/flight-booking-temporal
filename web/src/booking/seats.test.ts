import { describe, expect, it } from 'vitest';
import type { Seat } from '../api';
import { listSeats, seatView, showsOwnHold } from './seats';

const seat = (status: Seat['status'], mine = false): Seat => ({ id: '7C', status, mine });

describe('seatView', () => {
  it('lets an available seat be selected while the order is editable', () => {
    const v = seatView('7C', seat('available'), false, true);
    expect(v).toMatchObject({ kind: 'available', selected: false, conflict: false, canToggle: true });
    expect(v.label).toBe('Seat 7C, available');
  });

  it('blocks seats that belong to another order', () => {
    expect(seatView('7C', seat('held'), false, true)).toMatchObject({ kind: 'held', canToggle: false });
    expect(seatView('7C', seat('booked'), false, true)).toMatchObject({ kind: 'booked', canToggle: false });
    expect(seatView('7C', seat('held'), false, true).label).toBe('Seat 7C, temporarily unavailable');
  });

  it('marks a selected seat that another order took as a conflict that can be removed', () => {
    const v = seatView('7C', seat('held'), true, true);
    expect(v).toMatchObject({ kind: 'held', selected: true, conflict: true, canToggle: true });
    expect(v.label).toContain('no longer available');
  });

  it('tells the order’s own seats apart from other orders’ seats', () => {
    expect(seatView('7C', seat('held', true), true, true)).toMatchObject({ kind: 'yours-held', conflict: false });
    expect(seatView('7C', seat('held', true), true, true).label).toBe('Seat 7C, reserved for you');
    expect(seatView('7C', seat('booked', true), true, false).label).toBe('Seat 7C, your booked seat');
  });

  it('allows no change once the order is not editable, or before the map has loaded', () => {
    expect(seatView('7C', seat('available'), false, false).canToggle).toBe(false);
    expect(seatView('7C', seat('held', true), true, false).canToggle).toBe(false);
    expect(seatView('7C', undefined, false, true).canToggle).toBe(false);
  });
});

describe('showsOwnHold', () => {
  it('is true only while the map shows this order holding a seat', () => {
    expect(showsOwnHold([seat('held', true)])).toBe(true);
    expect(showsOwnHold([seat('booked', true), seat('held'), seat('available')])).toBe(false);
    expect(showsOwnHold(undefined)).toBe(false);
  });
  it('is false once a released seat belongs to another order, held or booked', () => {
    expect(showsOwnHold([seat('held', false)])).toBe(false);
    expect(showsOwnHold([seat('booked', false)])).toBe(false);
  });
});

describe('listSeats', () => {
  it('joins seat IDs for a sentence', () => {
    expect(listSeats(['7C'])).toBe('7C');
    expect(listSeats(['7C', '7D'])).toBe('7C and 7D');
    expect(listSeats(['7C', '7D', '8A'])).toBe('7C, 7D and 8A');
  });
});
