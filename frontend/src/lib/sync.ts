import { useSyncExternalStore } from "react";
import { GitHubService, SyncMode, SyncState, type Account, type RemoteWorkspace, type Sync, type WorkspaceStatus } from "@/lib/api";

// Session-wide GitHub sync state, shared by Home, the workspace sidebar, and
// Settings so workspace status events update all views with zero extra RPCs.

export type SyncStore = {
  account: Account | null;
  statuses: Partial<Record<string, WorkspaceStatus>>;
  remotes: RemoteWorkspace[];
};

/** Returns the shared GitHub sync store. */
export function useSync(): SyncStore {
  return useSyncExternalStore(subscribe, () => store);
}

/** Reports whether the learner is signed in to GitHub with sync enabled. */
export function isSyncActive(account: Account | null): boolean {
  return !!account?.user && !account.problem && account.mode !== SyncMode.SyncOff;
}

/** Loads the cached account, local statuses, and (when active) remote workspaces. */
export async function loadSync(): Promise<Account> {
  const myLoad = ++loadSeq;
  const startedAt = ++eventClock;
  const account = await GitHubService.Account();
  if (myLoad !== loadSeq) return account;
  if (!isSyncActive(account)) {
    update({ account, statuses: {}, remotes: [] });
    return account;
  }
  const [statuses, remotes] = await Promise.all([
    GitHubService.Statuses().catch(() => store.statuses),
    GitHubService.RemoteWorkspaces().catch(() => store.remotes),
  ]);
  if (myLoad !== loadSeq) return account;

  // Preserve any workspace status events that arrived while loadSync was in flight.
  const merged: Partial<Record<string, WorkspaceStatus>> = { ...(statuses ?? {}) };
  for (const [wsId, seq] of workspaceEventSeq) {
    if (seq > startedAt) {
      if (store.statuses[wsId]) {
        merged[wsId] = store.statuses[wsId];
      } else {
        delete merged[wsId];
      }
    }
  }
  update({
    account,
    statuses: merged,
    remotes: remotes ?? [],
  });
  return account;
}

/** Refreshes the list of remote workspaces not yet on this computer. */
export async function refreshRemotes(): Promise<void> {
  if (!isSyncActive(store.account)) return;
  const myLoad = loadSeq;
  const remotes = await GitHubService.RemoteWorkspaces().catch(() => null);
  if (remotes !== null && myLoad === loadSeq && isSyncActive(store.account)) {
    update({ ...store, remotes });
  }
}

/** Updates the cached account immediately after sign-in or sign-out. */
export function setSyncAccount(account: Account) {
  update({
    account,
    statuses: isSyncActive(account) ? store.statuses : {},
    remotes: isSyncActive(account) ? store.remotes : [],
  });
}

/** Applies a backend sync:changed event without triggering a refetch storm. */
export function applySyncEvent(ev: Sync) {
  if (!ev.workspace) {
    loadSync().catch(() => {});
    return;
  }
  const wsId = ev.workspace;
  workspaceEventSeq.set(wsId, ++eventClock);
  if (ev.deleted) {
    const nextStatuses = { ...store.statuses };
    delete nextStatuses[wsId];
    update({ ...store, statuses: nextStatuses });
    refreshRemotes().catch(() => {});
    return;
  }
  const nextStatus: WorkspaceStatus = {
    workspaceId: wsId,
    state: (ev.state as SyncState) || SyncState.StateLocal,
    repoUrl: ev.repoUrl,
    lastSyncedAt: ev.lastSyncedAt,
    error: ev.error,
    conflicts: ev.conflicts ?? [],
  };
  const nextRemotes = nextStatus.state === SyncState.StateSynced ? store.remotes.filter((r) => r.workspaceId !== wsId) : store.remotes;
  update({
    ...store,
    statuses: { ...store.statuses, [wsId]: nextStatus },
    remotes: nextRemotes,
  });
}

/** Resets module state between Vitest cases. */
export function resetSyncStoreForTest() {
  store = { account: null, statuses: {}, remotes: [] };
  loadSeq = 0;
  eventClock = 0;
  workspaceEventSeq.clear();
  listeners.forEach((l) => l());
}

let store: SyncStore = { account: null, statuses: {}, remotes: [] };
let loadSeq = 0;
let eventClock = 0;
const workspaceEventSeq = new Map<string, number>();
const listeners = new Set<() => void>();

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

function update(next: SyncStore) {
  store = next;
  listeners.forEach((l) => l());
}
