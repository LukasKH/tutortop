import { useEffect, useEffectEvent, useRef, useState } from "react";
import { Status, TaskService, errorText, type Result, type TaskDetail } from "@/lib/api";
import { registerBeforeRestart } from "@/lib/update";

/** A check of the learner's code: the visible tests (run), or all of them (submit). */
export type Run = { result: Result; submit: boolean };

/**
 * The learner's work on a task: it loads the task, saves edits shortly after
 * typing stops (and when the task closes), runs and submits the checks, and
 * resets the code to the starter.
 */
export function useTaskWork(wsId: string, taskId: string) {
  const runKey = `${wsId}/${taskId}`;
  const [detail, setDetail] = useState<TaskDetail | null>(null);
  const [files, setFiles] = useState<Record<string, string>>({});
  const [revision, setRevision] = useState(0);
  const [run, setRun] = useState<Run | null>(lastRuns.get(runKey) ?? null);
  const [running, setRunning] = useState<"run" | "submit" | null>(null);
  const [dirty, setDirty] = useState(false); // edits not yet saved
  const [error, setError] = useState("");

  // filesRef holds the live edits for saving and running tests. files state only
  // changes on load/reset so Monaco stays uncontrolled while typing.
  const filesRef = useRef(files);
  const unsaved = useRef<Record<string, string> | null>(null);
  const saveTimer = useRef<number | undefined>(undefined);
  const inFlight = useRef<Promise<void> | null>(null);
  const runningRef = useRef(false);

  function replaceFiles(work: Record<string, string>) {
    filesRef.current = work;
    setFiles(work);
  }

  function cancelSave() {
    window.clearTimeout(saveTimer.current);
    unsaved.current = null;
  }

  function save(): Promise<void> {
    const pending = unsaved.current;
    if (!pending) return inFlight.current ?? Promise.resolve();
    unsaved.current = null;
    const req = TaskService.SaveWork(wsId, taskId, pending)
      .then(() => {
        if (!unsaved.current) setDirty(false);
      })
      .catch((e) => setError(`Couldn't save: ${errorText(e)}`))
      .finally(() => {
        if (inFlight.current === req) inFlight.current = null;
      });
    inFlight.current = req;
    return req;
  }

  /** The learner changed a file; it saves once they pause. */
  function edit(name: string, value: string) {
    filesRef.current = { ...filesRef.current, [name]: value };
    unsaved.current = filesRef.current;
    setDirty(true);
    window.clearTimeout(saveTimer.current);
    saveTimer.current = window.setTimeout(save, 800);
  }

  /** Runs the visible tests, or all of them on submit. False if a check was already running. */
  async function check(submit: boolean): Promise<boolean> {
    if (runningRef.current || !detail) return false;
    runningRef.current = true;
    setRunning(submit ? "submit" : "run");
    setError("");
    cancelSave(); // RunTests saves the files itself.
    try {
      const result = await TaskService.RunTests(wsId, taskId, filesRef.current, submit);
      const r = { result, submit };
      lastRuns.set(runKey, r);
      setRun(r);
      setDirty(false);
      if (submit && result.status === Status.StatusPassed) setDetail((d) => d && { ...d, passed: true });
    } catch (e) {
      setError(errorText(e));
      unsaved.current = filesRef.current;
      save();
    } finally {
      runningRef.current = false;
      setRunning(null);
    }
    return true;
  }

  /** Replaces the learner's code with the starter code. */
  async function reset() {
    cancelSave();
    try {
      await TaskService.ResetWork(wsId, taskId);
      replaceFiles(workOf(await TaskService.Task(wsId, taskId)));
      setRevision((r) => r + 1);
      setDirty(false);
    } catch (e) {
      setError(errorText(e));
    }
  }

  // Load the task, and flush unsaved edits when leaving it. The panel is keyed
  // by task, so the ids never change under these: leave saves the right task.
  const loaded = useEffectEvent((d: TaskDetail) => {
    setDetail(d);
    replaceFiles(workOf(d));
  });
  const flush = useEffectEvent(() => {
    window.clearTimeout(saveTimer.current);
    return save();
  });
  useEffect(() => {
    let stale = false;
    TaskService.Task(wsId, taskId)
      .then((d) => {
        if (!stale) loaded(d);
      })
      .catch((e) => {
        if (!stale) setError(errorText(e));
      });
    const unregister = registerBeforeRestart(() => flush());
    return () => {
      stale = true;
      unregister();
      void flush();
    };
  }, [wsId, taskId]);

  return { detail, files, revision, dirty, error, run, running, edit, check, reset };
}

// The latest check per task, so switching tasks doesn't lose it.
const lastRuns = new Map<string, Run>();

/** The learner's current code for each editable file. */
const workOf = (d: TaskDetail) => Object.fromEntries((d.files ?? []).map((f) => [f, d.work?.[f] ?? ""]));
