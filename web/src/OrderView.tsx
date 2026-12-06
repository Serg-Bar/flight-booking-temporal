import { useEffect, useState, type FormEvent, type ReactNode } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { api, ApiError, outcomeUnknown, type Flight, type Order, type OrderStatus } from './api';
import { useCountdown, useOrder, useSeats } from './hooks';
import { Icon, type IconName } from './icons';
import { formatCountdown, isTerminal } from './polling';
import { SeatLegend, SeatMap } from './SeatMap';
import { listSeats, MAX_SEATS } from './seats';

type Tone = 'info' | 'progress' | 'success' | 'warning' | 'danger' | 'neutral';

const STATUS: Record<OrderStatus, { tone: Tone; icon: IconName; title: string; text?: string }> = {
  PENDING: {
    tone: 'info',
    icon: 'seat',
    title: 'Choose your seats',
    text: `Select up to ${MAX_SEATS} seats, then reserve them. Reserved seats are held for you while you pay.`,
  },
  SEATS_HELD: {
    tone: 'info',
    icon: 'check',
    title: 'Seats reserved',
    text: 'Pay before the timer runs out to keep your seats.',
  },
  PAYMENT_PROCESSING: {
    tone: 'progress',
    icon: 'spinner',
    title: 'Processing payment',
    text: 'Validating your payment. Failed attempts are retried automatically, up to 3 times.',
  },
  CONFIRMED: { tone: 'success', icon: 'check', title: 'Booking confirmed', text: 'A confirmation has been sent.' },
  // The text for these two is the reason the server gives.
  FAILED: { tone: 'danger', icon: 'alert', title: 'Payment failed' },
  EXPIRED: { tone: 'neutral', icon: 'clock', title: 'Reservation expired' },
};

/** The parts of an order that a seat change or payment alters, as one comparable value. */
type OrderState = string;
const orderState = (o?: Order): OrderState => `${o?.status}/${o?.version}`;

type Change = 'seats' | 'payment';

const departure = new Intl.DateTimeFormat(undefined, { dateStyle: 'full', timeStyle: 'short' });

export function OrderView({ flight, orderId, onRestart }: { flight: Flight; orderId: string; onRestart: () => void }) {
  const queryClient = useQueryClient();
  // Set when a seat change or payment got no definite answer: it may still be
  // applied, so the page says so and reads the order status until it changes.
  const [unconfirmed, setUnconfirmed] = useState<{ what: Change; sentAt: OrderState }>();
  const orderQuery = useOrder(orderId, !!unconfirmed);
  const order = orderQuery.data;
  const seatsQuery = useSeats(flight.id, orderId, order?.status);
  const remaining = useCountdown(order);

  const [selected, setSelected] = useState<string[]>([]);
  const [code, setCode] = useState('');
  // A definite refusal of the last request. taken lists the seats of a seat conflict.
  const [refusal, setRefusal] = useState<{ what: Change; message: string; taken: string[] }>();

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

  // Refresh the seat map when the order reaches its final state. useSeats keeps
  // refreshing after that until the map no longer shows this order's hold.
  useEffect(() => {
    if (isTerminal(order?.status)) void queryClient.invalidateQueries({ queryKey: ['seats', flight.id] });
  }, [order?.status, flight.id, queryClient]);

  const onOrder = (o: Order) => {
    queryClient.setQueryData(['order', orderId], o);
    void queryClient.invalidateQueries({ queryKey: ['seats', flight.id] });
  };
  const onError = (what: Change) => (e: Error, _vars: void, sentAt?: OrderState) => {
    if (outcomeUnknown(e)) {
      // Not a failure: the request may still be applied.
      if (sentAt !== undefined) setUnconfirmed({ what, sentAt });
    } else {
      setRefusal({ what, message: e.message, taken: e instanceof ApiError ? e.seats : [] });
    }
    void queryClient.invalidateQueries({ queryKey: ['order', orderId] });
    void queryClient.invalidateQueries({ queryKey: ['seats', flight.id] });
  };
  const onMutate = (): OrderState => {
    setRefusal(undefined);
    setUnconfirmed(undefined);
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

  if (orderQuery.isError && !order) {
    const missing = orderQuery.error instanceof ApiError && orderQuery.error.status === 404;
    return (
      <section className="panel narrow">
        <Notice
          tone={missing ? 'neutral' : 'warning'}
          icon={missing ? 'info' : 'offline'}
          title={missing ? 'Order not found' : 'Booking service unavailable'}
          role="alert"
        >
          {missing
            ? 'This order does not exist or is no longer kept.'
            : 'The order could not be loaded. Nothing has been lost; try again in a moment.'}
        </Notice>
        <div className="button-row">
          {!missing && (
            <button className="button" onClick={() => void orderQuery.refetch()} disabled={orderQuery.isFetching}>
              {orderQuery.isFetching ? 'Retrying…' : 'Try again'}
            </button>
          )}
          <button className="button button-secondary" onClick={onRestart}>
            Start a new booking
          </button>
        </div>
      </section>
    );
  }
  if (!order) return <Loading>Loading your order…</Loading>;

  const editable = order.status === 'PENDING' || order.status === 'SEATS_HELD';
  const changed = selected.join(',') !== order.seats.join(',');
  // A refusal describes the selection that was sent, so it goes once the
  // selection changes. A seat that is still taken stays marked by the seat map.
  const select = (next: (current: string[]) => string[]) => {
    setSelected(next);
    setRefusal((r) => (r?.what === 'seats' ? undefined : r));
  };
  const toggle = (id: string) => select((s) => (s.includes(id) ? s.filter((x) => x !== id) : [...s, id].sort()));

  // Selected seats that another order has taken: from the last refusal, and
  // from the seat map, which may show it before any request is sent.
  const takenOnMap = new Set(seatsQuery.data?.filter((s) => s.status !== 'available' && !s.mine).map((s) => s.id));
  const blocked = editable
    ? selected.filter((id) => takenOnMap.has(id) || (refusal?.what === 'seats' && refusal.taken.includes(id)))
    : [];
  const tooMany = selected.length > MAX_SEATS;
  const canReserve = changed && selected.length > 0 && !tooMany && blocked.length === 0 && !holdSeats.isPending;

  const submitPayment = (e: FormEvent) => {
    e.preventDefault();
    if (code.length === 5 && !pay.isPending && !changed) pay.mutate();
  };

  const status = STATUS[order.status];
  const seatsLabel = order.status === 'CONFIRMED' ? 'Booked seats' : 'Reserved seats';

  return (
    <div className="booking">
      <section className="panel seat-panel" aria-labelledby="flight-heading">
        <header className="flight-head">
          <p className="eyebrow">Flight {flight.id}</p>
          <h2 id="flight-heading">
            {flight.from} <Icon name="arrow" size={22} /> <span className="sr-only">to</span> {flight.to}
          </h2>
          <p className="muted">
            <time dateTime={flight.departure}>{departure.format(new Date(flight.departure))}</time>
          </p>
        </header>

        {seatsQuery.isError && (
          <Notice tone="warning" icon="offline" title="Seat map unavailable" role="status">
            {seatsQuery.data
              ? 'The seat map could not be refreshed and may be out of date. Retrying…'
              : 'The seat map could not be loaded. Retrying…'}
          </Notice>
        )}

        <SeatMap flight={flight} seats={seatsQuery.data} selected={selected} editable={editable} onToggle={toggle} />
        <SeatLegend />

        {blocked.length > 0 && (
          <Notice
            tone="danger"
            icon="alert"
            title={blocked.length > 1 ? 'Some seats are no longer available' : 'A seat is no longer available'}
            role="alert"
            action={
              <button
                className="button button-secondary button-small"
                onClick={() => select((s) => s.filter((id) => !blocked.includes(id)))}
              >
                Remove {blocked.length > 1 ? 'them' : 'it'} from my selection
              </button>
            }
          >
            {listSeats(blocked)} {blocked.length > 1 ? 'were' : 'was'} taken by another customer.{' '}
            {order.seats.length > 0 && `Your reservation of ${listSeats(order.seats)} is unchanged. `}
            Choose other seats and reserve again.
          </Notice>
        )}
        {refusal?.what === 'seats' && blocked.length === 0 && editable && (
          <Notice tone="danger" icon="alert" title="Seats not updated" role="alert">
            {sentence(refusal.message)}
          </Notice>
        )}

        {editable && (
          <div className="seat-actions">
            <p className="selection" aria-live="polite">
              {selected.length === 0 && `Select up to ${MAX_SEATS} seats.`}
              {selected.length > 0 && (
                <>
                  <span className="muted">Selected</span> <strong>{selected.join(', ')}</strong>
                </>
              )}
              {tooMany && <span className="field-error"> Select at most {MAX_SEATS} seats.</span>}
            </p>
            <button className="button" disabled={!canReserve} onClick={() => holdSeats.mutate()}>
              {holdSeats.isPending ? 'Reserving…' : order.seats.length ? 'Update seats' : 'Reserve seats'}
            </button>
          </div>
        )}
      </section>

      <aside className="panel summary" aria-label="Your booking">
        <div className={`status status-${status.tone}`} role="status" aria-live="polite">
          <span className="status-icon">
            <Icon name={status.icon} size={22} />
          </span>
          <div>
            <h2 className="status-title">{status.title}</h2>
            <p>{order.failureReason ?? status.text}</p>
          </div>
        </div>

        {remaining !== undefined && <Countdown remaining={remaining} />}

        {order.status === 'CONFIRMED' && (
          <div className="confirmation">
            <span className="eyebrow">Confirmation code</span>
            <strong>{order.confirmationCode}</strong>
          </div>
        )}

        <dl className="facts">
          <div>
            <dt>Flight</dt>
            <dd>
              {flight.id} · {flight.from} to {flight.to}
            </dd>
          </div>
          <div>
            <dt>{seatsLabel}</dt>
            <dd>{order.seats.length ? order.seats.join(', ') : 'None'}</dd>
          </div>
          <div>
            <dt>Order reference</dt>
            <dd className="reference">{order.orderId}</dd>
          </div>
        </dl>

        {orderQuery.isError && (
          <Notice tone="warning" icon="offline" title="Booking service unavailable" role="status">
            Showing the last known status. Retrying…
          </Notice>
        )}
        {unconfirmed && (
          <Notice tone="warning" icon="clock" title="Waiting for an answer" role="status">
            {unconfirmed.what === 'payment'
              ? 'We have not had an answer about your payment yet. It may still go through.'
              : 'We have not had an answer about your seat change yet. It may still be applied.'}{' '}
            Checking the order status… If it does not change, you can safely try again.
          </Notice>
        )}
        {refusal?.what === 'payment' && !isTerminal(order.status) && (
          <Notice tone="danger" icon="alert" title="Payment not accepted" role="alert">
            {sentence(refusal.message)}
          </Notice>
        )}

        {order.status === 'SEATS_HELD' && (
          <form onSubmit={submitPayment} className="pay">
            <label htmlFor="code">Payment code</label>
            <input
              id="code"
              inputMode="numeric"
              autoComplete="off"
              pattern="\d{5}"
              maxLength={5}
              value={code}
              onChange={(e) => setCode(e.target.value.replace(/\D/g, ''))}
              placeholder="12345"
              aria-describedby="code-hint"
            />
            <p id="code-hint" className="hint">
              {changed ? 'Reserve your updated seats before paying.' : 'Enter the 5-digit code to pay for your seats.'}
            </p>
            <button type="submit" className="button button-block" disabled={code.length !== 5 || pay.isPending || changed}>
              {pay.isPending ? 'Submitting…' : 'Pay'}
            </button>
          </form>
        )}

        {isTerminal(order.status) && (
          <button
            className={`button button-block ${order.status === 'CONFIRMED' ? 'button-secondary' : ''}`}
            onClick={onRestart}
          >
            Start a new booking
          </button>
        )}
      </aside>
    </div>
  );
}

/** Server messages are lower-case fragments; show them as a sentence. */
const sentence = (s: string) => (s ? s[0].toUpperCase() + s.slice(1) + (/[.!?]$/.test(s) ? '' : '.') : s);

function Countdown({ remaining }: { remaining: number }) {
  const urgent = remaining < 60_000;
  const totalSeconds = Math.ceil(remaining / 1000);
  return (
    <div className={`countdown ${urgent ? 'is-urgent' : ''}`}>
      <span className="eyebrow">Time left to pay</span>
      <strong
        className="countdown-time"
        role="timer"
        aria-label={`${Math.floor(totalSeconds / 60)} minutes ${totalSeconds % 60} seconds left to pay`}
      >
        {formatCountdown(remaining)}
      </strong>
      <p>
        {remaining === 0
          ? 'Time is up. Checking your reservation…'
          : urgent
            ? 'Less than a minute left. Pay now, or your seats will be released.'
            : 'Changing seats restarts the timer.'}
      </p>
      {/* Announced once when it appears, not every second. */}
      <span className="sr-only" aria-live="polite">
        {urgent ? 'Less than one minute left to pay for your seats.' : ''}
      </span>
    </div>
  );
}

export function Notice(props: {
  tone: Tone;
  icon: IconName;
  title: string;
  role: 'alert' | 'status';
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div className={`notice notice-${props.tone}`} role={props.role}>
      <Icon name={props.icon} />
      <div>
        <strong>{props.title}</strong>
        <p>{props.children}</p>
        {props.action}
      </div>
    </div>
  );
}

export function Loading({ children }: { children: ReactNode }) {
  return (
    <p className="loading" role="status">
      <Icon name="spinner" /> {children}
    </p>
  );
}
