import { describe, expect, test } from "vitest";
import { ChatRole, ChatStatus, CheckKind, ThreadKind, type Busy, type ChatItem, type Questions, type SandboxCheck } from "@/lib/api";
import { initialWorkspace, reduceWorkspace, writingObjectives, type Action, type LiveWorkspace } from "@/features/workspace/workspace-state";
import { workspace } from "@/features/workspace/fixtures";

const run = (...actions: Action[]): LiveWorkspace => actions.reduce(reduceWorkspace, initialWorkspace);

/** A thread:busy event, or a snapshot's entry: a writer's thread if objective is given, else the plan's or a lesson's chat. */
const busyThread = (thread: string, busy: boolean, seq: number, objective?: string): Busy => ({
  workspace: "ws",
  thread,
  kind: objective ? ThreadKind.WriterKind : thread === "plan" ? ThreadKind.PlanKind : ThreadKind.LessonKind,
  objective,
  busy,
  seq,
});
const writer = (objective: string, busy: boolean, seq: number): Action => ({ type: "busy", busy: busyThread(`write-${objective}`, busy, seq, objective) });

const check = (objective: string, running: boolean): SandboxCheck => ({
  kind: CheckKind.CheckTask,
  thread: `write-${objective}`,
  objective,
  title: "Task",
  running,
  passed: false,
});

describe("snapshots and events", () => {
  test("a snapshot overrides older events, but a writer that finishes during the refetch doesn't spin forever", () => {
    const s = run(
      { type: "busy", busy: busyThread("plan", true, 1) },
      writer("a", true, 1),
      // Read at 2, while the writer was still busy; it finished at 3; the snapshot lands after.
      writer("a", false, 3),
      // Another writer's check started at 4, so the snapshot doesn't have it either.
      { type: "check", check: check("b", true), seq: 4 },
      { type: "snapshot", ws: workspace({ busy: { "write-a": busyThread("write-a", true, 2, "a") }, checks: {}, seq: 2 }) },
    );
    expect(s.busy["write-a"]?.busy).toBe(false);
    expect(writingObjectives(s).size).toBe(0);
    expect(s.checks.b?.running).toBe(true);
    expect(s.busy.plan).toBeUndefined();
  });

  test("an older refetch landing after a newer one is dropped", () => {
    const s = run({ type: "snapshot", ws: workspace({ title: "new", seq: 5 }) }, { type: "snapshot", ws: workspace({ title: "old", seq: 4 }) });
    expect(s.ws?.title).toBe("new");
  });

  test("a busy writer is writing its objective, by the event's objective rather than the thread's name", () => {
    const s = run(writer("go.errors", true, 1), { type: "busy", busy: busyThread("plan", true, 2) });
    expect([...writingObjectives(s)]).toEqual(["go.errors"]);
  });
});

describe("questions", () => {
  const asked: Questions = { thread: "plan", questions: [{ id: "a", question: "A?" }] };

  test("a snapshot read before the questions were asked doesn't hide them", () => {
    const s = run({ type: "questions", questions: asked, seq: 3 }, { type: "snapshot", ws: workspace({ questions: null, seq: 2 }) });
    expect(s.questions).toEqual(asked);
  });

  test("a snapshot read before they were answered doesn't bring them back", () => {
    const s = run(
      { type: "questions", questions: asked, seq: 1 },
      { type: "questions", questions: null, seq: 3 },
      { type: "snapshot", ws: workspace({ questions: asked, seq: 2 }) },
    );
    expect(s.questions).toBeNull();
  });

  test("a snapshot read after the questions changed sets them", () => {
    const s = run({ type: "questions", questions: null, seq: 1 }, { type: "snapshot", ws: workspace({ questions: asked, seq: 2 }) });
    expect(s.questions).toEqual(asked);
  });

  test("a delayed questions event older than the latest snapshot doesn't restore cleared questions", () => {
    const s = run({ type: "snapshot", ws: workspace({ questions: null, seq: 12 }) }, { type: "questions", questions: asked, seq: 10 });
    expect(s.questions).toBeNull();
  });
});

describe("writers", () => {
  const failed: ChatItem = { id: "1", thread: "write-a", role: ChatRole.RoleNotice, text: "Agent crashed", status: ChatStatus.ChatFailed, at: "" };
  const fromWriter = (item: ChatItem): Action => ({ type: "chat", item, kind: ThreadKind.WriterKind, objective: "a" });

  test("a failed writer is remembered until it starts again, and its check starts afresh", () => {
    // A message that isn't a failure doesn't count, nor a failed tool call the writer recovers from.
    let s = run(
      { type: "check", check: check("a", false), seq: 1 },
      fromWriter({ ...failed, status: ChatStatus.ChatDone }),
      fromWriter({ ...failed, role: ChatRole.RoleTool, text: "curl.exe -sI https://go.dev" }),
    );
    expect(s.writeFailed.a).toBeUndefined();
    s = reduceWorkspace(s, fromWriter(failed));
    expect(s.writeFailed.a).toBe("Agent crashed");
    s = reduceWorkspace(s, writer("a", true, 2));
    expect(s.writeFailed.a).toBeUndefined();
    expect(s.checks.a).toBeUndefined();
  });

  test("a chat's failure isn't a writer's", () => {
    const s = run({ type: "chat", item: { ...failed, thread: "plan" }, kind: ThreadKind.PlanKind });
    expect(s.writeFailed).toEqual({});
  });
});

describe("a chat's toolchain check", () => {
  const toolchain = (thread: string, running: boolean): SandboxCheck => ({ kind: CheckKind.CheckToolchain, thread, title: "Rust", running, passed: !running });
  const busy = (thread: string, value: boolean): Action => ({ type: "busy", busy: busyThread(thread, value, value ? 1 : 3) });
  const checked = (c: SandboxCheck): Action => ({ type: "check", check: c, seq: 2 });

  test("a check clears once the thread that ran it stops, even if still running; another thread stopping leaves it", () => {
    expect(run(busy("plan", true), checked(toolchain("plan", false)), busy("plan", false)).toolchainCheck).toBeNull();
    expect(run(busy("plan", true), checked(toolchain("plan", true)), busy("plan", false)).toolchainCheck).toBeNull();
    expect(run(busy("lesson-l1", true), checked(toolchain("lesson-l1", false)), busy("plan", false)).toolchainCheck?.thread).toBe("lesson-l1");
    expect(run(busy("plan", true), checked(toolchain("plan", true)), busy("plan", false), checked(toolchain("plan", false))).toolchainCheck).toBeNull();
  });
});
