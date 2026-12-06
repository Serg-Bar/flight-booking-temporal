import type { Order, OrderStatus } from '../api';
import { Icon, type IconName } from '../components/Icon';
import type { Tone } from '../components/Notice';
import { MAX_SEATS } from './seats';

// One entry per status: the compiler reports a status that has none.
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

/** The order's status in words. A change is announced politely to a screen reader. */
export function OrderStatusPanel({ order }: { order: Order }) {
  const status = STATUS[order.status];
  return (
    <div className={`status status-${status.tone}`} role="status" aria-live="polite">
      <span className="status-icon">
        <Icon name={status.icon} size={22} />
      </span>
      <div>
        <h2 className="status-title">{status.title}</h2>
        <p>{order.failureReason ?? status.text}</p>
      </div>
    </div>
  );
}
