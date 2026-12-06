import type { ReactNode } from 'react';
import { Icon, type IconName } from './Icon';

/** The colour family of a notice or status panel. */
export type Tone = 'info' | 'progress' | 'success' | 'warning' | 'danger' | 'neutral';

/**
 * A message with an icon, a title and an optional action.
 * role "alert" interrupts a screen reader; "status" waits its turn.
 */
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
