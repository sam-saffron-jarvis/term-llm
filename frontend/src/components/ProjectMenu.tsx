import type { RefObject } from 'preact';
import { useLayoutEffect, useRef } from 'preact/hooks';
import { useStore } from '../app/context';
import type { resolveProjectContext } from '../domain/project-context';
import { observePopoverPosition, positionPopover } from '../platform/browser';
import { copyText } from '../platform/clipboard';
import { containPopoverScroll } from '../platform/popover-scroll';
import { Icon } from './Icon';

/** The header's project actions, loaded the first time the crumb is used. */
export function ProjectMenu({
  id,
  context,
  trigger,
  onClose,
}: {
  id: string;
  context: NonNullable<ReturnType<typeof resolveProjectContext>>;
  trigger: RefObject<HTMLButtonElement | null>;
  onClose: () => void;
}) {
  const store = useStore();
  const popover = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    if (!trigger.current || !popover.current) return;
    positionPopover(trigger.current, popover.current, true);
    popover.current
      .querySelector<HTMLButtonElement>('.chip-popover-item')
      ?.focus({ preventScroll: true });
    const stopPositioning = observePopoverPosition(trigger.current, popover.current, true);
    const stopScroll = containPopoverScroll(popover.current);
    return () => {
      stopPositioning();
      stopScroll();
    };
  }, [trigger]);
  const close = () => {
    const panel = popover.current;
    if (panel && typeof panel.close === 'function') panel.close();
    onClose();
  };
  const canStart = Boolean(
    context.project && !context.project.archived && context.project.available !== false,
  );
  return (
    <dialog
      ref={popover}
      id={id}
      class="chip-popover chip-popover-project"
      aria-label={`Project ${context.name}`}
      onCancel={(event) => {
        event.preventDefault();
        close();
      }}
      onClick={(event) => {
        if (event.target === event.currentTarget) close();
      }}
    >
      <div class="runtime-popover-header">
        <div class="runtime-popover-heading">
          <div class="runtime-popover-title">{context.name}</div>
          {context.path && (
            <div class="project-popover-path" title={context.path}>
              {context.path}
            </div>
          )}
        </div>
        <button
          type="button"
          class="close-button runtime-popover-close"
          aria-label="Close project menu"
          onClick={close}
        >
          <Icon name="close" />
        </button>
      </div>
      {canStart && (
        <button
          type="button"
          class="chip-popover-item"
          onClick={() => {
            close();
            void store.startProjectChat(context.id);
          }}
        >
          <Icon name="edit" />
          <span class="chip-popover-item-label">New chat in {context.name}</span>
        </button>
      )}
      {store.worktreesAvailable() && (
        <button
          type="button"
          class="chip-popover-item"
          onClick={() => {
            close();
            store.modal.value = 'worktrees';
            void store.loadWorktrees();
          }}
        >
          <Icon name="branch" />
          <span class="chip-popover-item-label">Worktrees…</span>
        </button>
      )}
      {context.path && (
        <button
          type="button"
          class="chip-popover-item"
          onClick={() => {
            close();
            void copyText(context.path!)
              .then(() => store.toast('Copied project path', 'success'))
              .catch((error: unknown) => store.toast(error, 'error'));
          }}
        >
          <Icon name="copy" />
          <span class="chip-popover-item-label">Copy path</span>
        </button>
      )}
    </dialog>
  );
}
