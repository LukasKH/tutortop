# Architecture

Tutortop is a Go program with a React frontend, shipped as one desktop app by [Wails v3](https://wails.io). The [glossary](GLOSSARY.md) defines the words used here and in the code. Go does the real work. It reads and writes the workspace files, runs the learner's coding agent and runs checks in a sandbox. The frontend draws the UI and asks Go for everything else.

```
 React frontend (frontend/src)
   |  calls service methods        ^  events (chat:message, thread:busy, ...)
   v  (generated bindings)         |
 internal/app            wiring, and the Workspace, Task and Lesson services
   |-- internal/agent/threads   each thread's running agent, the writers, the chats (Chat service)
   |     '-- internal/agent     the learner's Claude Code, Codex or Antigravity CLI
   |-- internal/mcp             MCP server on 127.0.0.1, the tools the agent works through
   |-- internal/editor          the editor's language servers (Editor service)
   |-- internal/copilot         optional GitHub Copilot suggestions (Copilot service)
   |-- internal/github          optional GitHub workspace sync (GitHub service)
   |-- internal/settings        settings.yaml (Settings service)
   |-- internal/events          the events Go sends the frontend
   |-- internal/workspace       files on disk, one git repo per topic
   '-- internal/sandbox         Docker/Podman sandbox: checks, quality gate, language servers
 main.go, internal/update       Tutortop's own updates (Update service)
```

## Packages

Each package is named after the part of the app it represents, so a name says where it comes from: `settings.NewStore`, `threads.Agents`, `mcp.Server`.

- `main.go` gives the app the user's shell PATH, builds the services with `app.New`, registers each with Wails, wires Wails' updater into `internal/update` and opens the window.
- `internal/app` wires the app together: `New` builds the pieces the services share and the services on them. It also holds the services for the workspaces, tasks and lessons (see [Calls from the frontend](#calls-from-the-frontend)). Nothing imports it.
- `internal/agent/threads` runs each thread's agent (the chats' tutors and the background writers) as `threads.Agents` and `threads.Writers`, turns their replies into chat transcripts, holds the prompts that tell them what to do (`prompts/*.md`), and serves the chats (`threads.ChatService`).
- `internal/agent` starts the Claude Code, Codex or Antigravity CLI, streams its output as text and tool events, and decides which tool calls to allow. The agent may change files in the workspace, except under `tasks/`, `.tutortop/`, and the git and agent settings, and may not run commands. [Adding an agent](agents.md) describes its contract.
- `internal/mcp` serves the MCP tools agents change the app's state through, one server per thread, and checks the links they cite. It doesn't import the agents: it shows sandbox checks and questions through `mcp.UI`, which `threads.Agents` implements.
- `internal/editor` serves the editor's language servers (`editor.Service`) and relays their messages.
- `internal/copilot` installs GitHub's Copilot language server, signs in to GitHub and serves the editor its suggestions (`copilot.Service`).
- `internal/github` handles optional GitHub workspace sync (`github.Service`): OAuth Device Flow sign-in, private `tutortop-<id>` repository creation and discovery, automatic background push/pull, conflict resolution, and a bounded shutdown flush (`ServiceShutdown`). `github.Syncer` does the work; `github.Service` serves it to the frontend. Only these send anything off the computer: `github`, the git fetch and push `internal/workspace/git.go` runs with its token, `internal/copilot`, the agents' CLIs, and the updater. Sync and Copilot do so only once the learner turns them on.
- `internal/settings` keeps the app-wide settings in `settings.yaml` (`settings.Store`) and serves the Settings screen (`settings.Service`).
- `internal/sandbox` runs tests in a Docker or Podman container built for the task's toolchain. It also runs the quality gate for new tasks and the language servers' processes.
- `internal/workspace` stores one topic as plain files and a git repo in `~/Tutortop/<id>`, with app-managed files (hidden tests, quiz answers) under `.tutortop/private/`. It imports no agent package and not Wails, but keeps some state for them: writer generations, each machine's resume ids, and validation errors that name MCP tools. It stores values `sandbox` defines (`Files`, `Result`, `ToolchainSpec`), so it sits above `sandbox`. `.tutortop/workspace.json` records the format of the workspace's files (`workspace.FormatVersion`); `Store.Open` refuses a workspace saved by a newer version, since with GitHub sync two computers can run different versions on the same files. Raise it when a change to the files would confuse an older build. Git signs in only to the host in the `workspace.Credentials` `github` passes with its token.
- `internal/events` is the typed event bus (`Name[T]`, `Emit`, `SetEmitter`) plus the shared `WorkspaceChanged` event. It imports no other internal package **(lint)**; each owning package defines its own event names and payloads (see [Events from Go](#events-from-go)).
- `internal/update` checks for, downloads and installs Tutortop releases through Wails' updater, which `main.go` hands it. `update.Updater` does the work; `update.Service` serves it to the frontend.
- Leaf helpers, importable from anywhere: `internal/decode` turns JSON, YAML and XML into typed values (`decode.JSON[T]`, ...); `internal/atomicfile` writes a file through a temp file and a rename; `internal/subproc` configures an `*exec.Cmd` (hides console windows on Windows) without starting it; `internal/text` and `internal/shellpath` are small helpers.
- `frontend/src/lib/api.ts` wraps the generated bindings and events; components import from it. A few modules use the Wails runtime directly: links open in the browser, the settings pick a folder and copy the Copilot sign-in code, the window zooms, and the language client listens to its event outside React. The frontend's own layout is described under [Frontend](#frontend).

Imports point down this table, never up. depguard in `.golangci.yml` enforces the rules marked **(lint)**.

| Layer | Packages | Rule |
| --- | --- | --- |
| 7 | `main` | the only place Wails is imported **(lint)** |
| 6 | `app` | nothing in `internal/` imports it **(lint)** |
| 5 | `agent/threads` | |
| 4 | `mcp`, `editor`, `github`, `copilot` | `mcp` imports neither `agent` nor `agent/threads` **(lint)** |
| 3 | `events`, `settings` | `events` imports `workspace` and `update` for payload fields |
| 2 | `workspace` | imports none of `events`, `mcp`, `agent`, `agent/threads` **(lint)** |
| 1 | `sandbox`, `agent` | import only the leaf helpers **(lint)** |
| 0 | `decode`, `text`, `atomicfile`, `subproc`, `shellpath`, `update` | |

Some calls run upward at runtime, through a value handed in at wiring time. These are the hooks; see [Concurrency rules](#concurrency-rules) for what they may do. Test doubles that several packages' tests share live in `mcp/mcptest` (fake links, a tool caller and an MCP client session) and `agent/threads/threadstest` (a fake agent CLI).

## How Wails fits in

Wails links the two halves in two directions. The frontend calls Go methods and gets an answer. Go sends events when something happens that the frontend didn't ask about.

### Calls from the frontend

The backend is a set of [Wails services](https://v3.wails.io/features/bindings/services), one per area. Each is a struct whose exported methods are the frontend's calls, and gets what it uses through its constructor:

| Service (frontend name) | Go | Calls | Owns |
| --- | --- | --- | --- |
| `WorkspaceService` | `app.WorkspaceService` (`internal/app/workspaces.go`) | `ListWorkspaces`, `Activity`, `CreateWorkspace`, `DeleteWorkspace`, `Workspace`, `ApproveProposal`, `RejectProposal`, `SaveMission`, `SaveNotes`, `WriteObjectiveNow` | building the plans' sandbox images ahead and removing unused ones (`Services.Start`) |
| `TaskService` | `app.TaskService` (`internal/app/tasks.go`) | `Task`, `SaveWork`, `ResetWork`, `RunTests`, `SendFeedback` | |
| `LessonService` | `app.LessonService` (`internal/app/lessons.go`) | `Lesson`, `AnswerQuiz`, `SendFeedback` | |
| `ChatService` | `threads.ChatService` (`internal/agent/threads/chat.go`) | `Chat`, `ChatImage`, `SendMessage`, `AnswerQuestions`, `DismissQuestions`, `RequestHint`, `StopAgent` | ending the thread agents as the app quits (`ServiceShutdown`) |
| `SettingsService` | `settings.Service` (`internal/settings/service.go`) | `Load`, `Save`, `Models`, `Diagnose`, `Environment` | |
| `EditorService` | `editor.Service` (`internal/editor/editor.go`) | `StartLanguageServer`, `SendLanguageServer`, `StopLanguageServer` | stopping the language servers as the app quits (`ServiceShutdown`) |
| `CopilotService` | `copilot.Service` (`internal/copilot/copilot.go`) | `Setup`, `Install`, `SignIn`, `FinishSignIn`, `SignOut`, `Complete`, `Shown`, `Accepted`, `Focus`, `CloseFiles` | stopping Copilot's language server as the app quits (`ServiceShutdown`) |
| `GitHubService` | `github.Service` (`internal/github/service.go`) | `Account`, `SignIn`, `FinishSignIn`, `SignOut`, `WorkspaceStatus`, `Statuses`, `LinkWorkspace`, `UnlinkWorkspace`, `SyncWorkspace`, `SyncAll`, `RemoteWorkspaces`, `DownloadWorkspace`, `ResolveConflict`, `NotifyOpen` | background sync loop (`github.Syncer`, started by `app.Services.Start`) and push-only flush on quit (`ServiceShutdown`, after Chat ends the agents) |
| `UpdateService` | `update.Service` (`internal/update/update.go`) | `Status`, `Check`, `Install`, `Restart` | background release checks (`update.Updater`, started in `main.go`), stopped on quit (`ServiceShutdown`) |

`app.New` reads the settings, opens the workspaces folder, starts the MCP server (`mcp.Start`) and the thread agents (`threads.NewAgents`), and hands them to `newServices`. That builds the rest of the pieces several services share once (`threads.Writers`, `editor.Servers`) and passes each service the ones it uses. Every exported method of a service is bound to the frontend, so what other Go code calls lives on a second type the service wraps: `settings.Store`, `editor.Servers`, `threads.Agents`, `github.Syncer` and `update.Updater`. When one area sets off another, the service gets the narrow piece, not the other service: `RunTests`, the learner's feedback and the workspace calls message the plan's tutor through `threads.Agents.Send`, and keep objectives written through `threads.Writers`. Tests build the services the same way, with thread agents on a fake CLI (`newTestAppWith` in `internal/app/app_test.go`). `main.go` registers them in order, wires Wails' event bus and browser, starts the startup warm-up (`Services.Start`), and lets Wails shut them down in reverse order. That order matters once: GitHub is registered before Chat, so Chat signals the agents to end before GitHub's last push. It doesn't wait for them to exit.

`wails3 generate bindings` reads the registered services and writes `frontend/bindings`, one folder per Go package with a module per service, one TypeScript function per exported method, and a TypeScript type for every struct those methods take or return. A service named `Service` in its package (`settings.Service`, `editor.Service`, `copilot.Service`) is the module `Service` in its package's folder. `lib/api.ts` re-exports each service under its frontend name, so a component writes `TaskService.RunTests(wsID, taskID, files, false)` or `SettingsService.Load()`. A returned Go error becomes a rejected promise.

To add a service, for a new area that fits none of the others:

1. The package of its area, or `internal/app/<area>.go` if it's about the workspaces: the service struct (`<Area>Service` in `app`, `Service` in a package of its own), its constructor taking what it uses, and its exported methods. If it owns a resource to release on exit, give it `ServiceShutdown() error` and assert `var _ application.ServiceShutdown = (*Service)(nil)` in `main.go`, so a wrong signature doesn't compile while keeping Wails out of `internal/`.
2. `internal/app/app.go`: a field on `Services`, filled in `newServices`.
3. `main.go`: `application.NewService(services.<Area>)` in the list.
4. Regenerate the bindings, export the service from `lib/api.ts` under its frontend name as the others are, and add it to the table above.

The bindings are generated, and committed. After changing an exported method or a type it returns, run `wails3 generate bindings -clean=true -ts -i` and commit the result. The `wails-bindings` pre-commit hook regenerates them on Go commits locally, and CI checks them on Go PRs; if they changed, stage the new bindings and commit again.

### Events from Go

Some things start on the Go side. The agent streams a reply, a writer publishes a task, a sandbox check finishes, a language server answers. Go emits an event for each one, and the frontend listens.

Each package defines the names and payload structs for the events it emits, using `events.Name[Payload]` (`ChatMessage events.Name[ChatEvent] = "chat:message"`, named as the frontend's `AppEvents.ChatMessage`). Only `events.WorkspaceChanged` lives in `internal/events`, since several packages emit it. `main.go`'s `registerEvents` is the catalogue that calls `application.RegisterEvent[Payload](string(name))` for every event. Registering does two things: the binding generator writes the names to `frontend/bindings/events` and types each event's data in TypeScript, and Wails drops an event whose data has the wrong type.

| Event | Payload | Sent when |
| --- | --- | --- |
| `chat:message` | `threads.ChatEvent` | a chat message is added or updated, including each streamed piece of a reply |
| `thread:busy` | `threads.Busy` | a thread's tutor or writer starts or stops working; carries the thread's kind and a writer's objective |
| `thread:working` | `threads.Working` | a thread's agent reasons or starts writing a long tool call, or a message, tool call or the turn's end clears that; never saved |
| `check:status` | `threads.CheckEvent` | a sandbox check (`mcp.SandboxCheck`) started or finished: a writer's new task in the quality gate, or a language a chat sets up |
| `task:published` | `mcp.TaskEvent` | a writer published a task |
| `lesson:published` | `mcp.LessonEvent` | a writer published a lesson |
| `questions:changed` | `threads.QuestionsEvent` | the tutor called `ask_user`, or the learner answered or dismissed the questions (`null`) |
| `workspace:changed` | `events.Workspace` | anything else in the workspace changed; the frontend reloads it |
| `curriculum:proposed` | `events.Workspace` | the tutor proposed a curriculum |
| `lsp:message` | `editor.LSPEvent` | a language server sent a message, or stopped |
| `sync:changed` | `github.SyncEvent` | GitHub account or a workspace's sync state changed |
| `copilot:installed` | `copilot.InstallEvent` | Copilot's install finished; Settings checks it again |
| `sandbox:changed` | `app.SandboxEvent` | Docker Desktop started or stopped starting; the frontend checks the environment again |
| `update:changed` | `update.State` | an update check, download or install moved on |

Go code sends with `events.Emit(name, payload)`. Because the name's type carries the payload type, `events.Emit(threads.ChatMessage, threads.Busy{...})` doesn't compile. `main.go` wires `events.SetEmitter` to Wails; tests leave it unset and `Emit` does nothing, so tests check what changed through the services' methods.

In the frontend, `useEvent(AppEvents.ChatMessage, (ev) => ...)` listens for as long as the component is mounted. Most payloads carry the workspace id, and views ignore events for other workspaces.

To add an event:

1. In the emitting package: define the payload struct and name constant (`events.Name[Payload]`), plus its `application.RegisterEvent` line in `main.go`'s `registerEvents`.
2. Call `events.Emit(<Name>, payload)` where it happens. If the snapshot also carries the state it changes, number it from `Agents.seq` under `Agents.mu` in `internal/agent/threads/agents.go`, as `setPending` does.
3. Add it to the table above.
4. Run `wails3 generate bindings -clean=true -ts -i`, then listen in the frontend ([Frontend](#frontend), "An event").

### Server mode

Built with `-tags server`, the same binary serves the frontend at `http://localhost:8080` with no window. Calls go over `POST /wails/runtime` and events over a WebSocket at `/wails/events`. This is handy for previewing the UI in a browser. Point `TUTORTOP_HOME` at a scratch folder so a preview never touches real workspaces (and `XDG_DATA_HOME` to isolate Copilot and Antigravity data).

## Frontend

React 19 with Vite, styled with [Tailwind CSS v4](https://tailwindcss.com) and [shadcn/ui](https://ui.shadcn.com) components. Files use kebab-case names, and each file puts its exported components first.

```
frontend/src/
  main.tsx, app.tsx     entry point and the top-level screen switch
  features/<area>/      one folder per screen area: home, settings, workspace, lesson, task, chat
  components/ui/        shadcn primitives (Button, Dialog, Tabs, ...), restyled to the app's look
  components/           the app's shared components: Markdown, Page and PageHeader, Splitter, ...
  hooks/                shared React hooks
  lib/                  api.ts (the Wails bindings and events), agents and models, thread names, chat helpers, wording
  styles/               globals.css (theme and base), prose.css (rendered markdown)
```

The theme lives in `styles/globals.css`. Colours are CSS variables named the shadcn way (`--background`, `--foreground`, `--muted-foreground`, `--border`, ...), plus Tutortop's own `--soft-foreground`, `--faint`, `--pass` and `--fail`. Use them through Tailwind classes such as `text-muted-foreground` or `text-pass`, not raw colours. Colour is only for check results, green passed and red failed.

A feature's state and its backend calls live in hooks next to its components. The components render what the hooks return. Pages that own their data load it themselves: a lesson (`LessonPanel`), an exercise with autosave and checks (`features/task/use-task-work.ts`), Home and Settings call their services in an effect and keep their own edits.

### The workspace screen

`features/workspace/workspace-view.tsx` lays out the curriculum rail, the centre pane and the chat panel (labelled "Tutor"). Its state comes from these hooks:

| Hook | State | Comes from |
| --- | --- | --- |
| `use-workspace.ts` | the snapshot (`WorkspaceService.Workspace`), busy threads, writers' checks and failures, a chat's toolchain check, open questions, the last error | refetched on `workspace:changed`, `task:published` and `lesson:published`; `thread:busy`, `check:status`, writers' failures from `chat:message` and `questions:changed` update it directly |
| `use-open-item.ts` | the open item, the centre's view (item, plan or proposal), the chat thread that goes with them, new work to point out | the learner, remembered per workspace; `task:published`, `lesson:published` and `curriculum:proposed` |
| `use-chat-threads.ts` | conversations by thread, and which are unread | `ChatService.Chat` for the shown thread; chats' messages from `chat:message` |
| `use-working.ts` | live reasoning and long tool calls being written, by thread | `thread:working`, cleared on `thread:busy`; kept in a store (`WorkingContext`) so leaf components subscribe without re-rendering containers |
| `use-chat-panel.ts`, `chat/use-composer.ts` | the chat panel's width and whether it's folded; the message draft | the learner |

#### How data flows

All files are in `features/workspace/` unless named otherwise.

1. **Snapshot.** `use-workspace.ts: useWorkspace` loads `WorkspaceService.Workspace` and loads it again on `workspace:changed`, `task:published` and `lesson:published`.
2. **Events.** The same hook dispatches `thread:busy`, `check:status`, `questions:changed` and writers' failures from `chat:message` straight to the reducer, without a refetch.
3. **Reducer.** `workspace-state.ts: reduceWorkspace` merges both into one `LiveWorkspace`. Busy threads, writers' checks and the open questions reach it both ways, in either order. Go numbers the events and the snapshots in the order they happened (`seq`, counted under `threads.Agents.mu`; see `internal/agent/threads/agents.go`), and the reducer keeps whichever is newer, so a writer that finishes during a refetch stops spinning.
4. **Selectors.** Pure functions turn that state, and what the learner has open (`use-open-item.ts: useOpenItem`), into what each part shows: `isBusy`, `tutorBusy` and `writingObjectives` in `workspace-state.ts`; `describeItem` in `open-item.ts`; `placeQuestions` and `centerOf` in `use-open-item.ts`.
5. **Components.** `workspace-view.tsx: WorkspaceView` calls them and hands their results to `Sidebar`, `CenterPane` and `ChatPanel` (or `ChatRail` when folded). They render them and call the services or the hooks' calls.

Chat transcripts are kept apart from this: `use-chat-threads.ts: useChatThreads` loads `ChatService.Chat` for the shown thread and adds each `chat:message` to it. It drops writers' messages, and `useWorkspace` keeps only writers' failures, so each message goes to one of the two. Live `thread:working` updates (writers' included) live in `use-working.ts: useWorkingStore`, shared via `WorkingContext`, and leaf components (`Thinking` in chats and the setup work log, and `NotWritten`'s working line) subscribe to just their own thread with `useWorking`.

The open item is an `OpenItem`: a task, a lesson, or an objective's lesson or exercise that isn't written yet (`open-item.ts`). `centerOf` decides what the centre shows and returns a `Center` that carries everything that page shows from the snapshot. `CenterPane` renders it, taking only busy threads, checks and the calls from `useWorkspace`. `placeQuestions` decides where the tutor's questions show: the centre, the chat of the thread that asked, and the count on "Your plan". Thread names (`plan`, a task id, `lesson-<id>`, `write-<objective>`) are the backend's and live in `lib/workspace.ts`. Only the hooks and the chat pass them around, and nothing parses them: `chat:message`, `thread:busy` and `thread:working` carry the thread's kind and a writer's objective, and a task's `SandboxCheck` its objective.

#### Busy

`LiveWorkspace.busy` is the only source of what the screen draws as working: the snapshot's busy threads, updated by newer `thread:busy` events. Components read it only through the selectors in `workspace-state.ts`, which `useWorkspace` returns bound to its state:

| Drawn as | Selector |
| --- | --- |
| "Thinking…", Stop in the status line, the hint button turned off | `isBusy(thread)` for the shown thread |
| the setup page's work log, the dot on "Your plan" | `isBusy(PLAN_THREAD)` |
| the spinner on the folded chat panel | `tutorBusy` |
| spinners in the curriculum, a not-written page, the empty page's title | `writingObjectives`, returned as `writing` |

#### Recipes

**A centre page**

1. Get its data. `WorkspaceSnapshot` carries only the mission and notes of the tutor's documents, so a page for `GLOSSARY.md` needs a field on it in Go (`WorkspaceService.Workspace`), or its own service method that the page calls itself, like `LessonPanel`. Either needs the bindings regenerated.
2. If the learner chooses the page, as they choose "Your plan": add a value to `use-open-item.ts: CenterView`, and a link in `sidebar.tsx: Sidebar` whose callback in `workspace-view.tsx: WorkspaceView` calls `nav.setView` (see `onShowPlan` and `planOpen`). The chat shows the plan thread for every view but `item`.
3. `use-open-item.ts: Center`: add a kind with everything the page shows from the snapshot.
4. `use-open-item.ts: centerOf`: decide when it shows and fill it in. Until the first plan is approved, `centerOf` returns early with `setup`, `proposal` or `plan`; add a case there if the page is needed then too.
5. `workspace-view.tsx: CenterPane`: render it. The compiler points at the missing `case`. Take busy threads and checks from `live`, the snapshot's part from the `Center`.
6. `use-open-item.test.ts`: add a `centerOf` case.

**An event** (after adding it to Go's `internal/events` and regenerating the bindings)

1. Listen with `useEvent(AppEvents.<Name>, ...)` in the hook that owns the state it changes, and ignore other workspaces' events (`workspace !== id`).
2. If it only means the snapshot changed: `use-workspace.ts: useWorkspace` calls `refresh` on it, as for `workspace:changed`. Done.
3. Otherwise, in `workspace-state.ts`: add a field to `LiveWorkspace` and `initialWorkspace`, an `Action`, and its case in `reduceWorkspace`. Dispatch the action from `useWorkspace`.
4. If the snapshot also carries that state: have Go number the event from `Agents.seq` under `Agents.mu` (`internal/agent/threads/agents.go`), as `StartCheck` does; keep each key's number in the state (like `busySeq`); merge the snapshot's value with `newer`, as the `snapshot` case does for `busy`, so an older snapshot doesn't undo it.
5. If components need it worked out (like busy), add a selector next to `isBusy` and return it from `useWorkspace`.
6. `workspace-state.test.ts`: test the new case, and with step 4 an event arriving before an older snapshot.

**A backend call**

1. Go: an exported method on the service of its area (the table under [Calls from the frontend](#calls-from-the-frontend)). If it needs a piece the service doesn't have, add it to the service's struct and constructor, and pass it in `newServices` (`internal/app/app.go`). Run `wails3 generate bindings -clean=true -ts -i`; `<Service>.<Method>` then exists with its types.
2. `lib/api.ts`: re-export any new Go type it takes or returns, under its Go name. If the call only reads, or is safe to repeat, wrap it in `patiently` in its service's export, so it waits out a restart.
3. Call it from the hook or component that owns the state: `use-workspace.ts: useWorkspace` for the workspace's own state (like `answerQuestions`), else the page that shows the result (like `LessonPanel`).
4. On the workspace screen, pass failures to `live.fail`, which shows them above the centre pane.
5. If the call changes what the snapshot shows, have Go emit `workspace:changed`, or call `live.refresh` after it, as the hint button in `WorkspaceView` does.

### Tests

`npm test` runs [Vitest](https://vitest.dev). Tests sit next to the module they test (`*.test.ts`) and cover logic that can break: the workspace reducer, open-item rules, chat merging and when the tutor shows as thinking, and hooks that react to events. Hook tests render with `@testing-library/react` in jsdom (`// @vitest-environment jsdom`) and replace `useEvent` with a fake to send events; `use-open-item.test.ts` shows how. `features/workspace/fixtures.ts` builds workspace snapshots.

Components are styled with utility classes in their markup. The one exception is rendered markdown (lessons, task statements, tutor replies), which `prose.css` styles by element because `Markdown` renders plain HTML. Add shadcn components with `npx shadcn@latest add <name>`; they land in `components/ui/`.

## The agent and its tools

The agent is the learner's own CLI, signed in already. In a chat thread it's the tutor; in a writer's thread, it's that writer. The app runs one agent process per thread (`threads.Agents`), a conversation with its own chat. `workspace.Thread` names the four kinds, and its name is the chat's file name and what the frontend sends: `plan` for the mission and curriculum, the task id for a task, `lesson-<id>` for a lesson, and `write-<objective>` for an objective's writer.

Writers have no chat window. They write an objective's lesson and exercise in the background, and the app keeps the next unpassed objective written so the learner doesn't wait.

### Thread agents

`threads.Agents` (`internal/agent/threads/agents.go`) runs every thread's agent, with its own lock. Other packages use it only through a few exported methods; the rest of `threads` (the writers, the chats) uses a few more:

| Method | Used by | What it does |
| --- | --- | --- |
| `Send(w, thread, Message)` | the services | posts a message in the thread's chat, then queues it |
| `TrySend(w, thread, Message)` | the services' `SendFeedback` | `Send` that also returns why the agent couldn't take the message |
| `SupersedeTurn(ws, thread)` | `AnswerQuestions`, `ApproveProposal`, `RejectProposal` | drops the rest of a turn the learner has already answered |
| `IsBusy(ws)`, `OnIdle(fn)` | `github` | whether any thread works, lock-free; a hook when the last one turns idle |
| `State(w)` | `WorkspaceService.Workspace` | which threads are busy, the writers' checks, the open questions, and the `seq` they were read at |
| `EndWorkspace(ws)` | `WorkspaceService.DeleteWorkspace` | ends a deleted workspace's agents and drops their MCP servers |
| `StartCheck(ws, check)` | the MCP tools, as `mcp.UI` | sends `check:status`, pauses a writer's watchdog, and keeps its check while it lives |
| `SetQuestions(w, q)` | `ask_user`, as `mcp.UI`; `ChatService.AnswerQuestions`, `DismissQuestions` | saves or clears the form and sends `questions:changed` |
| `queue(w, thread, msg)` | `threads.Writers` | queues a message for the thread's agent, starting the agent if it has none |
| `endWriters(ws)` | `threads.Writers` | ends the workspace's writers before a rewrite, and returns their objectives |
| `stop(ws, thread)`, `endAll()` | `threads.ChatService` | interrupts the thread's current turn; ends every agent as the app quits |

What it needs is passed to `threads.NewAgents` when `app.New` builds it: the `settings.Store` for the agent, model and effort, the `mcp.Server` for each thread's MCP URL, and a `threads.CLI` to open a CLI session (`threads.InstalledCLI`, over `agent.Start`; tests pass a fake from `threadstest`). `Agents.open` builds the CLI's options: the workspace's folder, the MCP URL, the thread's instructions and whether it may use subagents. It posts to the chat with `threads.Post`, like the rest of the app.

Each verb in it means one thing. A thread agent (`threadAgent`) **starts** and **ends**; its CLI session **opens** and **closes**; a message is **queued**, then **answered**; **stop** interrupts a turn. On top of it, `Send` **posts** a message in the thread's chat and queues it. When the learner sends a message, `SendMessage` saves any images they attached beside the thread's chat (`.tutortop/chat/<thread>/`, listed in the message's `images`, read back with `ChatImage`), adds a `[context]` block about the open task or lesson (`prompts.go`) and sends it. The thread agent's loop hands each message to the CLI, and its `transcript` (`transcript.go`) streams the reply into the chat as `chat:message` events.

- A thread's agent starts with the first message queued for its thread, in the background. Chats resume their saved conversation (resume ids in the gitignored `.tutortop/local.json`); a writer starts fresh.
- The thread is busy (`thread:busy`) from the moment a message is queued until every queued message is answered, including while the CLI opens. The thread agent's count of pending messages is the only source of this state.
- When the settings change, an idle thread agent restarts with the next message. A busy one finishes its queue first.
- A busy writer takes no second message: it's already writing its objective.
- A thread agent ends when its CLI exits, its workspace is deleted or the app quits. A writer also ends as soon as it's idle, and starting any thread but the plan ends the workspace's idle task and lesson agents.
- Busy, check and questions events and snapshots take their numbers (`seq`) from one counter under `Agents.mu`, so the numbers order them exactly as they happened. `SetQuestions` writes the form and `State` reads it under that lock too.

The calls that message an agent (`SendMessage`, `AnswerQuestions`, `RequestHint`, `WriteObjectiveNow`) return once the message is queued. They don't wait for the process to start. Their error means the message wasn't sent at all, for example because the thread name is invalid. Once a message is in the chat, anything that goes wrong with it is posted in that thread as a notice with status `failed`, and nowhere else:

- If the CLI doesn't open (it's missing or not signed in), the thread agent posts why once, however many messages were waiting. It drops them and ends, so the thread turns idle and the next message tries a fresh start.
- If a turn fails, its error is posted and the thread agent takes the next message. If the CLI exits, its error is posted, the queued messages are dropped and the next message starts a new thread agent.
- A writer has no chat, so the objective's page shows its failure.

To add a kind of thread:

1. `internal/workspace/thread.go`: a `ThreadKind`, its name in `Thread.String` and `ParseThread`, and a constructor like `WriterThread`.
2. `internal/agent/threads/prompts/<kind>.md`: its role, embedded and picked in `instructions` (`prompts.go`). The role can use `{{id}}` and `{{title}}`; `instructions` decides where the title comes from. If the learner talks in it, decide in `contextFor` what `[context]` it gets.
3. `internal/agent/threads/agents.go`: decide in `Agents.open` whether it resumes its conversation, in `queue` whether it takes a second message while busy, in `finishTurn` whether it ends once idle, and in `start` whether starting it ends idle tutors. The lifecycle tests in `agents_test.go` show how to check each.
4. `internal/mcp/tools.go`: add the kind to the `tools` lines of the tools it gets. Its instructions list them by themselves (`{{tools}}`, from `mcp.ToolNames`).
5. `TestInstructionsFillEveryPlaceholder` in `internal/agent/threads/prompts_test.go`: add a thread of the kind.
6. `docs/GLOSSARY.md`: the kind under **Thread**; and in the frontend, its name in `lib/workspace.ts` if the UI shows it.

### MCP tools

The agent changes the app's state only through MCP tools, built on the [official Go SDK](https://github.com/modelcontextprotocol/go-sdk) (imported as `mcpsdk` in `internal/mcp`, which is named `mcp` too). `mcp.Server` serves them over HTTP on `127.0.0.1`, with a random token in each thread's URL, so a thread can only reach its own workspace. The tool handlers write to the workspace and emit events. They get the sandbox runner and the link checker from the server. `mcp` doesn't import the agents: a thread's agent passes itself to `mcp.Server.URL` as the `mcp.UI` that shows its sandbox checks and questions, so the tools call back through that interface, and `mcp` could serve any agent.

`tools` in `internal/mcp/tools.go` lists every tool with the line its calls show as in the chat, if any, and the kinds of thread that get it:

- Every kind gets `get_state` (`state.go`).
- The chats (plan, task and lesson threads) also get `ask_user` (`plan.go`).
- The plan also gets `set_icon` and `propose_curriculum` (`plan.go`), and `set_toolchain` (`toolchain.go`). Task and lesson chats don't change the plan, and every tool's definition costs its thread tokens on each turn, so a thread gets only the tools its role uses.
- Writers also get `create_task` (`task.go`) and `create_lesson` (`lesson.go`), for their own objective only.

Each tool is a `*mcpsdk.Tool` with its name and description, a handler method on `threadTools`, and its input and output types, kept together. The SDK derives the input schema from the input type's `json` and `jsonschema` tags and rejects calls that don't match it. A handler that returns an error sends the error's text back to the agent, which fixes its call and tries again. `get_state` replies with JSON as text and has no output type: an output schema would cost every thread its size in tokens on each turn. To add a tool:

1. The file of its area in `internal/mcp` (`plan.go`, `task.go`, ...; a new one for a new area): the `*mcpsdk.Tool` (its description is the agent's instructions for it), the input and output types, and the handler method on `threadTools`.
2. `internal/mcp/tools.go`: a line in `tools` with the line the learner sees in the chat for each call ("Saved your notes"), or `hidden` if the calls are noise or show in their own UI, then the kinds that get it. A tool for the plan only is a line with `workspace.PlanKind`. Each thread's instructions list its tools from here, and the chat shows its calls by it (`mcp.ChatLine`).
3. The role prompts (`plan.md`, `writer.md`, ...) if one of them should call it at a set point. Say how to use the tool in its description and its fields' `jsonschema` tags, and keep each rule in one place: the prompt or the schema, not both. `shared.md` lists each thread's tools by itself (`{{tools}}`).
4. A test in `internal/mcp/tools_test.go` through `mcptest.Caller`, for what the handler checks beyond the schema.
5. If a handler changes what the workspace screen shows, emit `workspace:changed` or its own event.

`create_task` publishes a task only after it passes the quality gate in the sandbox. The reference solution has to pass every test, and the visible tests on their own, and the starter code has to compile and fail. The reference's two runs go at once, and the starter runs once they pass.

## Concurrency rules

### Lock order

Take locks in this order, never the reverse:

| When | Order |
| --- | --- |
| a thread agent posts to its chat or ends | `Agents.mu` → `transcript.mu` → `Workspace.mu` |
| a thread agent gets or drops its MCP server | `Agents.mu` → `mcp.Server.mu` → `Workspace.mu` |
| a workspace change reaches GitHub sync | `Workspace.mu` → `settings.Store.mu`, `scheduler.mu` (through `Store.OnChange`) |

`events.Emit` runs with `Agents.mu` and `transcript.mu` held, so an emitter must never block. `Agents.IsBusy` is lock-free, so code holding `Workspace.mu` may call it.

### Which writes commit

| Commit at once | Wait for the next commit or sync |
| --- | --- |
| lessons, tasks, plan approval, toolchains, the learner's mission and notes edits, a first pass, a regeneration | `Propose`, `SetIcon`, `AppendChat`, `RecordAttempt`, `SaveWork` |

A commit notifies `Store.OnChange` with `ChangeCommitted`, and GitHub syncs soon after (a milestone). The other writes notify `ChangeEdited`, if anything, and sync after a pause.

### Writer generations

Regenerating ends the running writers, but one may be in the middle of a tool call. `ClearUnsolved` bumps the workspace's writer generation (`Workspace.WriterGen`). A writer's MCP server keeps the generation it was made with (`mcp.Server.URL` replaces a stale one), and `create_lesson` and `create_task` save through `SaveLessonForGen` and `SaveTaskForGen`, which refuse an old generation under `Workspace.mu` with `ErrStaleWriter`.

### Hooks

Hooks are the calls that run up the import graph. Each holds one callback, set at wiring time.

| Hook | Set in | Runs | Calls |
| --- | --- | --- | --- |
| `workspace.Store.OnChange` | `app.newServices` | with `Workspace.mu` held, except `ChangeDeleted` | `github.Syncer.HandleWorkspaceChange` |
| `threads.Agents.OnIdle` | `app.newServices` | in its own goroutine | `github.Syncer.NotifyIdle` |
| `settings.Store.OnSyncModeChange` | `app.newServices` | when `Save` changes the sync mode | `github.Syncer.NotifySettingsChanged` |
| `sandbox.Runner.OnStartingChange` | `app.New` | when Docker Desktop starts or stops starting | emits `sandbox:changed` |
| `mcp.UI` | `mcp.Server.URL`, per thread | from a tool handler | `threads.Agents.StartCheck`, `SetQuestions` |
| `update.New`'s `onChange` | `main.go` | when the update state changes | emits `update:changed` |

A callback that runs with `Workspace.mu` held may only record and schedule: set a timer, take a lock that comes later in the order above. It must not open a workspace, run git or call back into `workspace`.

## Checks and the editor

**Run** and **Submit** call `TaskService.RunTests`. It saves the learner's code, runs the visible tests (plus the hidden ones on submit) in the sandbox and records the attempt. The sandbox images are built ahead, in the background, so the first test run is fast: when the app starts (`Services.Start`, for every unfinished workspace's plan language) and when the learner approves a plan. Reading a workspace never starts a build, since the frontend repeats reads freely. Once those startup builds finish, so old images' layers can still serve as their cache, the app removes the `tutortop-*` images that neither a built-in language nor the toolchain of an unfinished workspace uses (`Runner.RemoveUnusedImages`, `Store.ToolchainsInUse`): older builds of a changed Dockerfile, toolchains the tutor tried and dropped, and those of deleted and completed workspaces. A completed workspace's lessons need no sandbox; running a check there, or approving a plan with new objectives, builds its image again. If a workspace can't be read, it removes nothing.

Each run starts a fresh container, so nothing one run leaves behind reaches the next. The one exception is a toolchain's `cache` folder, such as Go's build cache: a workspace's runs keep it in a volume of their own (`Job.Cache`), so a run only compiles what changed. The quality gate's runs get no cache volume and start clean, and deleting a workspace removes its volumes (`Runner.RemoveCache`).

The editor's completions and errors come from a language server running in the task's sandbox image. Go doesn't read the LSP messages. It relays them between the server's stdio and the frontend, sending them out as `lsp:message` events and taking them in through `EditorService.SendLanguageServer` (`internal/editor`). The framing and the check that a new toolchain's server answers (`sandbox.ProbeLanguageServer`) are in `internal/sandbox/lsp.go`, as `set_toolchain` uses the check too.

GitHub Copilot's suggestions are optional, and off until the learner sets them up in Settings: **Install** downloads GitHub's Copilot language server into the XDG data dir (`tutortop/copilot`, with a `version` file), **Sign in with GitHub** runs GitHub's device sign-in, and a checkbox turns suggestions on (`Prefs.Copilot`). The server runs on the computer, not in the sandbox, as it must reach GitHub; one runs for the whole app, started on first use. Unlike the sandbox's language servers, Go speaks its protocol itself (`internal/copilot/server.go`), so the frontend makes plain calls: `useCopilot` registers a Monaco inline-completions provider that calls `CopilotService.Complete` with the file and cursor. Each suggestion is cut to the rest of the cursor's line (`oneLine`), so Copilot helps with syntax but doesn't write the solution. As in GitHub's own plugins (copilot.vim, and Zed's integration), the editor tells the server which file is in front (`Focus`), which suggestions were shown (`Shown`) and accepted (`Accepted`, which reports a cut suggestion as partly accepted), and closes the files when the learner leaves the task (`CloseFiles`). Install checks the download against the SHA-256 GitHub publishes for it. Sign-in is stored by the server where GitHub's other editor plugins keep it, so an account signed in for one of them is signed in here too.

### Languages

A toolchain says how one language's tests run in the sandbox and how their results are read (`sandbox.Toolchain`). Every toolchain is made from a spec (`sandbox.ToolchainSpec`), which validates it, appends the lines that make the image run as user 1000 in `/work` with no entrypoint of its own, and tags the image with a hash of its Dockerfile, so a changed Dockerfile builds a fresh image. The built-in specs ship in `internal/sandbox/builtins/<language>.yaml`. Any other language is set up by the tutor with `set_toolchain` and saved in the workspace as `.tutortop/toolchains/<language>.yaml` (`internal/workspace/toolchains.go`); its tests must write a JUnit report. A spec's last two fields (`report` and `cache`) are only for the built-ins: `set_toolchain`'s schema leaves them out. A spec may raise a check's memory (`memory_mb`) and time (`timeout_seconds`) up to the caps in `internal/sandbox/toolchain.go`, for tools that need more; `set_toolchain`'s description tells the tutor the defaults and the caps.

To add a built-in language:

1. `internal/sandbox/builtins/<language>.yaml`, named after its `language`. Its Dockerfile installs the language, the test framework and a language server, like the others. Set `report` to how its test command reports results: `junit`, with the report in `/tmp/junit.xml` and what each test printed in its `<system-out>` and `<system-err>`, or `go-json`. Set `cache` to a folder worth keeping between a workspace's runs, such as a compiler's cache.
2. A framework that writes JUnit needs nothing more, as Python shows. One with its own format needs a `reportFormat` constant and its name in `reportFormats`, and a case for it in `Toolchain.script` (runs the tests), `parse` (reads the results) and `readable` (turns the output into text for the learner), tested on recorded output in `internal/sandbox` (see `TestRunGo` and `TestParseJUnit`).
3. `internal/agent/threads/prompts/writer.md`, under "Language conventions": a line `- **<Name> <version>**: …` saying how its tasks are laid out. The prompts' lists of built-in languages (`{{builtins}}`) and `set_toolchain`'s description fill themselves in from `sandbox.BuiltinLanguages`.
4. The `jsonschema` struct tags in `internal/mcp`, `internal/workspace` and `internal/sandbox` that list the other built-ins (such as `Curriculum.Language` in `internal/workspace/curriculum.go`): tags can't be filled in, so add the name by hand.
5. Search the prompts for its name: "Other languages" in `plan.md` gives R, Rust and JavaScript as examples of languages the app doesn't ship.
6. `internal/workspace/icons.go`: a picture in `icons`, if there's none for it.
7. Test fixtures, which fail until they're added: a file with a type error in `TestLanguageServers` (`internal/sandbox/lsp_test.go`), and the ReverseWords task in `words` (`internal/app/e2e_test.go`), which the benchmarks use.

A workspace whose tutor set the language up before it was built in keeps its own toolchain: `Workspace.Toolchain` looks in the workspace first, because that workspace's tasks passed the quality gate with it. `set_toolchain` refuses to set up a built-in language anew.
