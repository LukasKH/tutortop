// @vitest-environment jsdom
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { useTaskWork } from "@/features/task/use-task-work";
import type { TaskDetail } from "@/lib/api";

const { getTask, saveWork, resetWork } = vi.hoisted(() => ({
  getTask: vi.fn<() => Promise<TaskDetail>>(),
  saveWork: vi.fn<(...args: unknown[]) => Promise<void>>(async () => {}),
  resetWork: vi.fn<(...args: unknown[]) => Promise<void>>(async () => {}),
}));

vi.mock("@/lib/api", async (original) => {
  const api = await original<typeof import("@/lib/api")>();
  return { ...api, TaskService: { ...api.TaskService, Task: getTask, SaveWork: saveWork, ResetWork: resetWork } };
});

const task = (work: Record<string, string>) => ({ id: "t1", files: Object.keys(work), work }) as TaskDetail;

beforeEach(() => {
  getTask.mockReset();
  saveWork.mockClear();
  resetWork.mockClear();
});

afterEach(() => {
  vi.useRealTimers();
  cleanup();
});

test("keeps files state stable while typing so the editor stays uncontrolled, and auto-saves the latest edit", async () => {
  getTask.mockResolvedValue(task({ "main.go": "starter" }));
  const { result } = renderHook(() => useTaskWork("ws", "t1"));
  await waitFor(() => expect(result.current.detail).not.toBeNull());

  const loadedFiles = result.current.files;
  vi.useFakeTimers();
  act(() => {
    result.current.edit("main.go", "edit 1");
    result.current.edit("main.go", "edit 2");
  });
  expect(result.current.files).toBe(loadedFiles);
  expect(result.current.revision).toBe(0);
  expect(result.current.dirty).toBe(true);

  await act(() => vi.advanceTimersByTimeAsync(800));
  expect(saveWork).toHaveBeenCalledTimes(1);
  expect(saveWork).toHaveBeenCalledWith("ws", "t1", { "main.go": "edit 2" });
  expect(result.current.dirty).toBe(false);
});

test("reset cancels pending saves, reloads starter files, and bumps revision", async () => {
  getTask.mockResolvedValueOnce(task({ "main.go": "work" })).mockResolvedValueOnce(task({ "main.go": "starter" }));
  const { result } = renderHook(() => useTaskWork("ws", "t1"));
  await waitFor(() => expect(result.current.detail).not.toBeNull());

  act(() => result.current.edit("main.go", "unsaved"));
  await act(() => result.current.reset());

  expect(resetWork).toHaveBeenCalledWith("ws", "t1");
  expect(saveWork).not.toHaveBeenCalled();
  expect(result.current.files).toEqual({ "main.go": "starter" });
  expect(result.current.revision).toBe(1);
  expect(result.current.dirty).toBe(false);
});
