import { useEffect, useState, type FormEvent } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { api, ApiError, outcomeUnknown, type Flight, type Order } from './api';
import { useCountdown, useOrder, useSeats } from './hooks';
import { formatCountdown, isTerminal } from './polling';

const STATUS_LABEL: Record<Order['status'], string> = {
  PENDING: 'Choose your seats',
  SEATS_HELD: 'Seats reserved',
  PAYMENT_PROCESSING: 'Processing payment…',
  CONFIRMED: 'Booking confirmed',
  FAILED: 'Payment failed',
  EXPIRED: 'Reservation expired',
};

/** The parts of an order that a seat change or payment alters, as one comparable value. */
type OrderState = string;
const orderState = (o?: Order): OrderState => `${o?.status}/${o?.version}`;

export function OrderView({ flight, orderId, onRestart }: { flight: Flight; orderId: string; onRestart: () => void }) {
  const queryClient = useQueryClient();
  // Set when a seat change or payment got no definite answer: it may still be
  // applied, so the page says so and reads the order status until it changes.
  const [unconfirmed, setUnconfirmed] = useState<{ what: 'seats' | 'payment'; sentAt: OrderState }>();
  const orderQuery = useOrder(orderId, !!unconfirmed);
  const order = orderQuery.data;
  const seatsQuery = useSeats(flight.id, orderId, order?.status);
  const remaining = useCountdown(order);

  const [selected, setSelected] = useState<string[]>([]);
  const [taken, setTaken] = useState<string[]>([]);
  const [code, setCode] = useState('');
  const [message, setMessage] = useState<string>();

  // Start from the server's seats whenever they change (first load, after an update).
  const serverSeats = order?.seats.join(',');
  // Keyed on the seat list's value, not its identity.
  useEffect(() => setSelected(order?.seats ?? []), [serverSeats]);

  // Once the order differs from what it was when the request was sent, the
  // request has been accounted for (or overtaken) and the notice can go.
  const state = orderState(order);
  useEffect(() => {
    if (unconfirmed && state !== unconfirmed.sentAt) setUnconfirmed(undefined);
  }, [state, unconfirmed]);

  // Refresh the seat map once when the order reaches its final state.
  useEffect(() => {
    if (isTerminal(order?.status)) void queryClient.invalidateQueries({ queryKey: ['seats', flight.id] });
  }, [order?.status, flight.id, queryClient]);

  const onOrder = (o: Order) => {
    queryClient.setQueryData(['order', orderId], o);
    void queryClient.invalidateQueries({ queryKey: ['seats', flight.id] });
  };
  const onError = (what: 'seats' | 'payment') => (e: Error, _vars: void, sentAt?: OrderState) => {
    if (outcomeUnknown(e)) {
      // Not a failure: the request may still be applied.
      if (sentAt !== undefined) setUnconfirmed({ what, sentAt });
    } else {
      setMessage(e.message);
      if (e instanceof ApiError) setTaken(e.seats);
    }
    void queryClient.invalidateQueries({ queryKey: ['order', orderId] });
    void queryClient.invalidateQueries({ queryKey: ['seats', flight.id] });
  };
  const onMutate = (): OrderState => {
    setMessage(undefined);
    setUnconfirmed(undefined);
    setTaken([]);
    return state; // the order as it was when the request was sent
  };

  const holdSeats = useMutation({
    mutationFn: () => api.setSeats(orderId, selected, order?.version ?? 0),
    onMutate,
    onSuccess: onOrder,
    onError: onError('seats'),
  });
  const pay = useMutation({
    mutationFn: () => api.pay(orderId, code),
    onMutate,
    onSuccess: onOrder,
    onError: onError('payment'),
  });

  if (orderQuery.isError && !orderQuery.data) {
    return (
      <section className="panel">
        <p className="error">This order could not be loaded: {orderQuery.error.message}</p>
        <button onClick={onRestart}>Start a new booking</button>
      </section>
    );
  }
  if (!order) return <p className="muted">Loading order…</p>;

  const editable = order.status === 'PENDING' || order.status === 'SEATS_HELD';
  const changed = selected.join(',') !== order.seats.join(',');
  const toggle = (id: string) =>
    setSelected((s) => (s.includes(id) ? s.filter((x) => x !== id) : [...s, id].sort()));

  const submitPayment = (e: FormEvent) => {
    e.preventDefault();
    pay.mutate();
  };

  return (
    <div className="order">
      <section className="panel">
        <h2>
          {flight.id} · {flight.from} → {flight.to}
        </h2>
        <SeatMap
          flight={flight}
          seats={seatsQuery.data ?? []}
          selected={selected}
          taken={taken}
          editable={editable}
          onToggle={toggle}
        />
        {editable && (
          <div className="actions">
            <span className="muted">
              {selected.length ? `Selected: ${selected.join(', ')}` : 'Select up to 6 seats'}
            </span>
            <button
              disabled={!changed || selected.length === 0 || selected.length > 6 || holdSeats.isPending}
              onClick={() => holdSeats.mutate()}
            >
              {holdSeats.isPending ? 'Reserving…' : order.seats.length ? 'Update seats' : 'Reserve seats'}
            </button>
          </div>
        )}
      </section>

      <section className="panel status">
        <div className={`badge badge-${order.status.toLowerCase()}`}>{STATUS_LABEL[order.status]}</div>
        {orderQuery.isError && (
          <p className="warning">Can't reach the booking service. Showing the last known status; retrying…</p>
        )}

        {remaining !== undefined && (
          <div className={`countdown ${remaining < 60_000 ? 'urgent' : ''}`}>
            <span>Seats held for</span>
            <strong>{formatCountdown(remaining)}</strong>
            <small>Changing seats restarts the timer.</small>
          </div>
        )}

        {order.seats.length > 0 && (
          <p>
            Seats: <strong>{order.seats.join(', ')}</strong>
          </p>
        )}

        {order.status === 'SEATS_HELD' && (
          <form onSubmit={submitPayment} className="pay">
            <label htmlFor="code">5-digit payment code</label>
            <input
              id="code"
              inputMode="numeric"
              autoComplete="off"
              maxLength={5}
              value={code}
              onChange={(e) => setCode(e.target.value.replace(/\D/g, ''))}
              placeholder="12345"
            />
            <button type="submit" disabled={code.length !== 5 || pay.isPending || changed}>
              {pay.isPending ? 'Submitting…' : 'Pay'}
            </button>
            {changed && <small className="muted">Reserve your updated seats before paying.</small>}
          </form>
        )}

        {order.status === 'PAYMENT_PROCESSING' && (
          <p className="muted">Validating your payment. Failed attempts are retried automatically, up to 3 times.</p>
        )}
        {order.status === 'CONFIRMED' && (
          <p className="success">
            Confirmation code <strong>{order.confirmationCode}</strong>. A confirmation has been sent.
          </p>
        )}
        {order.failureReason && <p className="error">{order.failureReason}</p>}
        {unconfirmed && (
          <p className="warning" role="status">
            {unconfirmed.what === 'payment'
              ? 'We have not had an answer about your payment yet. It may still go through.'
              : 'We have not had an answer about your seat change yet. It may still be applied.'}{' '}
            Checking the order status… If it does not change, you can safely try again.
          </p>
        )}
        {message && !isTerminal(order.status) && <p className="error">{message}</p>}

        {isTerminal(order.status) && <button onClick={onRestart}>Start a new booking</button>}
        <p className="muted small">Order {order.orderId}</p>
      </section>
    </div>
  );
}

function SeatMap(props: {
  flight: Flight;
  seats: { id: string; status: string; mine?: boolean }[];
  selected: string[];
  taken: string[];
  editable: boolean;
  onToggle: (id: string) => void;
}) {
  const byId = new Map(props.seats.map((s) => [s.id, s]));
  const cols = props.flight.columns.split('');
  const aisle = Math.ceil(cols.length / 2);

  return (
    <div className="seatmap" role="grid" aria-label="Seat map">
      {Array.from({ length: props.flight.rows }, (_, r) => (
        <div className="row" key={r} role="row">
          <span className="rownum">{r + 1}</span>
          {cols.map((c, i) => {
            const id = `${r + 1}${c}`;
            const seat = byId.get(id);
            const isSelected = props.selected.includes(id);
            const unavailable = !!seat && seat.status !== 'available' && !seat.mine;
            const cls = [
              'seat',
              unavailable ? (seat?.status === 'booked' ? 'booked' : 'held') : '',
              seat?.mine ? 'mine' : '',
              isSelected ? 'selected' : '',
              props.taken.includes(id) ? 'taken' : '',
              i === aisle ? 'aisle' : '',
            ].join(' ');
            return (
              <button
                key={id}
                className={cls}
                disabled={!props.editable || (unavailable && !isSelected)}
                onClick={() => props.onToggle(id)}
                aria-pressed={isSelected}
                title={`${id}${unavailable ? ` (${seat?.status})` : ''}`}
              >
                {c}
              </button>
            );
          })}
        </div>
      ))}
      <div className="legend">
        <span className="seat" /> available <span className="seat selected" /> selected
        <span className="seat held" /> held <span className="seat booked" /> booked
      </div>
    </div>
  );
}
