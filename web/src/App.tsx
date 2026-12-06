import { useState } from 'react';
import { useMutation, useQuery } from '@tanstack/react-query';
import { api, type Flight } from './api';
import { OrderView } from './booking/OrderView';
import { Icon } from './components/Icon';
import { Loading } from './components/Loading';
import { Notice } from './components/Notice';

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
    <>
      <header className="app-bar">
        <div className="app-bar-inner">
          <span className="brand">
            <Icon name="plane" size={22} />
            Flight Booking
          </span>
        </div>
      </header>
      <main>
        {flights.isError && (
          <section className="panel narrow">
            <Notice tone="warning" icon="offline" title="Flights unavailable" role="alert">
              The flight list could not be loaded. Try again in a moment.
            </Notice>
            <div className="button-row">
              <button className="button" onClick={() => void flights.refetch()} disabled={flights.isFetching}>
                {flights.isFetching ? 'Retrying…' : 'Try again'}
              </button>
            </div>
          </section>
        )}
        {flights.isPending && <Loading>Loading flights…</Loading>}
        {flights.data &&
          (current && flight ? (
            <OrderView key={current.orderId} flight={flight} orderId={current.orderId} onRestart={restart} />
          ) : (
            <FlightList
              flights={flights.data}
              onBook={(id) => create.mutate(id)}
              busyWith={create.isPending ? create.variables : undefined}
              failed={create.isError}
            />
          ))}
      </main>
    </>
  );
}

const day = new Intl.DateTimeFormat(undefined, { weekday: 'short', day: 'numeric', month: 'short', year: 'numeric' });
const time = new Intl.DateTimeFormat(undefined, { hour: '2-digit', minute: '2-digit' });

function FlightList(props: { flights: Flight[]; onBook: (id: string) => void; busyWith?: string; failed: boolean }) {
  return (
    <section className="flight-list" aria-labelledby="flights-heading">
      <h1 id="flights-heading">Choose a flight</h1>
      <p className="muted lead">Pick a flight to choose your seats. Nothing is reserved until you select seats.</p>
      {props.failed && (
        <Notice tone="warning" icon="offline" title="Booking could not be started" role="alert">
          The booking service did not answer. Try again in a moment.
        </Notice>
      )}
      <ul className="flights">
        {props.flights.map((f) => {
          const departs = new Date(f.departure);
          return (
            <li key={f.id} className="panel flight">
              <div className="flight-route">
                <strong>{f.from}</strong>
                <Icon name="arrow" />
                <span className="sr-only">to</span>
                <strong>{f.to}</strong>
              </div>
              <dl className="flight-facts">
                <div>
                  <dt>Flight</dt>
                  <dd>{f.id}</dd>
                </div>
                <div>
                  <dt>Departs</dt>
                  <dd>
                    <time dateTime={f.departure}>
                      {day.format(departs)}, {time.format(departs)}
                    </time>
                  </dd>
                </div>
                <div>
                  <dt>Cabin</dt>
                  <dd>{f.rows * f.columns.length} seats</dd>
                </div>
              </dl>
              <button
                className="button"
                disabled={props.busyWith !== undefined}
                onClick={() => props.onBook(f.id)}
                aria-label={`Book flight ${f.id}, ${f.from} to ${f.to}`}
              >
                {props.busyWith === f.id ? 'Starting…' : 'Book'}
              </button>
            </li>
          );
        })}
      </ul>
    </section>
  );
}
