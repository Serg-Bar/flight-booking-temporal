// A few inline icons, so the app needs no icon dependency. All are decorative:
// the text next to each one carries the meaning.
import type { ReactNode } from 'react';

export type IconName = 'plane' | 'seat' | 'check' | 'cross' | 'clock' | 'alert' | 'info' | 'offline' | 'spinner' | 'arrow';

const PATHS: Record<IconName, ReactNode> = {
  plane: <path d="M21.5 2.5 10.5 13.5M21.5 2.5l-7 19-4-8-8-4z" />,
  seat: <path d="M7 4h10a2 2 0 0 1 2 2v7H5V6a2 2 0 0 1 2-2zM4 13h16v4H4zM7 17v3M17 17v3" />,
  check: <path d="m5 12.5 4.5 4.5L19 7.5" />,
  cross: <path d="M6.5 6.5l11 11M17.5 6.5l-11 11" />,
  clock: (
    <>
      <circle cx="12" cy="12" r="8.5" />
      <path d="M12 7.5V12l3 2" />
    </>
  ),
  alert: (
    <>
      <path d="M12 3.5 2.5 20h19z" />
      <path d="M12 10v4.5M12 17.2v.3" />
    </>
  ),
  info: (
    <>
      <circle cx="12" cy="12" r="8.5" />
      <path d="M12 11v5.5M12 7.5v.3" />
    </>
  ),
  offline: (
    <>
      <path d="M7 18.5h9.5a4 4 0 0 0 1.2-7.8A5.5 5.5 0 0 0 8.2 8.4M5.6 10.6A4 4 0 0 0 7 18.5" />
      <path d="M4 4l16 16" />
    </>
  ),
  spinner: <path d="M12 3.5a8.5 8.5 0 1 0 8.5 8.5" />,
  arrow: <path d="M4 12h15M13.5 6.5 19 12l-5.5 5.5" />,
};

export function Icon({ name, size = 20 }: { name: IconName; size?: number }) {
  return (
    <svg
      className={`icon icon-${name}`}
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="2"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      focusable="false"
    >
      {PATHS[name]}
    </svg>
  );
}
