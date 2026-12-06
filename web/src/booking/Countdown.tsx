import { formatCountdown } from './polling';

/** The time left on the seat hold. remaining is in ms, on the server's clock (see useCountdown). */
export function Countdown({ remaining }: { remaining: number }) {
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
