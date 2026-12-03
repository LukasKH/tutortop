import { useEffect, useState, type ReactNode } from "react";
import { Clipboard } from "@wailsio/runtime";
import { AppEvents, GitHubService, SyncMode, errorText, useEvent, type Account, type DeviceCode } from "@/lib/api";
import { ErrorText } from "@/components/error-text";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Spinner } from "@/components/ui/spinner";

type Props = {
  mode: SyncMode;
  onChangeMode: (mode: SyncMode) => Promise<void>;
};

const MODE_OPTIONS: { value: SyncMode; label: string; detail: string }[] = [
  {
    value: SyncMode.SyncAll,
    label: "Sync all workspaces automatically",
    detail: "Creates private GitHub repositories for local workspaces and downloads remote ones automatically.",
  },
  {
    value: SyncMode.SyncSelected,
    label: "Sync selected workspaces",
    detail: "Choose which workspaces to sync from the workspace sidebar, and download remote ones from Home.",
  },
  {
    value: SyncMode.SyncOff,
    label: "Local only",
    detail: "Keep workspaces on this computer without syncing to GitHub.",
  },
];

/**
 * GitHub workspace sync in Settings: OAuth Device Flow sign-in and the three
 * sync modes (All workspaces, Selected workspaces, Local only).
 */
export function SyncSetting({ mode, onChangeMode }: Props) {
  const [account, setAccount] = useState<Account | null>(null);
  const [code, setCode] = useState<DeviceCode | null>(null);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");

  useEffect(() => {
    GitHubService.Account()
      .then(setAccount)
      .catch((e) => setError(errorText(e)));
  }, []);

  useEvent(AppEvents.SyncChanged, ({ workspace }) => {
    if (workspace) return;
    GitHubService.Account()
      .then(setAccount)
      .catch(() => {});
  });

  async function step(doing: string, work: () => Promise<Account | null>) {
    setBusy(doing);
    setError("");
    try {
      const next = await work();
      if (next) setAccount(next);
    } catch (e) {
      setError(errorText(e));
    } finally {
      setBusy("");
    }
  }

  const startSignIn = () =>
    step("Starting sign-in…", async () => {
      const c = await GitHubService.SignIn();
      setCode(c);
      return null;
    });

  const finishSignIn = ({ userCode, verificationUri }: DeviceCode) =>
    step(`Waiting for you to paste ${userCode} at ${verificationUri?.replace(/^https?:\/\//, "") || "GitHub"}…`, async () => {
      await Clipboard.SetText(userCode).catch(() => {});
      try {
        const next = await GitHubService.FinishSignIn();
        // Keep Settings state in sync with the default mode chosen on sign-in.
        if (next.mode !== mode) await onChangeMode(next.mode);
        return next;
      } finally {
        setCode(null);
      }
    });

  const signOut = () =>
    step("Signing out…", async () => {
      await GitHubService.SignOut();
      await onChangeMode(SyncMode.SyncOff);
      return GitHubService.Account();
    });

  const syncNow = () =>
    step("Syncing workspaces…", async () => {
      await GitHubService.SyncAll();
      return GitHubService.Account();
    });

  async function pickMode(next: SyncMode) {
    setError("");
    try {
      await onChangeMode(next);
      setAccount((cur) => (cur ? { ...cur, mode: next } : cur));
      if (next === SyncMode.SyncAll && account?.user) {
        GitHubService.SyncAll().catch((e) => setError(errorText(e)));
      }
    } catch (e) {
      setError(errorText(e));
    }
  }

  const signedIn = !!account?.user && !account.problem;

  return (
    <div className="flex min-w-0 flex-col gap-[18px]">
      <div className={FIELD}>
        <span className={FIELD_LABEL}>GitHub account</span>
        {!account ? (
          <p className="text-muted-foreground">Loading…</p>
        ) : !account.gitInstalled ? (
          <p className="text-sm text-fail">Git isn't installed on this computer. Install Git to sync workspaces to GitHub.</p>
        ) : !account.configured ? (
          <p className="text-sm text-muted-foreground">
            GitHub OAuth isn't configured in this build. Set <code>TUTORTOP_GITHUB_CLIENT_ID</code> to a GitHub OAuth App client ID with Device Flow enabled.
          </p>
        ) : code ? (
          <SettingRow text={`One-time code: ${code.userCode}`}>
            <Button type="button" variant="ghost" disabled={!!busy} onClick={() => finishSignIn(code)}>
              Copy code and open GitHub
            </Button>
          </SettingRow>
        ) : !account.user ? (
          <SettingRow text="Not signed in">
            <Button type="button" variant="ghost" disabled={!!busy} onClick={startSignIn}>
              Sign in with GitHub
            </Button>
          </SettingRow>
        ) : (
          <>
            <SettingRow text={`Signed in as ${account.user}`}>
              {mode !== SyncMode.SyncOff && (
                <Button type="button" variant="ghost" disabled={!!busy} onClick={syncNow}>
                  Sync now
                </Button>
              )}
              <Button type="button" variant="ghost" disabled={!!busy} onClick={signOut}>
                Sign out
              </Button>
            </SettingRow>
            {account.problem && (
              <SettingRow text={<span className="text-fail">{account.problem}</span>}>
                <Button type="button" variant="ghost" disabled={!!busy} onClick={startSignIn}>
                  Sign in again
                </Button>
              </SettingRow>
            )}
          </>
        )}
        {busy && (
          <p className="flex items-center gap-2 text-sm text-muted-foreground">
            <Spinner />
            {busy}
          </p>
        )}
        <ErrorText error={error} />
      </div>

      <div className={FIELD}>
        <span className={FIELD_LABEL}>Sync mode</span>
        <RadioGroup
          value={signedIn ? mode : SyncMode.SyncOff}
          onValueChange={(v) => pickMode(v as SyncMode)}
          disabled={!signedIn || !!busy}
          className="gap-3 pt-1"
        >
          {MODE_OPTIONS.map((opt) => (
            <Label key={opt.value} className="cursor-pointer items-start gap-2.5 text-base leading-normal font-normal text-foreground">
              <RadioGroupItem value={opt.value} className="mt-1" />
              <span className="flex min-w-0 flex-col gap-0.5">
                <span className="text-sm font-medium">{opt.label}</span>
                <span className="text-xs text-muted-foreground">{opt.detail}</span>
              </span>
            </Label>
          ))}
        </RadioGroup>
        {!signedIn && account?.configured && account?.gitInstalled && (
          <p className={FIELD_NOTE}>Sign in with GitHub above to enable automatic or per-workspace sync.</p>
        )}
      </div>

      <p className={FIELD_NOTE}>
        Synced workspaces are stored in private repositories named <code>tutortop-&lt;workspace&gt;</code> on your GitHub account. Progress syncs automatically
        on startup, after milestones or inactivity, and in the background when you close Tutortop. Deleting a local workspace leaves its GitHub repository
        intact.
      </p>
    </div>
  );
}

function SettingRow({ text, children }: { text: ReactNode; children: ReactNode }) {
  return (
    <div className="flex min-w-0 items-center justify-between gap-2 text-sm text-soft-foreground">
      <span className="min-w-0">{text}</span>
      <span className="flex flex-none gap-1">{children}</span>
    </div>
  );
}

const FIELD = "flex min-w-0 flex-col gap-1.5";
const FIELD_LABEL = "text-sm text-muted-foreground";
const FIELD_NOTE = "text-xs text-muted-foreground";
