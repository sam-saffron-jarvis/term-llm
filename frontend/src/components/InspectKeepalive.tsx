import type { RefObject } from 'preact';
import type { StatRow } from '../domain/inspect';
import { formatElapsedDuration } from '../platform/elapsed-clock';

// Inspect is a snapshot, so times are relative to when it was loaded.
function timeLabel(time: string, now: number): string {
  const at = Date.parse(time);
  if (!Number.isFinite(at)) return '';
  const date = new Date(at);
  const sameDay = date.toDateString() === new Date(now).toDateString();
  const clock = sameDay ? date.toLocaleTimeString() : date.toLocaleString();
  const seconds = Math.round((at - now) / 1000);
  if (!seconds) return `${clock}, now`;
  const distance = formatElapsedDuration(Math.abs(seconds) * 1000);
  return seconds > 0 ? `${clock}, in ${distance}` : `${clock}, ${distance} ago`;
}

export function InspectKeepalive({
  rows,
  loadedAt,
  section,
}: {
  rows: StatRow[];
  loadedAt: number;
  section: RefObject<HTMLElement | null>;
}) {
  return (
    <section
      ref={section}
      tabIndex={-1}
      class="inspect-keepalive"
      aria-label="Prompt cache keepalive"
    >
      <h3>Prompt cache keepalive</h3>
      <p class="inspect-note">As of {new Date(loadedAt).toLocaleTimeString()}</p>
      <dl class="inspect-stats">
        {rows.map((row) => (
          <div key={row.label}>
            <dt>{row.label}</dt>
            <dd>
              {[row.value, row.time && timeLabel(row.time, loadedAt)].filter(Boolean).join(' ')}
            </dd>
          </div>
        ))}
      </dl>
    </section>
  );
}
