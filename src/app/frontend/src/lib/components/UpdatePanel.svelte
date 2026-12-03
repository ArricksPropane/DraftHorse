<!--
  UpdatePanel — in-app update panel (Phase 11-03, D-02/D-07/D-08).

  Design:
  - Opened from UpdateBanner "View update" action in the root shell.
  - Exposes BOTH required links (D-02):
    1. GitHub release page (human-readable release notes)
    2. Stable installer URL (direct download of DraftHorse-setup.exe)
    Both route through Wails' BrowserOpenURL — we must NOT use plain
    <a href> because WebView2 would open the URL inside the app window
    rather than the user's system browser.
  - Shows current version and last checked timestamp (D-07).
  - Includes exactly one "update checks are off by default" callout
    (D-08; ARRICKS-06 flipped the default to off, ARRICKS-31 fixed this
    copy, which still said "enabled"). This is the only place that callout appears in the UI so
    the frontend does not accidentally render it in multiple spots.
  - Manual "Check for updates now" action (D-06 tie-in) forwards to the
    lib/settings.ts wrapper that hides Wails' context auto-injection.
  - Modal presentation over a backdrop, matching PreAuthModal's pattern
    so the panel is dismissible with Close and does not require a
    dedicated route/settings page (phase D-05 keeps it lightweight).
  - D-04 silent-failure rule: the manual check wrapper swallows errors;
    we never render a red "check failed" state from the UI.
  - ARRICKS-33: when the build pins the signing certificate
    (canInstallUpdate), the primary action is "Install update": the Go side
    downloads, verifies the hash + pinned Authenticode signature, and starts
    the installer through the Windows administrator prompt. Click-only;
    nothing installs in the background. A failure is shown inline, with the
    download link kept as the fallback.
-->
<script lang="ts">
  import { BrowserOpenURL } from '../../../wailsjs/runtime/runtime';
  import {
    checkForUpdatesNow,
    canInstallUpdate,
    installUpdate,
    type UpdateState,
  } from '../settings';

  interface Props {
    update: UpdateState;
    onClose: () => void;
  }
  // Note: the prop is named `update` (not `state`) because Svelte 5 runes
  // mode treats `state` as a reserved identifier in reactive contexts; a
  // prop destructured as `state` collides with the `$state` rune and the
  // compiler raises `store_invalid_shape` at runtime.
  let { update, onClose }: Props = $props();

  let checking = $state(false);
  let canInstall = $state(false);
  let installing = $state(false);
  let installStarted = $state(false);
  let installError = $state('');

  $effect(() => {
    canInstallUpdate().then((v) => (canInstall = v));
  });

  async function handleInstall() {
    if (installing) return;
    installing = true;
    installError = '';
    try {
      const reason = await installUpdate();
      if (reason) installError = reason;
      else installStarted = true;
    } finally {
      installing = false;
    }
  }

  /** Render the last-checked timestamp in a user-friendly form. */
  const lastCheckedLabel = $derived(formatLastChecked(update.lastCheckedAt));

  function formatLastChecked(iso: string): string {
    if (!iso) return 'never';
    try {
      const d = new Date(iso);
      if (Number.isNaN(d.getTime())) return iso;
      return d.toLocaleString();
    } catch {
      return iso;
    }
  }

  function openReleasePage() {
    if (update.latestReleaseUrl) BrowserOpenURL(update.latestReleaseUrl);
  }

  function openInstaller() {
    if (update.installerUrl) BrowserOpenURL(update.installerUrl);
  }

  async function handleCheckNow() {
    if (checking) return;
    checking = true;
    try {
      // D-04: wrapper already swallows failures; backend logs them.
      await checkForUpdatesNow();
    } finally {
      checking = false;
    }
  }
</script>

<div class="backdrop" role="dialog" aria-modal="true" aria-labelledby="update-panel-title">
  <div class="panel">
    <header>
      <h2 id="update-panel-title">
        {#if update.updateAvailable}
          Update available
        {:else}
          DraftHorse is up to date
        {/if}
      </h2>
      <button type="button" class="close" aria-label="Close" onclick={onClose}>×</button>
    </header>

    <section class="body">
      {#if update.updateAvailable}
        <p class="lede">
          A newer release is available:
          <strong>DraftHorse {update.latestVersion}</strong>.
        </p>
        {#if canInstall}
          <p>
            Install it now: DraftHorse downloads the signed installer, checks it
            really comes from Arrick's Propane, and Windows asks for administrator
            approval. DraftHorse closes and reopens itself when it's done.
          </p>
        {:else}
          <p>
            Download and run the installer manually to update. DraftHorse does not
            install updates by itself.
          </p>
        {/if}
        {#if installStarted}
          <p class="install-status" role="status">
            Installer started. DraftHorse will close and reopen in a moment.
          </p>
        {/if}
        {#if installError}
          <p class="install-error" role="alert">
            Update not installed: {installError}.
          </p>
        {/if}
        <div class="actions">
          {#if canInstall}
            <button
              type="button"
              class="primary link"
              onclick={handleInstall}
              disabled={installing || installStarted}
            >
              {installing ? 'Downloading and checking…' : 'Install update'}
            </button>
          {/if}
          <button
            type="button"
            class={canInstall ? 'secondary link' : 'primary link'}
            onclick={openInstaller}
          >
            Download installer (DraftHorse-setup.exe)
          </button>
          <button
            type="button"
            class="secondary link"
            onclick={openReleasePage}
          >
            Release notes
          </button>
        </div>
      {:else}
        <p class="lede">
          You're running the latest release.
        </p>
      {/if}

      <dl class="status">
        <dt>Current version</dt>
        <dd>{update.currentVersion || 'unknown'}</dd>
        <dt>Last checked</dt>
        <dd>{lastCheckedLabel}</dd>
      </dl>

      <p class="default-note">
        Automatic update checks are <strong>off by default</strong>.
        Turn them on from the tray menu with "Automatically check for updates".
      </p>

      <div class="manual">
        <button
          type="button"
          class="check"
          onclick={handleCheckNow}
          disabled={checking}
        >
          {checking ? 'Checking…' : 'Check for updates now'}
        </button>
      </div>
    </section>
  </div>
</div>

<style>
  .backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.5);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 90;
  }
  .panel {
    background: white;
    border-radius: 8px;
    max-width: 32rem;
    width: calc(100% - 2rem);
    box-shadow: 0 10px 30px rgba(0, 0, 0, 0.3);
    overflow: hidden;
  }
  header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 0.75rem 1rem;
    border-bottom: 1px solid var(--c-border);
  }
  header h2 {
    margin: 0;
    font-size: 1.05rem;
  }
  .close {
    background: transparent;
    border: 0;
    font-size: 1.5rem;
    line-height: 1;
    cursor: pointer;
    color: var(--c-text);
    padding: 0 0.25rem;
  }
  .body {
    padding: 1rem;
  }
  .lede {
    margin-top: 0;
  }
  .actions {
    display: flex;
    flex-wrap: wrap;
    gap: 0.5rem;
    margin: 0.5rem 0 1rem;
  }
  .link {
    padding: 0.5rem 0.85rem;
    border-radius: 4px;
    border: 0;
    cursor: pointer;
    font-size: 0.9rem;
  }
  .primary {
    background: var(--c-accent);
    color: white;
  }
  .secondary {
    background: #eee;
    color: var(--c-text);
  }
  .link:disabled {
    opacity: 0.6;
    cursor: default;
  }
  .install-status {
    font-size: 0.9rem;
    color: #1d6b2f;
  }
  .install-error {
    font-size: 0.9rem;
    color: #a12020;
  }
  .status {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 0.25rem 1rem;
    margin: 0.75rem 0 1rem;
    font-size: 0.9rem;
  }
  .status dt {
    font-weight: 600;
    color: #555;
  }
  .status dd {
    margin: 0;
  }
  .default-note {
    font-size: 0.85rem;
    color: #555;
    border-left: 3px solid var(--c-accent);
    padding: 0.25rem 0.75rem;
    background: #f7f9fc;
    border-radius: 2px;
  }
  .manual {
    display: flex;
    justify-content: flex-end;
    margin-top: 0.75rem;
  }
  .check {
    background: transparent;
    border: 1px solid var(--c-border);
    padding: 0.4rem 0.85rem;
    border-radius: 4px;
    cursor: pointer;
    font-size: 0.9rem;
  }
  .check:disabled {
    opacity: 0.6;
    cursor: default;
  }
</style>
