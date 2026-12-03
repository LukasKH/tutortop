import { SettingRow } from "@/features/settings/settings-dialog";
import type { DeviceSignIn } from "@/features/settings/use-device-sign-in";
import { Button } from "@/components/ui/button";

/** The signed-out row: a button to sign in, then the one-time code to paste on GitHub. */
export function DeviceSignInRow({ flow, disabled }: { flow: DeviceSignIn; disabled: boolean }) {
  const { code, signIn, finishSignIn } = flow;
  if (code) {
    return (
      <SettingRow text={`One-time code: ${code.userCode}`}>
        <Button type="button" variant="ghost" disabled={disabled} onClick={() => finishSignIn(code)}>
          Copy code and open GitHub
        </Button>
      </SettingRow>
    );
  }
  return (
    <SettingRow text="Not signed in">
      <Button type="button" variant="ghost" disabled={disabled} onClick={signIn}>
        Sign in with GitHub
      </Button>
    </SettingRow>
  );
}
