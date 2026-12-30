import type { RefObject } from 'preact';
import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks';
import { useStore } from '../app/context';
import { compactModelLabel, speedTierName, type SpeedTier } from '../domain/runtime';
import { observePopoverPosition, positionPopover } from '../platform/browser';
import { containPopoverScroll } from '../platform/popover-scroll';
import type { AppStore } from '../stores/app-store';
import { reportExtensionError } from '../stores/extension-projects';
import { extensionRuntime } from '../stores/extension-runtime';
import type { RuntimePickerMount } from '../stores/extension-runtime-api';
import { Icon } from './Icon';
import { RuntimeSpeedControl } from './RuntimeSpeedControl';
import { SelectControl } from './SelectControl';

export interface RuntimeSettingsProps {
  id: string;
  trigger: RefObject<HTMLButtonElement | null>;
  pointerOpened: boolean;
  providerID: string;
  /** Empty while the model is not in the loaded catalog. */
  modelID: string;
  efforts: string[];
  tiers: SpeedTier[];
  speedTier: string;
  fixedTier: boolean;
  onClose: () => void;
}

function activeRuntimePicker(store: AppStore): RuntimePickerMount | null {
  if (extensionRuntime.safeMode.peek()) return null;
  const mounts = store.extensionProjects.peek()?.runtime.pickerMounts.peek();
  if (!mounts?.length) return null;
  const loaded = extensionRuntime.loaded.peek();
  for (let i = mounts.length - 1; i >= 0; i -= 1) {
    if (loaded.includes(mounts[i].extension)) return mounts[i];
  }
  return null;
}

function isOutsideDialog(
  dialog: HTMLDialogElement,
  event: { target: EventTarget | null; clientX: number; clientY: number },
): boolean {
  if (event.target !== dialog) return false;
  const rect = dialog.getBoundingClientRect();
  if (rect.width === 0 && rect.height === 0) return true;
  return (
    event.clientX < rect.left ||
    event.clientX > rect.right ||
    event.clientY < rect.top ||
    event.clientY > rect.bottom
  );
}

function RuntimePickerSlotView({
  mount,
  onFallback,
}: {
  mount: RuntimePickerMount;
  onFallback: () => void;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const fallbackRef = useRef(onFallback);
  fallbackRef.current = onFallback;

  useLayoutEffect(() => {
    const element = ref.current;
    if (!element) return;
    let active = true;
    let fellBack = false;
    let cleanup: (() => void) | undefined;

    const runCleanup = () => {
      const fn = cleanup;
      cleanup = undefined;
      if (typeof fn !== 'function') return;
      try {
        fn();
      } catch (error) {
        reportExtensionError(mount.extension, error);
      }
    };

    const showDefault = () => {
      if (!active || fellBack) return;
      fellBack = true;
      fallbackRef.current();
    };

    try {
      const result = mount.render({ element, showDefault });
      if (typeof result === 'function') cleanup = result;
      const hasContent = element.childElementCount > 0 || Boolean(element.textContent?.trim());
      if (fellBack || !hasContent) {
        runCleanup();
        element.replaceChildren();
        if (!fellBack) {
          fellBack = true;
          fallbackRef.current();
        }
      }
    } catch (error) {
      element.replaceChildren();
      reportExtensionError(mount.extension, error);
      if (!fellBack) {
        fellBack = true;
        fallbackRef.current();
      }
    }

    return () => {
      active = false;
      runCleanup();
      element.replaceChildren();
    };
  }, [mount]);

  return <div ref={ref} class="runtime-picker-extension" data-extension-slot={mount.extension} />;
}

/**
 * Provider, model, effort, speed and MCP servers for the next reply. Loaded
 * when the header's runtime chip is first used.
 */
export function RuntimeSettings({
  id,
  trigger,
  pointerOpened,
  providerID,
  modelID,
  efforts,
  tiers,
  speedTier,
  fixedTier,
  onClose,
}: RuntimeSettingsProps) {
  const store = useStore();
  // Safari draws a focus ring for the scripted initial focus even after a
  // click. Hide it for pointer opens until the user reaches for the keyboard.
  const [hideFocusRing, setHideFocusRing] = useState(pointerOpened);
  const [openingMount] = useState<RuntimePickerMount | null>(() => activeRuntimePicker(store));
  const [showNative, setShowNative] = useState(false);
  const popover = useRef<HTMLDialogElement>(null);
  const initialFocus = useRef<HTMLButtonElement>(null);
  const backdropPointer = useRef<number | null>(null);
  const backdropDismissReady = useRef(false);
  const locked = store.runActive.value || store.sendPending.value || store.sessionCreating.value;
  const session = store.activeSession.value;
  const mcpOwnerId = session?.id || store.composer.runtimeDraftId();
  const pageTools = store.webMCP.available.value && store.webMCPEnabled.value ? 1 : 0;
  const mcpNames =
    store.mcp.value.ownerId === mcpOwnerId ? store.mcp.value.enabled : session?.mcpEnabled || [];
  const mcpCount = pageTools + mcpNames.length;
  const mcpHint = [...mcpNames, ...(pageTools ? ['Page tools'] : [])].join(', ') || 'None enabled';
  const preferredTier = store.runtime.preferredSpeedTier.value;
  const [speedNotice, setSpeedNotice] = useState('');
  const speedModelKey = modelID ? `${providerID}:${modelID}` : '';
  const prevSpeedModel = useRef(speedModelKey);

  const mounts = store.extensionProjects.value?.runtime.pickerMounts.value;
  const useCustomPicker =
    !showNative &&
    openingMount !== null &&
    !extensionRuntime.safeMode.value &&
    extensionRuntime.loaded.value.includes(openingMount.extension) &&
    Boolean(mounts?.some((entry) => entry.key === openingMount.key));
  const prevCustomPicker = useRef(useCustomPicker);

  useEffect(() => {
    if (!speedModelKey || speedModelKey === prevSpeedModel.current) return;
    const changedModel = Boolean(prevSpeedModel.current);
    prevSpeedModel.current = speedModelKey;
    setSpeedNotice(
      changedModel && !fixedTier && preferredTier && preferredTier !== speedTier
        ? `${speedTierName(preferredTier)} isn't available for ${modelID}, so speed fell back to ${speedTierName(speedTier)}.`
        : '',
    );
  }, [preferredTier, fixedTier, modelID, speedModelKey, speedTier]);
  useLayoutEffect(() => {
    if (!trigger.current || !popover.current) return;
    positionPopover(trigger.current, popover.current);
    initialFocus.current?.focus({ preventScroll: true });
    const stopPositioning = observePopoverPosition(trigger.current, popover.current);
    const stopScrollContainment = containPopoverScroll(popover.current);
    return () => {
      stopPositioning();
      stopScrollContainment();
    };
  }, [trigger]);
  useLayoutEffect(() => {
    const switchedToNative = prevCustomPicker.current && !useCustomPicker;
    prevCustomPicker.current = useCustomPicker;
    if (!switchedToNative || !popover.current) return;
    if (trigger.current) positionPopover(trigger.current, popover.current);
    if (!popover.current.contains(document.activeElement)) {
      initialFocus.current?.focus({ preventScroll: true });
    }
  }, [trigger, useCustomPicker]);
  const close = () => {
    const panel = popover.current;
    if (panel && typeof panel.close === 'function') panel.close();
    onClose();
  };
  return (
    <dialog
      ref={popover}
      id={id}
      class="chip-popover chip-popover-runtime"
      aria-label="Runtime settings"
      data-pointer-opened={hideFocusRing || undefined}
      onKeyDown={() => hideFocusRing && setHideFocusRing(false)}
      onCancel={(event) => {
        event.preventDefault();
        close();
      }}
      onPointerDown={(event) => {
        backdropDismissReady.current = false;
        backdropPointer.current =
          event.button === 0 && isOutsideDialog(event.currentTarget, event)
            ? event.pointerId
            : null;
      }}
      onPointerUp={(event) => {
        const startedOutside = backdropPointer.current === event.pointerId;
        backdropPointer.current = null;
        backdropDismissReady.current =
          startedOutside && isOutsideDialog(event.currentTarget, event);
      }}
      onPointerCancel={() => {
        backdropPointer.current = null;
        backdropDismissReady.current = false;
      }}
      onClick={(event) => {
        const ready = backdropDismissReady.current;
        backdropDismissReady.current = false;
        if (ready && isOutsideDialog(event.currentTarget, event)) close();
      }}
    >
      <div class="runtime-popover-header">
        <div class="runtime-popover-heading">
          <div class="runtime-popover-title">Runtime</div>
        </div>
        <button
          ref={initialFocus}
          type="button"
          class="runtime-popover-close close-button"
          aria-label="Close runtime settings"
          autoFocus
          onClick={close}
        >
          <Icon name="close" />
        </button>
      </div>
      <div class="runtime-popover-fields">
        {useCustomPicker ? (
          <RuntimePickerSlotView mount={openingMount} onFallback={() => setShowNative(true)} />
        ) : (
          <>
            <label class="runtime-popover-field">
              <span class="runtime-popover-label">Provider</span>
              <SelectControl
                class="runtime-popover-select"
                aria-label="Provider"
                disabled={locked}
                value={store.selectedProvider.value}
                onChange={(event) => store.setPreference('provider', event.currentTarget.value)}
              >
                <option value="">Auto (server default)</option>
                {store.providers.value.map((entry) => (
                  <option key={entry.id} value={entry.id}>
                    {entry.name}
                    {entry.is_default ? ' (default)' : ''}
                  </option>
                ))}
              </SelectControl>
            </label>
            <label class="runtime-popover-field">
              <span class="runtime-popover-label">Model</span>
              <SelectControl
                class="runtime-popover-select"
                aria-label="Runtime model"
                disabled={locked}
                value={store.selectedModel.value}
                onChange={(event) => store.setPreference('model', event.currentTarget.value)}
              >
                <option value="">Auto (server default)</option>
                {store.models.value.map((entry) => (
                  <option key={entry.id} value={entry.id}>
                    {compactModelLabel(entry.name)}
                  </option>
                ))}
              </SelectControl>
            </label>
            <label class="runtime-popover-field">
              <span class="runtime-popover-label">Effort</span>
              <SelectControl
                class="runtime-popover-select"
                aria-label="Reasoning effort"
                value={
                  efforts.includes(store.selectedEffort.value) ? store.selectedEffort.value : ''
                }
                onChange={(event) => store.setPreference('effort', event.currentTarget.value)}
              >
                {efforts.map((entry) => (
                  <option key={entry || 'auto'} value={entry}>
                    {entry || 'Auto (server default)'}
                  </option>
                ))}
              </SelectControl>
            </label>
            <RuntimeSpeedControl
              id={id}
              tiers={tiers}
              selected={speedTier}
              onSelect={(tier) => {
                setSpeedNotice('');
                store.runtime.setSpeedTier(tier);
              }}
            />
            {speedNotice && (
              <div class="speed-notice" role="status">
                {speedNotice}
              </div>
            )}
          </>
        )}
        <div class="runtime-mcp-row runtime-popover-fast-row">
          <div>
            <div class="runtime-popover-label">MCP servers</div>
            <div class="runtime-popover-fast-hint">{mcpHint}</div>
          </div>
          <button
            type="button"
            class="runtime-mcp-manage"
            aria-label="Manage MCP servers"
            onClick={() => {
              close();
              store.modal.value = 'mcp';
              void store.loadMCP();
            }}
          >
            {mcpCount ? `${mcpCount} enabled` : 'Manage'}
            <Icon name="chevron-right" />
          </button>
        </div>
      </div>
    </dialog>
  );
}
