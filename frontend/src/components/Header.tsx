import { useEffect, useId, useRef, useState } from 'preact/hooks';
import { useStore } from '../app/context';
import {
  compactModelLabel,
  defaultModel,
  isChatGPTProvider,
  resolveRuntimeSpeed,
  speedTierName,
  resolveRuntimeModel,
  supportedEfforts,
} from '../domain/runtime';
import { planSummary } from '../domain/plan';
import { Icon } from './Icon';
import { ContextMeter } from './ContextMeter';
import { lazyComponent } from './lazyComponent';
import { lazyPopover } from './lazyPopover';
import { HeaderExtensions } from './HeaderExtensions';
import { HeaderBreadcrumb } from './HeaderBreadcrumb';
import { resolveProjectContext } from '../domain/project-context';

// Activity is optional presentation; keep it out of the initial chat bundle.
const ActivityMeter = lazyComponent(() =>
  import('./ActivityMeter').then((module) => module.ActivityMeter).catch(() => () => null),
);

// The chip shows the runtime; the panel that changes it loads when first needed.
export const RuntimeSettings = lazyPopover('runtime settings', () =>
  import('./RuntimeSettings').then((module) => module.RuntimeSettings),
);

function EffortMeter() {
  return (
    <span class="effort-meter" aria-hidden="true">
      <span class="effort-meter-bar effort-meter-bar-1" />
      <span class="effort-meter-bar effort-meter-bar-2" />
      <span class="effort-meter-bar effort-meter-bar-3" />
      <span class="effort-meter-bar effort-meter-bar-4" />
    </span>
  );
}

function RuntimePicker() {
  const store = useStore();
  const [open, setOpen] = useState(false);
  const [pointerOpened, setPointerOpened] = useState(false);
  const popoverID = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const locked = store.runActive.value;
  const session = store.activeSession.value;
  // The selected runtime is the target of an in-progress model swap. Keep it
  // visible while the durable session still reports the previous runtime; if
  // cancelled, the selected target remains ready for the next reply.
  const selectedProvider = store.selectedProvider.value || session?.activeProvider || '';
  const provider = store.runtime.providerFor(selectedProvider);
  const selectedModel =
    store.selectedModel.value ||
    (session?.activeProvider === selectedProvider ? session?.activeModel || '' : '');
  const fallbackModel = defaultModel(provider);
  const providerID = provider?.id || selectedProvider;
  const chatGPTModel = isChatGPTProvider(provider, providerID);
  const selection = resolveRuntimeModel(
    selectedModel || fallbackModel,
    store.selectedEffort.value || session?.activeEffort || '',
    (id) => store.runtime.modelFor(providerID, id),
    chatGPTModel,
  );
  const model = selection.info;
  const runtimePending =
    store.runtime.modelsLoadingProvider.value === providerID &&
    !store.runtime.modelCatalogs.value[providerID];
  const efforts = supportedEfforts(model);
  const effort = efforts.includes(selection.effort) ? selection.effort : '';
  const { tiers, speedTier, fixedTier } = resolveRuntimeSpeed(
    selection,
    provider,
    chatGPTModel,
    store.runtime.preferredSpeedTier.value,
  );
  const close = () => {
    setOpen(false);
    trigger.current?.focus({ preventScroll: true });
  };
  const baseDisplayModel = compactModelLabel(model?.name || selection.model) || 'Auto';
  const displayModel = runtimePending ? 'Loading runtime…' : baseDisplayModel;
  const speedBadge =
    runtimePending ||
    !speedTier ||
    ['auto', 'default', 'standard'].includes(speedTier.toLowerCase())
      ? ''
      : speedTierName(speedTier).toLowerCase();
  const picker = (
    <div class={`model-picker ${locked ? 'locked' : ''}`}>
      <div class="model-chip model-chip-primary" data-chip="model">
        <button
          ref={trigger}
          type="button"
          class="chip-trigger narrow-header-action header-action"
          data-speed-badge={speedBadge ? true : undefined}
          aria-haspopup="dialog"
          aria-controls={popoverID}
          aria-expanded={open}
          aria-label={`Runtime settings: ${displayModel}${speedBadge ? `, ${speedBadge}` : ''}${effort ? `, ${effort} effort` : ''}`}
          data-effort-level={runtimePending ? 'auto' : effort || 'auto'}
          aria-busy={runtimePending || undefined}
          title={
            locked
              ? `${displayModel} · view runtime and queue reasoning effort for the next model turn`
              : `${displayModel} · choose provider, model, and reasoning effort`
          }
          onPointerEnter={() => void RuntimeSettings.preload()}
          onFocus={() => void RuntimeSettings.preload()}
          onClick={(event) => {
            if (open) return close();
            setPointerOpened(event.detail > 0);
            setOpen(true);
          }}
        >
          <span class={`chip-label ${!selectedModel && fallbackModel ? 'stats-muted' : ''}`}>
            {displayModel}
          </span>
          {speedBadge && (
            <span class="runtime-speed-badge" data-speed={speedTier}>
              {speedBadge}
            </span>
          )}
          <EffortMeter />
        </button>
      </div>
    </div>
  );
  const overlay = open && (
    <RuntimeSettings
      id={popoverID}
      trigger={trigger}
      pointerOpened={pointerOpened}
      providerID={providerID}
      modelID={model?.id || ''}
      efforts={efforts}
      tiers={tiers}
      speedTier={speedTier}
      fixedTier={fixedTier}
      onClose={close}
    />
  );
  return (
    <>
      {picker}
      {overlay}
    </>
  );
}

export function Header() {
  const store = useStore();
  const header = useRef<HTMLElement>(null);
  // Keep focus restoration for keyboard navigation, but do not leave any header action
  // focused after a pointer/touch interaction closes its surface.
  useEffect(() => {
    let blurFrame = 0;
    const blurFocusedAction = () => {
      cancelAnimationFrame(blurFrame);
      blurFrame = requestAnimationFrame(() => {
        const active = document.activeElement;
        if (
          active instanceof HTMLButtonElement &&
          header.current?.contains(active) &&
          active.matches('.header-action, .mobile-menu, .header-crumb, .header-title-badge')
        )
          active.blur();
      });
    };
    const blurAfterPointerClick = (event: MouseEvent) => {
      if (event.detail > 0) blurFocusedAction();
    };
    addEventListener('pointerup', blurFocusedAction, true);
    addEventListener('click', blurAfterPointerClick, true);
    return () => {
      cancelAnimationFrame(blurFrame);
      removeEventListener('pointerup', blurFocusedAction, true);
      removeEventListener('click', blurAfterPointerClick, true);
    };
  }, []);
  const session = store.activeSession.value;
  const resumableShell = Boolean(
    session &&
    store.shellStore.enabled.value &&
    !store.shellStore.visible.value &&
    store.shellStore.shellId.value &&
    store.shellStore.sessionId.value === session.id &&
    store.shellStore.status.value !== 'idle',
  );
  const loadedDiff =
    session && store.diff.value.sessionId === session.id && store.diff.value.files.length
      ? store.diff.value.files
      : null;
  const summary = session?.fileChangeSummary;
  const diffFileCount = loadedDiff?.length ?? summary?.fileCount ?? 0;
  const diffAdds =
    loadedDiff?.reduce((sum, file) => sum + (file.additions || 0), 0) ?? summary?.additions ?? 0;
  const diffDels =
    loadedDiff?.reduce((sum, file) => sum + (file.deletions || 0), 0) ?? summary?.deletions ?? 0;
  const showDiff = Boolean(
    session &&
    (diffFileCount > 0 ||
      summary?.git ||
      store.worktreesAvailable() ||
      store.worktreesEnabled.value),
  );
  const diffTitle = `${diffFileCount} changed ${diffFileCount === 1 ? 'file' : 'files'}${diffAdds || diffDels ? ` (${diffAdds ? `+${diffAdds}` : ''}${diffAdds && diffDels ? ' ' : ''}${diffDels ? `−${diffDels}` : ''})` : ''}`;
  const projectContext = resolveProjectContext(
    store.projectsEnabled.value,
    store.projects.value,
    session,
    store.activeProjectId.value,
  );
  const currentPlan = store.currentPlan.value;
  const currentPlanSummary = planSummary(currentPlan);
  const planStatus = currentPlanSummary.complete
    ? `All ${currentPlanSummary.total} steps complete`
    : `Step ${currentPlanSummary.position} of ${currentPlanSummary.total}, ${currentPlanSummary.completed} of ${currentPlanSummary.total} complete`;
  return (
    <header ref={header} class="main-header" tabIndex={-1}>
      <div class="header-title-row">
        <div class="header-left">
          <button
            class="icon-btn mobile-menu"
            id="mobileMenuBtn"
            aria-label="Open sidebar"
            aria-expanded={store.sidebarOpen.value}
            aria-controls="sidebar"
            onClick={() => {
              store.sidebarOpen.value = true;
            }}
          >
            <Icon name="menu" />
          </button>
          <HeaderBreadcrumb context={projectContext} />
          {store.networkState.value !== 'online' && (
            <span
              class={`connection-state ${store.networkState.value === 'offline' ? 'bad' : ''}`}
              id="connectionState"
              aria-live="polite"
            >
              {store.networkState.value === 'retrying' ? 'Reconnecting…' : store.networkState.value}
            </span>
          )}
        </div>
        <HeaderExtensions />
        {store.selectionStore.headerLoading.value ? (
          <div
            class="header-controls-row"
            role="status"
            aria-label="Loading session controls"
            aria-busy="true"
          />
        ) : (
          <div class="header-controls-row">
            <div class="header-stats" id="headerStats">
              <RuntimePicker />
            </div>
            <ActivityMeter />
            <ContextMeter />
            <div class="header-context-actions">
              {resumableShell && session && (
                <button
                  type="button"
                  class={`header-action shell-return shell-return-${store.shellStore.status.value}`}
                  aria-label="Return to shell"
                  title="Return to shell"
                  onClick={() => store.shellStore.show(session.id)}
                >
                  <span class="shell-return-dot" aria-hidden="true" />
                  <Icon class="shell-return-icon" name="terminal" />
                  <span class="shell-return-label">Shell</span>
                </button>
              )}
              {currentPlan && (
                <button
                  class={`header-action plan-toggle ${currentPlanSummary.complete ? 'complete' : ''}`}
                  id="planToggleBtn"
                  type="button"
                  aria-expanded={store.planVisible.value}
                  aria-controls="planSurface"
                  aria-label={`${store.planVisible.value ? 'Close' : 'Open'} current plan. ${planStatus}`}
                  title={planStatus}
                  onClick={() => {
                    if (store.planVisible.value) store.closePlan();
                    else store.openPlan();
                  }}
                >
                  {currentPlanSummary.complete ? (
                    <Icon class="plan-toggle-check" name="check" />
                  ) : (
                    <>
                      <span class="plan-toggle-word">Plan</span>
                      <span class="plan-toggle-progress">
                        {currentPlanSummary.position}/{currentPlanSummary.total}
                      </span>
                    </>
                  )}
                </button>
              )}
            </div>
            {showDiff && (
              <button
                class={`icon-btn diff-toggle header-action ${store.diff.value.open ? 'active' : ''}`}
                id="diffToggleBtn"
                type="button"
                aria-label={`Toggle file changes: ${diffTitle}`}
                aria-expanded={store.diff.value.open}
                aria-controls="diffSidebar"
                title={diffTitle}
                onClick={() => void store.toggleDiff()}
              >
                <span class={`diff-toggle-badge ${!diffAdds && !diffDels ? 'no-stats' : ''}`}>
                  <span class="diff-toggle-file-count">
                    <span class="diff-toggle-file-icon" aria-hidden="true" />
                  </span>
                  {!store.diff.value.open && (
                    <>
                      {diffAdds > 0 && <span class="diff-toggle-stat-add">+{diffAdds}</span>}
                      {diffDels > 0 && <span class="diff-toggle-stat-del">−{diffDels}</span>}
                    </>
                  )}
                </span>
              </button>
            )}
          </div>
        )}
      </div>
    </header>
  );
}
