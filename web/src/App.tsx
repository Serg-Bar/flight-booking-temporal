import { useState } from 'react';
import { useMutation, useQuery } from '@tanstack/react-query';
import { api, type Flight } from './api';
import { OrderView } from './OrderView';

interface Current {
  flightId: string;
  orderId: string;
}

// The current order is kept in the URL hash so a reload resumes it.
function readHash(): Current | undefined {
  const p = new URLSearchParams(window.location.hash.slice(1));
  const flightId = p.get('flight');
  const orderId = p.get('order');
  return flightId && orderId ? { flightId, orderId } : undefined;
}

function writeHash(c?: Current) {
  window.location.hash = c ? `flight=${c.flightId}&order=${c.orderId}` : '';
}

export function App() {
  const [current, setCurrent] = useState<Current | undefined>(readHash);
  const flights = useQuery({ queryKey: ['flights'], queryFn: api.flights, staleTime: Infinity });

  const create = useMutation({
    mutationFn: (flightId: string) => api.createOrder(flightId),
    onSuccess: (o) => {
      const c = { flightId: o.flightId, orderId: o.orderId };
      writeHash(c);
      setCurrent(c);
    },
  });

  const restart = () => {
    writeHash(undefined);
    setCurrent(undefined);
  };

  const flight = flights.data?.find((f) => f.id === current?.flightId);

  return (
    <main>
      <header>
        <h1>✈ Flight Booking</h1>
      </header>
      {flights.isError && <p className="error">Could not load flights: {flights.error.message}</p>}
      {current && flight ? (
        <OrderView key={current.orderId} flight={flight} orderId={current.orderId} onRestart={restart} />
      ) : (
        <FlightList flights={flights.data ?? []} onBook={(id) => create.mutate(id)} busy={create.isPending} />
      )}
      {create.isError && <p className="error">Could not create the order: {create.error.message}</p>}
    </main>
  );
}

function FlightList({ flights, onBook, busy }: { flights: Flight[]; onBook: (id: string) => void; busy: boolean }) {
  return (
    <section className="panel">
      <h2>Choose a flight</h2>
      <ul className="flights">
        {flights.map((f) => (
          <li key={f.id}>
            <div>
              <strong>
                {f.from} → {f.to}
              </strong>
              <span className="muted">
                {' '}
                {f.id} · {new Date(f.departure).toLocaleString()}
              </span>
            </div>
            <button disabled={busy} onClick={() => onBook(f.id)}>
              Book
            </button>
          </li>
        ))}
      </ul>
    </section>
  );
}
