import { useState, type KeyboardEvent } from 'react';
import type { Flight, Seat } from '../api';
import { Icon } from '../components/Icon';
import { seatView, type SeatView } from './seats';

interface Props {
  flight: Flight;
  /** Undefined until the seat map has loaded. */
  seats?: Seat[];
  selected: string[];
  editable: boolean;
  onToggle: (id: string) => void;
}

/**
 * The cabin as a grid: column letters on top, the row number in the aisle.
 * One seat is in the tab order; the arrow keys, Home and End move between
 * seats, including unavailable ones, so their state can be read.
 */
export function SeatMap({ flight, seats, selected, editable, onToggle }: Props) {
  const cols = flight.columns.split('');
  const half = Math.ceil(cols.length / 2);
  const byId = new Map(seats?.map((s) => [s.id, s]));
  const [focusId, setFocusId] = useState(() => selected[0] ?? `1${cols[0]}`);

  const onKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    const at = (e.target as HTMLElement).dataset.seat;
    if (!at) return;
    let row = parseInt(at, 10);
    let col = cols.indexOf(at.slice(String(row).length));
    if (e.key === 'ArrowUp') row -= 1;
    else if (e.key === 'ArrowDown') row += 1;
    else if (e.key === 'ArrowLeft') col -= 1;
    else if (e.key === 'ArrowRight') col += 1;
    else if (e.key === 'Home') col = 0;
    else if (e.key === 'End') col = cols.length - 1;
    else return;
    e.preventDefault();
    if (row < 1 || row > flight.rows || col < 0 || col >= cols.length) return;
    e.currentTarget.querySelector<HTMLElement>(`[data-seat="${row}${cols[col]}"]`)?.focus();
  };

  const seatCell = (row: number, col: string) => {
    const id = `${row}${col}`;
    const view = seatView(id, byId.get(id), selected.includes(id), editable);
    return (
      <span role="gridcell" key={id}>
        <button
          type="button"
          className={seatClass(view)}
          data-seat={id}
          tabIndex={id === focusId ? 0 : -1}
          aria-label={view.label}
          aria-pressed={view.selected}
          aria-disabled={!view.canToggle}
          onFocus={() => setFocusId(id)}
          onClick={() => view.canToggle && onToggle(id)}
        >
          <SeatFace id={id} view={view} />
        </button>
      </span>
    );
  };

  return (
    <div
      className="cabin"
      role="grid"
      aria-label={`Seat map for flight ${flight.id}. Use the arrow keys to move between seats.`}
      aria-busy={!seats}
      onKeyDown={onKeyDown}
    >
      <div className="cabin-row cabin-head" role="row">
        {cols.slice(0, half).map((c) => (
          <span role="columnheader" key={c}>
            {c}
          </span>
        ))}
        <span role="columnheader" className="aisle">
          <span className="sr-only">Row</span>
        </span>
        {cols.slice(half).map((c) => (
          <span role="columnheader" key={c}>
            {c}
          </span>
        ))}
      </div>
      {Array.from({ length: flight.rows }, (_, i) => i + 1).map((row) => (
        <div className="cabin-row" role="row" key={row}>
          {cols.slice(0, half).map((c) => seatCell(row, c))}
          <span role="rowheader" className="aisle">
            {row}
          </span>
          {cols.slice(half).map((c) => seatCell(row, c))}
        </div>
      ))}
    </div>
  );
}

function seatClass(view: SeatView): string {
  return ['seat', `seat-${view.kind}`, view.selected ? 'is-selected' : '', view.conflict ? 'is-conflict' : '']
    .filter(Boolean)
    .join(' ');
}

/** What is drawn inside a seat. Every state has a mark of its own, not only a colour. */
function SeatFace({ id, view }: { id: string; view: SeatView }) {
  if (view.conflict) return <Icon name="alert" size={18} />;
  if (view.kind === 'booked') return <Icon name="cross" size={18} />;
  if (view.kind === 'held') return <Icon name="clock" size={18} />;
  return (
    <>
      {id}
      {(view.selected || view.kind === 'yours-booked') && (
        <span className="seat-mark">
          <Icon name="check" size={12} />
        </span>
      )}
    </>
  );
}

export function SeatLegend() {
  return (
    <ul className="legend" aria-label="Seat legend">
      <li>
        <span className="seat seat-available" aria-hidden="true" />
        Available
      </li>
      <li>
        <span className="seat seat-available is-selected" aria-hidden="true">
          <span className="seat-mark">
            <Icon name="check" size={12} />
          </span>
        </span>
        Your seats
      </li>
      <li>
        <span className="seat seat-held" aria-hidden="true">
          <Icon name="clock" size={14} />
        </span>
        Temporarily unavailable
      </li>
      <li>
        <span className="seat seat-booked" aria-hidden="true">
          <Icon name="cross" size={14} />
        </span>
        Booked
      </li>
    </ul>
  );
}
