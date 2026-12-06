// Pure rules for how a seat is shown, kept separate so they can be tested.
import type { Seat } from '../api';

export const MAX_SEATS = 6;

/** What a seat is on the server, from this order's point of view. */
export type SeatKind =
  | 'available'
  | 'yours-held' // held by this order
  | 'yours-booked' // booked by this order
  | 'held' // held by another order
  | 'booked'; // booked by another order

export interface SeatView {
  kind: SeatKind;
  /** In this order's current selection. */
  selected: boolean;
  /** Selected, but it belongs to another order: the selection cannot be reserved as it is. */
  conflict: boolean;
  /** Whether pressing the seat changes the selection. */
  canToggle: boolean;
  /** Full description for assistive technology; colour is never the only cue. */
  label: string;
}

function kindOf(seat?: Seat): SeatKind {
  if (!seat || seat.status === 'available') return 'available';
  if (seat.mine) return seat.status === 'booked' ? 'yours-booked' : 'yours-held';
  return seat.status;
}

/**
 * How to show one seat. seat is undefined until the seat map has loaded.
 * A seat taken by another order stays pressable while it is selected, so the
 * user can remove it from the selection after a conflict.
 */
export function seatView(id: string, seat: Seat | undefined, selected: boolean, editable: boolean): SeatView {
  const kind = kindOf(seat);
  const takenByOther = kind === 'held' || kind === 'booked';
  const conflict = selected && takenByOther;
  const canToggle = editable && !!seat && (!takenByOther || selected);

  let state: string;
  if (conflict) state = 'no longer available; remove it from your selection';
  // Customer wording: the page does not say who holds a seat or why.
  else if (kind === 'held') state = 'temporarily unavailable';
  else if (kind === 'booked') state = 'booked';
  else if (kind === 'yours-booked') state = 'your booked seat';
  else if (kind === 'yours-held') state = selected ? 'reserved for you' : 'reserved for you, removed from your selection';
  else state = selected ? 'selected, not yet reserved' : 'available';

  return { kind, selected, conflict, canToggle, label: `Seat ${id}, ${state}` };
}

/**
 * Whether the seat map still shows this order holding (not booking) any seat.
 * It asks only whether a seat is still this order's, not whether it is free
 * again: a released seat that another order takes at once also ends it.
 */
export function showsOwnHold(seats?: Seat[]): boolean {
  return !!seats?.some((s) => s.mine && s.status === 'held');
}

/** "7C", "7C and 7D", "7C, 7D and 8A". */
export function listSeats(ids: string[]): string {
  if (ids.length <= 1) return ids.join('');
  return `${ids.slice(0, -1).join(', ')} and ${ids[ids.length - 1]}`;
}
