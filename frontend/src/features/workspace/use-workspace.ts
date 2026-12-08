import { createContext, use, useCallback, useEffect, useReducer } from "react";
import { ChatService, GitHubService, WorkspaceService, AppEvents, errorText, useEvent, type ChatItem, type Questions } from "@/lib/api";
import type { UseOpenItemResult } from "@/features/workspace/use-open-item";
import { initialWorkspace, isBusy, reduceWorkspace, tutorBusy, writingObjectives } from "@/features/workspace/workspace-state";

/**
 * A workspace as the backend reports it (LiveWorkspace), kept current by its
 * events, and the calls that change it. Events that change the snapshot
 * refetch it; the rest update the state directly (workspace-state.ts).
 */
export function useWorkspace(id: string) {
  const [state, dispatch] = useReducer(reduceWorkspace, initialWorkspace);
  const fail = useCallback((e: unknown) => dispatch({ type: "failed", error: errorText(e) }), []);

  /** Refetches the snapshot; resolves to it, or null if the call failed. */
  const refresh = useCallback(async () => {
    try {
      const ws = await WorkspaceService.Workspace(id);
      dispatch({ type: "snapshot", ws });
      return ws;
    } catch (e) {
      fail(e);
      return null;
    }
  }, [id, fail]);

  useEffect(() => {
    refresh();
  }, [refresh]);

  useEffect(() => {
    GitHubService.NotifyOpen(id).catch(() => {});
  }, [id]);

  // Published tasks and lessons also open or get pointed out (use-open-item.ts).
  useEvent(AppEvents.WorkspaceChanged, ({ workspace }) => workspace === id && refresh());
  useEvent(AppEvents.TaskPublished, ({ workspace }) => workspace === id && refresh());
  useEvent(AppEvents.LessonPublished, ({ workspace }) => workspace === id && refresh());

  useEvent(AppEvents.ThreadBusy, (busy) => {
    if (busy.workspace === id) dispatch({ type: "busy", busy });
  });
  useEvent(AppEvents.CheckStatus, ({ workspace, check, seq }) => {
    if (workspace === id) dispatch({ type: "check", check, seq });
  });
  // Chats' messages are kept by use-chat-threads.ts. A writer has no chat: the
  // screen shows only why it failed, kept here by objective so a writer
  // starting again can clear it (reduceWorkspace).
  useEvent(AppEvents.ChatMessage, ({ workspace, item, kind, objective }) => {
    if (workspace === id) dispatch({ type: "chat", item, kind, objective });
  });
  // The backend fills a form's lists (app.fillLists, Agents.SetQuestions).
  useEvent(AppEvents.QuestionsChanged, ({ workspace, questions, seq }) => {
    if (workspace === id) dispatch({ type: "questions", questions: questions as Questions | null, seq });
  });

  async function answerQuestions(answers: Record<string, string>, extra = "") {
    await ChatService.AnswerQuestions(id, answers, extra);
    dispatch({ type: "questions", questions: null });
  }

  function dismissQuestions() {
    ChatService.DismissQuestions(id).catch(fail);
    dispatch({ type: "questions", questions: null });
  }

  return {
    ...state,
    // Who is working: read busy only through these (workspace-state.ts).
    isBusy: (thread: string) => isBusy(state, thread),
    tutorBusy: tutorBusy(state),
    writing: writingObjectives(state),
    fail,
    refresh,
    answerQuestions,
    dismissQuestions,
    /** Clears a finished toolchain check from the status line, e.g. once the learner moves on. */
    dismissFinishedCheck: () => dispatch({ type: "dismissFinishedCheck" }),
  };
}

/** What useWorkspace returns: the LiveWorkspace, kept current, and the calls that change it. Not workspace.Workspace or WorkspaceSnapshot. */
export type UseWorkspaceResult = ReturnType<typeof useWorkspace>;

/** The open workspace, as WorkspaceView provides it to the panes inside it. */
export type LiveWorkspace = {
  id: string;
  live: UseWorkspaceResult;
  /** What's open (useOpenItem). */
  nav: UseOpenItemResult;
  /** The conversations by thread (useChatThreads). */
  threads: Record<string, ChatItem[]>;
  /** The open item's language, for colouring code (describeItem). */
  lang: string;
};

export const LiveWorkspaceContext = createContext<LiveWorkspace | null>(null);

export function useLiveWorkspace() {
  const ws = use(LiveWorkspaceContext);
  if (!ws) throw new Error("useLiveWorkspace is only for components inside WorkspaceView");
  return ws;
}
