import { useState } from "react";
import { Clipboard } from "@wailsio/runtime";
import { errorText, type DeviceCode } from "@/lib/api";

/** A Go service that signs in to GitHub with OAuth Device Flow, leaving state T. */
export type DeviceSignInService<T> = {
  signIn: () => Promise<DeviceCode>;
  finishSignIn: () => Promise<T>;
  signOut: () => Promise<void>;
  /** Reads T again, after signing out or when someone is signed in already. */
  load: () => Promise<T>;
};

/** The part of useDeviceSignIn that DeviceSignInRow renders. */
export type DeviceSignIn = Pick<ReturnType<typeof useDeviceSignIn>, "code" | "signIn" | "finishSignIn">;

/**
 * GitHub sign-in in two clicks: one gets a one-time code, the next copies it
 * and opens GitHub to paste it. step() runs any other action the same way,
 * showing what it's doing in busy and handing the state it leaves to apply.
 */
export function useDeviceSignIn<T>(service: DeviceSignInService<T>, apply: (next: T) => void) {
  const [code, setCode] = useState<DeviceCode | null>(null);
  const [busy, setBusy] = useState(""); // what's going on, while a step runs
  const [error, setError] = useState("");

  async function step(doing: string, work: () => Promise<T | null>) {
    setBusy(doing);
    setError("");
    try {
      const next = await work();
      if (next) apply(next);
    } catch (e) {
      setError(errorText(e));
    } finally {
      setBusy("");
    }
  }

  const signIn = () =>
    step("Starting sign-in…", async () => {
      const c = await service.signIn();
      if (!c.userCode) return service.load(); // signed in already, e.g. in another editor
      setCode(c);
      return null;
    });

  // The service opens GitHub's page; the code is on the clipboard to paste there.
  // The address is shown too, for when no browser opens (server mode).
  const finishSignIn = ({ userCode, verificationUri }: DeviceCode) =>
    step(`Waiting for you to paste the code ${userCode} at ${verificationUri?.replace(/^https?:\/\//, "") || "GitHub"}…`, async () => {
      // Best-effort: the code stays visible on screen if clipboard access fails.
      await Clipboard.SetText(userCode).catch(() => {});
      try {
        return await service.finishSignIn();
      } finally {
        setCode(null);
      }
    });

  const signOut = () =>
    step("Signing out…", async () => {
      await service.signOut();
      return service.load();
    });

  return { code, busy, error, setError, step, signIn, finishSignIn, signOut };
}
