import { Browser } from "@wailsio/runtime";
import { GitHubService, SyncMode, errorText, type Account } from "@/lib/api";
import { loadSync, setSyncAccount, useSync } from "@/lib/sync";
import { FIELD, FIELD_LABEL, FIELD_NOTE, SettingRow } from "@/features/settings/settings-dialog";
import { useDeviceSignIn, type DeviceSignInService } from "@/features/settings/use-device-sign-in";
import { DeviceSignInRow } from "@/features/settings/device-sign-in-row";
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

const GITHUB_SIGN_IN: DeviceSignInService<Account> = {
  signIn: GitHubService.SignIn,
  finishSignIn: GitHubService.FinishSignIn,
  signOut: GitHubService.SignOut,
  load: loadSync,
};

/**
 * GitHub workspace sync in Settings: OAuth Device Flow sign-in and the three
 * sync modes (All workspaces, Selected workspaces, Local only).
 */
export function SyncSetting({ mode, onChangeMode }: Props) {
  const { account } = useSync();
  const flow = useDeviceSignIn(GITHUB_SIGN_IN, setSyncAccount);
  const { busy, error, setError, step, signIn, signOut } = flow;

  const syncNow = () =>
    step("Syncing workspaces…", async () => {
      await GitHubService.SyncAll();
      return loadSync();
    });

  async function pickMode(next: SyncMode) {
    setError("");
    try {
      await onChangeMode(next);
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
        ) : flow.code || !account.user ? (
          <DeviceSignInRow flow={flow} disabled={!!busy} />
        ) : (
          <>
            <SettingRow text={`Signed in as ${account.user}`}>
              {signedIn && mode !== SyncMode.SyncOff && (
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
                <Button type="button" variant="ghost" disabled={!!busy} onClick={signIn}>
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
            <Label key={opt.value || "off"} className="cursor-pointer items-start gap-2.5 text-base leading-normal font-normal text-foreground">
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
        intact. Signing out removes the token from this computer; you can also revoke Tutortop's access in{" "}
        <button type="button" className="underline hover:text-foreground" onClick={() => Browser.OpenURL("https://github.com/settings/applications")}>
          GitHub Applications
        </button>
        .
      </p>
    </div>
  );
}
