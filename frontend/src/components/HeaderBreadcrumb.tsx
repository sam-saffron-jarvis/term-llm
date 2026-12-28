import { forkEdge } from '../domain/fork';
import { useId, useRef, useState } from 'preact/hooks';
import { useStore } from '../app/context';
import { resolveProjectContext } from '../domain/project-context';
import { Icon } from './Icon';
import { lazyPopover } from './lazyPopover';

type ProjectContext = NonNullable<ReturnType<typeof resolveProjectContext>>;

export const LazyProjectMenu = lazyPopover('project menu', () =>
  import('./ProjectMenu').then(({ ProjectMenu }) => ProjectMenu),
);

function ProjectCrumb({ context }: { context: ProjectContext }) {
  const [open, setOpen] = useState(false);
  const id = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const close = () => {
    setOpen(false);
    trigger.current?.focus({ preventScroll: true });
  };
  return (
    <>
      <button
        ref={trigger}
        type="button"
        class="header-crumb header-crumb-project"
        aria-label={`Project ${context.name}`}
        aria-haspopup="dialog"
        aria-expanded={open}
        aria-controls={id}
        onPointerEnter={() => void LazyProjectMenu.preload()}
        onFocus={() => void LazyProjectMenu.preload()}
        onClick={() => (open ? close() : setOpen(true))}
      >
        <span>{context.name}</span>
        <Icon class="header-crumb-chevron" name="chevron-down" />
      </button>
      {open && <LazyProjectMenu id={id} context={context} trigger={trigger} onClose={close} />}
    </>
  );
}

export function HeaderBreadcrumb({ context }: { context: ProjectContext | null }) {
  const store = useStore();
  const session = store.activeSession.value;
  const dir = store.currentWorktreeDir.value;
  const worktree =
    store.worktreesAvailable() && (dir !== '' || store.draftActive.value || !context);
  const paths = Boolean(session && store.branchPathCount.value > 1);
  const source = forkEdge(store.branchTree.value, session?.id)?.source;
  const label = dir.split('/').pop() || 'root';
  return (
    <div class={`header-title-context${context || worktree || paths ? ' has-context' : ''}`}>
      {context && <ProjectCrumb key={context.id} context={context} />}
      {worktree && (
        <button
          type="button"
          class="header-crumb header-crumb-worktree"
          id="chipWorktreeTrigger"
          aria-label={`Worktree ${label}`}
          onClick={() => {
            store.modal.value = 'worktrees';
            void store.loadWorktrees();
          }}
        >
          <Icon name="branch" />
          <span class="chip-label">{label}</span>
        </button>
      )}
      {(session?.title || !context) && (
        <h1 class="header-title" id="activeSessionTitle">
          {session?.title || 'Chat'}
        </h1>
      )}
      {paths && (
        <button
          class="header-title-badge branch-tree-trigger"
          id="branchTreeBtn"
          type="button"
          aria-haspopup="dialog"
          onClick={() => void store.loadBranchTree()}
        >
          {store.branchPathCount.value} paths
        </button>
      )}
      {!!source?.number && (
        <button
          class="header-title-badge fork-of-badge"
          type="button"
          onClick={() => void store.resolveAndSelectSession(source.id)}
        >
          <Icon class="glyph-icon" name="fork" /> Fork of #{source.number}
        </button>
      )}
    </div>
  );
}
