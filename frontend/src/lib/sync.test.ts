// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from "vitest";
import { SyncMode, SyncState, type Account, type RemoteWorkspace, type WorkspaceStatus } from "@/lib/api";

const mockGitHub = vi.hoisted(() => ({
  Account: vi.fn<() => Promise<Account>>(),
  Statuses: vi.fn<() => Promise<Record<string, WorkspaceStatus>>>(),
  RemoteWorkspaces: vi.fn<() => Promise<RemoteWorkspace[]>>(),
}));

vi.mock("@/lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api")>();
  return {
    ...actual,
    GitHubService: {
      ...actual.GitHubService,
      Account: mockGitHub.Account,
      Statuses: mockGitHub.Statuses,
      RemoteWorkspaces: mockGitHub.RemoteWorkspaces,
    },
  };
});

import { applySyncEvent, isSyncActive, loadSync, resetSyncStoreForTest, setSyncAccount, useSync } from "@/lib/sync";
import { act, renderHook } from "@testing-library/react";

const signedInAccount: Account = {
  configured: true,
  gitInstalled: true,
  user: "octocat",
  mode: SyncMode.SyncSelected,
};

describe("lib/sync", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    resetSyncStoreForTest();
  });

  it("reports active sync only when signed in without problems and mode is not off", () => {
    expect(isSyncActive(null)).toBe(false);
    expect(isSyncActive({ ...signedInAccount, mode: SyncMode.SyncOff })).toBe(false);
    expect(isSyncActive({ ...signedInAccount, problem: "expired" })).toBe(false);
    expect(isSyncActive(signedInAccount)).toBe(true);
  });

  it("applies workspace sync events, filters downloaded remotes, and handles deletes", async () => {
    const remote: RemoteWorkspace = {
      repo: "octocat/tutortop-learn-go",
      workspaceId: "learn-go",
      title: "Learn Go",
      updatedAt: "2026-01-01T00:00:00Z",
    };
    mockGitHub.Account.mockResolvedValue(signedInAccount);
    mockGitHub.Statuses.mockResolvedValue({});
    mockGitHub.RemoteWorkspaces.mockResolvedValue([remote]);

    await loadSync();
    const { result } = renderHook(() => useSync());
    expect(result.current.remotes).toEqual([remote]);

    act(() => {
      applySyncEvent({
        workspace: "learn-go",
        state: SyncState.StateSynced,
        repoUrl: "https://github.com/octocat/tutortop-learn-go",
        conflicts: [],
      });
    });
    expect(result.current.statuses["learn-go"]?.state).toBe(SyncState.StateSynced);
    expect(result.current.remotes).toEqual([]);

    mockGitHub.RemoteWorkspaces.mockResolvedValue([remote]);
    act(() => {
      applySyncEvent({ workspace: "learn-go", deleted: true });
    });
    expect(result.current.statuses["learn-go"]).toBeUndefined();
  });

  it("preserves newer live workspace events when an older loadSync finishes later", async () => {
    let resolveStatuses!: (v: Record<string, WorkspaceStatus>) => void;
    mockGitHub.Account.mockResolvedValue(signedInAccount);
    mockGitHub.Statuses.mockReturnValue(
      new Promise((resolve) => {
        resolveStatuses = resolve;
      }),
    );
    mockGitHub.RemoteWorkspaces.mockResolvedValue([]);

    setSyncAccount(signedInAccount);
    const pendingLoad = loadSync();

    // A live conflict event arrives while loadSync() is still in flight.
    applySyncEvent({
      workspace: "learn-rust",
      state: SyncState.StateConflict,
      conflicts: ["NOTES.md"],
    });

    // Now the older Statuses() snapshot resolves with StateSyncing.
    resolveStatuses({
      "learn-rust": {
        workspaceId: "learn-rust",
        state: SyncState.StateSyncing,
        conflicts: [],
      },
    });
    await pendingLoad;

    const { result } = renderHook(() => useSync());
    expect(result.current.statuses["learn-rust"]?.state).toBe(SyncState.StateConflict);
    expect(result.current.statuses["learn-rust"]?.conflicts).toEqual(["NOTES.md"]);
  });
});
