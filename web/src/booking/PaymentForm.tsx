import { useState, type FormEvent } from 'react';

/**
 * The payment code field and the Pay button. The typed code is this form's
 * own state; sending the payment is the caller's.
 *
 * seatsChanged: the selection differs from the reserved seats, which must be
 * reserved again before paying. submitting: a payment request is in flight,
 * so a second one cannot be sent.
 */
export function PaymentForm(props: { seatsChanged: boolean; submitting: boolean; onPay: (code: string) => void }) {
  const [code, setCode] = useState('');
  const ready = code.length === 5 && !props.submitting && !props.seatsChanged;

  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (ready) props.onPay(code);
  };

  return (
    <form onSubmit={submit} className="pay">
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
        {props.seatsChanged
          ? 'Reserve your updated seats before paying.'
          : 'Enter the 5-digit code to pay for your seats.'}
      </p>
      <button type="submit" className="button button-block" disabled={!ready}>
        {props.submitting ? 'Submitting…' : 'Pay'}
      </button>
    </form>
  );
}
