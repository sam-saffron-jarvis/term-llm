import { Icon } from './Icon';
import { subagentTitles, type SubagentTarget } from '../domain/subagent-targets';

/** Opens one child by canonical session ID; the visible text is never identity. */
export function SubagentLink({
  title,
  sessionId,
  onOpen,
  iconOnly = false,
}: {
  title: string;
  sessionId: string;
  onOpen: (sessionId: string) => void;
  iconOnly?: boolean;
}) {
  return (
    <button
      class="text-action subagent-link"
      type="button"
      aria-label={`Open subagent: ${title}`}
      title={iconOnly ? `Open subagent: ${title}` : undefined}
      onClick={() => onOpen(sessionId)}
    >
      {!iconOnly && title}
      <Icon class="glyph-icon" name="arrow-up-right" />
    </button>
  );
}

/** One link per named child, titled by its point-in-time assignment. */
export function SubagentTargetLinks({
  targets,
  onOpen,
}: {
  targets: SubagentTarget[];
  onOpen: (sessionId: string) => void;
}) {
  if (!targets.length) return null;
  const titles = subagentTitles(targets);
  return (
    <div class="subagent-target-links">
      {targets.map((target, index) => (
        <div key={target.sessionId}>
          <SubagentLink title={titles[index]} sessionId={target.sessionId} onOpen={onOpen} />
        </div>
      ))}
    </div>
  );
}

/** Raw identity for expanded details only: handle beside the canonical ID. */
export function SubagentIdentity({ targets: all }: { targets: SubagentTarget[] }) {
  const titles = subagentTitles(all).filter((_, index) => all[index].sessionId);
  const targets = all.filter((target) => target.sessionId);
  if (!targets.length) return null;
  return (
    <div class="subagent-identity">
      {targets.map((target, index) => (
        <div key={target.sessionId}>
          <strong>{titles[index]}</strong> {target.handle && <code>{target.handle}</code>}
          {target.handle && ' · '}
          <code>{target.sessionId}</code>
        </div>
      ))}
    </div>
  );
}
