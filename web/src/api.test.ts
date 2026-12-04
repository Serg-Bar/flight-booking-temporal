import { afterEach, describe, expect, it, vi } from 'vitest';
import { api, ApiError, outcomeUnknown } from './api';

afterEach(() => vi.unstubAllGlobals());

const respond = (status: number, body: unknown) =>
  vi.fn(async () => new Response(JSON.stringify(body), { status }));

describe('outcomeUnknown', () => {
  it('treats a 4xx answer as definite', () => {
    expect(outcomeUnknown(new ApiError(409, 'seat_conflict', 'taken'))).toBe(false);
    expect(outcomeUnknown(new ApiError(409, 'invalid_state', 'stale'))).toBe(false);
    expect(outcomeUnknown(new ApiError(422, 'invalid_input', 'bad code'))).toBe(false);
  });
  it('treats a timeout, a server failure and a network error as unknown', () => {
    expect(outcomeUnknown(new ApiError(504, 'timeout', 'timed out'))).toBe(true);
    expect(outcomeUnknown(new ApiError(503, 'unavailable', 'down'))).toBe(true);
    expect(outcomeUnknown(new TypeError('Failed to fetch'))).toBe(true);
  });
});

describe('api', () => {
  it('sends the order version with a seat change', async () => {
    const fetch = respond(200, { orderId: 'o1', seats: ['1A'], version: 4 });
    vi.stubGlobal('fetch', fetch);
    const order = await api.setSeats('o1', ['1A'], 3);
    expect(order.version).toBe(4);
    const [path, init] = fetch.mock.calls[0] as unknown as [string, RequestInit];
    expect(path).toBe('/api/orders/o1/seats');
    expect(JSON.parse(init.body as string)).toEqual({ seats: ['1A'], version: 3 });
  });

  it('reports a timed-out payment as a 504 whose outcome is unknown', async () => {
    vi.stubGlobal('fetch', respond(504, { error: { code: 'timeout', message: 'may still be applied' } }));
    const err = await api.pay('o1', '12345').catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).code).toBe('timeout');
    expect(outcomeUnknown(err)).toBe(true);
  });
});
