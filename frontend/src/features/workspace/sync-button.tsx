import { useCallback, useEffect, useState } from "react";
import { Browser } from "@wailsio/runtime";
import { AppEvents, ConflictChoice, GitHubService, SyncMode, SyncState, errorText, useEvent, type Account, type WorkspaceStatus } from "@/lib/api";
import { useSettings } from "@/features/settings/use-settings";
import { ErrorText } from "@/components/error-text";
import { Button } from "@/components/ui/button";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Spinner } from "@/components/ui/spinner";
import { cn } from "@/lib/utils";
import { CloudIcon, CloudOffIcon, ExternalLinkIcon, RefreshCwIcon, TriangleAlertIcon } from "lucide-react";

/**
 * Compact GitHub sync control for the workspace sidebar footer.
 * Shows current sync status, lets the learner opt a workspace into sync,
 * trigger an immediate sync, unlink, or resolve a merge conflict.
 */
export function WorkspaceSyncControl({ wsId }: { wsId: string }) {
  const { openSettings } = useSettings();
  const [account, setAccount] = useState<Account | null>(null);
  const [status, setStatus] = useState<WorkspaceStatus | null>(null);
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const load = useCallback(() => {
    GitHubService.Account()
      .then(setAccount)
      .catch(() => {});
    GitHubService.WorkspaceStatus(wsId)
      .then(setStatus)
      .catch(() => {});
  }, [wsId]);

  useEffect(() => {
    load();
  }, [load]);

  useEvent(AppEvents.SyncChanged, ({ workspace }) => {
    if (!workspace || workspace === wsId) load();
  });

  if (!account) return null;

  async function run(work: () => Promise<unknown>): Promise<boolean> {
    setBusy(true);
    setError("");
    try {
      await work();
      load();
      return true;
    } catch (e) {
      setError(errorText(e));
      return false;
    } finally {
      setBusy(false);
    }
  }

  const signedIn = !!account.user && !account.problem && account.mode !== SyncMode.SyncOff;
  const state = status?.state ?? SyncState.StateLocal;

  // Not connected or local-only mode: clicking opens Settings -> GitHub Sync.
  if (!signedIn) {
    return (
      <Button
        type="button"
        variant="ghost"
        size="sm"
        className="h-8 gap-1.5 px-2 text-xs text-muted-foreground hover:text-foreground"
        onClick={() => openSettings("sync")}
        title="Set up GitHub sync"
      >
        <CloudOffIcon size={14} />
        <span>Sync</span>
      </Button>
    );
  }

  // Signed in, workspace not yet linked: 1-click opt-in.
  if (state === SyncState.StateLocal) {
    return (
      <Popover open={open} onOpenChange={setOpen}>
        <PopoverTrigger asChild>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            disabled={busy}
            className="h-8 gap-1.5 px-2 text-xs text-muted-foreground hover:text-foreground"
            onClick={(e) => {
              if (!error) {
                e.preventDefault();
                run(() => GitHubService.LinkWorkspace(wsId)).then((ok) => {
                  if (!ok) setOpen(true);
                });
              }
            }}
            title="Sync this workspace to a private GitHub repository"
          >
            {busy ? <Spinner className="size-3.5" /> : <CloudIcon size={14} />}
            <span>{busy ? "Linking…" : "Sync to GitHub"}</span>
          </Button>
        </PopoverTrigger>
        {error && (
          <PopoverContent align="end" side="top" className="w-72">
            <ErrorText error={error} />
            <Button type="button" variant="outline" size="sm" disabled={busy} onClick={() => run(() => GitHubService.LinkWorkspace(wsId))}>
              Try again
            </Button>
          </PopoverContent>
        )}
      </Popover>
    );
  }

  const syncing = busy || state === SyncState.StateSyncing;
  const isConflict = state === SyncState.StateConflict;
  const isError = state === SyncState.StateError;

  const label = syncing ? "Syncing…" : isConflict ? "Sync conflict" : isError ? "Sync failed" : "Synced";

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className={cn("h-8 gap-1.5 px-2 text-xs", isConflict || isError ? "text-fail hover:text-fail" : "text-muted-foreground hover:text-foreground")}
          title={status?.error || label}
        >
          {syncing ? <Spinner className="size-3.5" /> : isConflict || isError ? <TriangleAlertIcon size={14} /> : <CloudIcon size={14} />}
          <span>{label}</span>
        </Button>
      </PopoverTrigger>

      <PopoverContent align="end" side="top" className="w-72 gap-3 p-3">
        <div className="flex flex-col gap-1">
          <div className="flex items-center justify-between gap-2">
            <span className="text-sm font-semibold">{label}</span>
            {status?.lastSyncedAt && !isConflict && <span className="text-xs text-muted-foreground">{formatSyncTime(status.lastSyncedAt)}</span>}
          </div>
          {status?.error && <p className="text-xs whitespace-pre-wrap text-fail">{status.error}</p>}
        </div>

        {isConflict ? (
          <div className="flex flex-col gap-2">
            <p className="text-xs text-muted-foreground">This workspace changed on another computer at the same time. Choose which version to keep:</p>
            {(status?.conflicts?.length ?? 0) > 0 && (
              <ul className="max-h-24 overflow-auto rounded bg-muted px-2 py-1.5 font-mono text-[11px] text-soft-foreground">
                {status?.conflicts?.map((f) => (
                  <li key={f} className="truncate" title={f}>
                    {f}
                  </li>
                ))}
              </ul>
            )}
            <div className="flex flex-col gap-1.5">
              <Button
                type="button"
                size="sm"
                disabled={busy}
                onClick={() => run(() => GitHubService.ResolveConflict(wsId, ConflictChoice.ConflictKeepLocal)).then(() => setOpen(false))}
              >
                Keep this computer
              </Button>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={busy}
                onClick={() => run(() => GitHubService.ResolveConflict(wsId, ConflictChoice.ConflictUseRemote)).then(() => setOpen(false))}
              >
                Use GitHub version
              </Button>
            </div>
          </div>
        ) : (
          <div className="flex flex-col gap-1">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="justify-start gap-2"
              disabled={syncing}
              onClick={() => run(() => GitHubService.SyncWorkspace(wsId))}
            >
              <RefreshCwIcon size={14} />
              Sync now
            </Button>
            {status?.repoUrl && (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="justify-start gap-2"
                onClick={() => {
                  if (status.repoUrl) Browser.OpenURL(status.repoUrl);
                  setOpen(false);
                }}
              >
                <ExternalLinkIcon size={14} />
                Open on GitHub
              </Button>
            )}
            {account.mode === SyncMode.SyncAll ? (
              <p className="px-2 pt-1 text-xs text-muted-foreground">
                All workspaces sync automatically.{" "}
                <button
                  type="button"
                  className="underline hover:text-foreground"
                  onClick={() => {
                    setOpen(false);
                    openSettings("sync");
                  }}
                >
                  Change mode
                </button>
              </p>
            ) : (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="justify-start gap-2 text-muted-foreground hover:text-fail"
                disabled={syncing}
                onClick={() => run(() => GitHubService.UnlinkWorkspace(wsId)).then(() => setOpen(false))}
              >
                <CloudOffIcon size={14} />
                Stop syncing
              </Button>
            )}
          </div>
        )}

        <ErrorText error={error} />
      </PopoverContent>
    </Popover>
  );
}

function formatSyncTime(iso: string): string {
  const date = new Date(iso);
  if (!Number.isFinite(date.getTime())) return "";
  return date.toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" });
}
