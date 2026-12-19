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
      class={iconOnly ? 'subagent-open' : 'text-action subagent-link'}
      type="button"
      aria-label={`Open subagent: ${title}`}
      title={iconOnly ? `Open subagent: ${title}` : undefined}
      onClick={() => onOpen(sessionId)}
    >
      {!iconOnly && <span class="subagent-link-title">{title}</span>}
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
    <span class="subagent-target-links">
      {targets.map((target, index) => (
        <SubagentLink
          key={target.sessionId}
          title={titles[index]}
          sessionId={target.sessionId}
          onOpen={onOpen}
        />
      ))}
    </span>
  );
}

/** Raw identity for expanded details only: handle beside the canonical ID. */
export function SubagentIdentity({ targets }: { targets: SubagentTarget[] }) {
  if (!targets.length) return null;
  const titles = subagentTitles(targets);
  return (
    <dl class="subagent-identity">
      {targets.map((target, index) => (
        <div key={target.sessionId}>
          <dt>{titles[index]}</dt>
          <dd>
            {target.handle && <code>{target.handle}</code>}
            {target.handle && ' · '}
            <code>{target.sessionId}</code>
          </dd>
        </div>
      ))}
    </dl>
  );
}
