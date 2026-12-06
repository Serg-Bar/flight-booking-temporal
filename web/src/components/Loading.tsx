import type { ReactNode } from 'react';
import { Icon } from './Icon';

export function Loading({ children }: { children: ReactNode }) {
  return (
    <p className="loading" role="status">
      <Icon name="spinner" /> {children}
    </p>
  );
}
