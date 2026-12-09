// @vitest-environment jsdom
import { beforeEach, expect, test, vi } from "vitest";
import { act, renderHook } from "@testing-library/react";
import { ProviderID, type Diagnosis, type Environment, type Model, type Prefs } from "@/lib/api";

// The backend's settings service, faked. Each test loads a fresh agents module, so its session cache starts empty.
const { service } = vi.hoisted(() => ({
  service: { Models: vi.fn(), Diagnose: vi.fn(), Environment: vi.fn() },
}));
vi.mock("@/lib/api", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/lib/api")>()), SettingsService: service }));

let agents: typeof import("@/lib/agents");

beforeEach(async () => {
  vi.resetModules();
  vi.resetAllMocks();
  agents = await import("@/lib/agents");
});

const model = (id: string): Model => ({ id, name: id, efforts: [] });
const env = (path: string): Environment => ({
  providers: [{ id: ProviderID.Codex, name: "Codex", binary: "codex", installed: true, path }],
  sandboxOk: true,
  root: "",
  defaultRoot: "",
  rootFromEnv: false,
});
const prefs = (over: Partial<Prefs> = {}): Prefs => ({ agent: ProviderID.Codex, models: null, agents: null, copilot: false, ...over });

test("models load once per agent, and callers asking meanwhile share the request", async () => {
  service.Models.mockImplementation(async (agent: string) => [model(`${agent}-1`)]);
  const [a, b] = await Promise.all([agents.loadModels(ProviderID.Codex), agents.loadModels(ProviderID.Codex)]);
  expect(a).toEqual([model("codex-1")]);
  expect(b).toBe(a);
  expect(await agents.loadModels(ProviderID.Codex)).toBe(a);
  expect(await agents.loadModels(ProviderID.Claude)).toEqual([model("claude-1")]);
  expect(service.Models).toHaveBeenCalledTimes(2);
});

test("a check runs once for callers asking meanwhile, and its models replace the loaded ones", async () => {
  service.Models.mockResolvedValue([model("old")]);
  await agents.loadModels(ProviderID.Codex);
  let answer!: (c: Diagnosis) => void;
  service.Diagnose.mockReturnValue(new Promise<Diagnosis>((r) => (answer = r)));
  const checking = renderHook(() => agents.useDiagnosing(ProviderID.Codex));

  let first!: Promise<Diagnosis>;
  let second!: Promise<Diagnosis>;
  act(() => {
    first = agents.diagnoseAgent(ProviderID.Codex, "/bin/codex");
    second = agents.diagnoseAgent(ProviderID.Codex, "/bin/codex");
  });
  expect(second).toBe(first);
  expect(service.Diagnose).toHaveBeenCalledTimes(1);
  expect(checking.result.current).toBe(true);

  await act(async () => {
    answer({ models: [model("new")] });
    await first;
  });
  expect(checking.result.current).toBe(false);
  expect(await agents.loadModels(ProviderID.Codex)).toEqual([model("new")]);
  expect(service.Models).toHaveBeenCalledTimes(1);
});

test("a check with a problem drops the agent's models, so they're asked again", async () => {
  service.Models.mockResolvedValue([model("old")]);
  await agents.loadModels(ProviderID.Codex);
  service.Diagnose.mockResolvedValue({ problem: "not signed in" });
  await agents.diagnoseAgent(ProviderID.Codex, "/bin/codex");

  const models = renderHook(() => agents.useModels(ProviderID.Codex));
  expect(models.result.current).toBeNull();
  service.Models.mockResolvedValue([model("again")]);
  expect(await agents.loadModels(ProviderID.Codex)).toEqual([model("again")]);
});

test("models are dropped when the agent's CLI moves", async () => {
  service.Environment.mockResolvedValue(env("/old/codex"));
  await agents.checkEnvironment();
  service.Models.mockResolvedValue([model("old")]);
  await agents.loadModels(ProviderID.Codex);

  await agents.checkEnvironment(); // same CLI: kept
  expect(await agents.loadModels(ProviderID.Codex)).toEqual([model("old")]);

  service.Environment.mockResolvedValue(env("/new/codex"));
  await agents.checkEnvironment();
  service.Models.mockResolvedValue([model("new")]);
  expect(await agents.loadModels(ProviderID.Codex)).toEqual([model("new")]);
  expect(service.Models).toHaveBeenCalledTimes(2);
});

test("out-of-order checkEnvironment replies don't overwrite a newer path, and moving cancels in-flight probes", async () => {
  service.Environment.mockResolvedValueOnce(env("/old/codex"));
  await agents.checkEnvironment();

  let resolveCheck!: (c: Diagnosis) => void;
  service.Diagnose.mockReturnValueOnce(new Promise<Diagnosis>((r) => (resolveCheck = r)));
  let resolveModels!: (m: Model[]) => void;
  service.Models.mockReturnValueOnce(new Promise<Model[]>((r) => (resolveModels = r)));

  const checking = renderHook(() => agents.useDiagnosing(ProviderID.Codex));
  const models = renderHook(() => agents.useModels(ProviderID.Codex));
  let checkPromise!: Promise<Diagnosis>;
  let loadPromise!: Promise<Model[]>;
  act(() => {
    checkPromise = agents.diagnoseAgent(ProviderID.Codex, "/old/codex");
    loadPromise = agents.loadModels(ProviderID.Codex);
  });
  expect(checking.result.current).toBe(true);

  let resolveSlow!: (e: Environment) => void;
  let resolveFast!: (e: Environment) => void;
  service.Environment.mockReturnValueOnce(new Promise<Environment>((r) => (resolveSlow = r))).mockReturnValueOnce(
    new Promise<Environment>((r) => (resolveFast = r)),
  );
  const slow = agents.checkEnvironment();
  const fast = agents.checkEnvironment();

  // Newer reply: CLI moved to a broken path (no longer installed).
  await act(async () => {
    resolveFast({ ...env(""), providers: [{ id: ProviderID.Codex, name: "Codex", binary: "codex", installed: false, path: "" }] });
    await fast;
  });
  expect(checking.result.current).toBe(false);

  // Older checkEnvironment, diagnoseAgent, and loadModels resolving later must not write back stale data.
  await act(async () => {
    resolveSlow(env("/old/codex"));
    resolveCheck({ models: [model("stale-check")] });
    resolveModels([model("stale-load")]);
    await Promise.all([slow, checkPromise, loadPromise]);
  });
  expect(renderHook(() => agents.useEnvironment()).result.current?.providers?.[0]?.path).toBe("");
  expect(models.result.current).toBeNull();
});

test("a newer diagnoseAgent supersedes an older one for another path", async () => {
  let resolveOld!: (c: Diagnosis) => void;
  let resolveNew!: (c: Diagnosis) => void;
  service.Diagnose.mockReturnValueOnce(new Promise<Diagnosis>((r) => (resolveOld = r))).mockReturnValueOnce(new Promise<Diagnosis>((r) => (resolveNew = r)));
  const checking = renderHook(() => agents.useDiagnosing(ProviderID.Codex));
  const models = renderHook(() => agents.useModels(ProviderID.Codex));

  let oldP!: Promise<Diagnosis>;
  let newP!: Promise<Diagnosis>;
  act(() => {
    oldP = agents.diagnoseAgent(ProviderID.Codex, "/old/codex");
    newP = agents.diagnoseAgent(ProviderID.Codex, "/new/codex");
  });

  await act(async () => {
    resolveOld({ models: [model("old")] });
    await oldP;
  });
  expect(checking.result.current).toBe(true);
  expect(models.result.current).toBeNull();

  await act(async () => {
    resolveNew({ models: [model("new")] });
    await newP;
  });
  expect(checking.result.current).toBe(false);
  expect(models.result.current).toEqual([model("new")]);
});

test("agents switched off leave the picker, except the tutor's own", () => {
  const s = prefs({ agents: { claude: { off: true, path: "" }, codex: { off: true, path: "" } } });
  expect(agents.agentOn(s, ProviderID.Claude)).toBe(false);
  expect(agents.agentOn(s, ProviderID.Codex)).toBe(true);
  expect(agents.agentOn(s, ProviderID.Antigravity)).toBe(true);
});

test("the tutor's label names the agent, model and reasoning", () => {
  const providers = env("/bin/codex").providers!;
  const models: Model[] = [
    { id: "gpt", name: "GPT", efforts: [], defaultEffort: "medium" },
    { id: "mini", name: "Mini", efforts: [] },
  ];
  expect(agents.tutorLabel(prefs({ models: { codex: { model: "mini", effort: "xhigh" } } }), providers, models)).toBe("Codex · Mini · Extra high");
  // No choice: the agent's default model and its default effort.
  expect(agents.tutorLabel(prefs(), providers, models)).toBe("Codex · GPT · Medium");
  // Before the lists load: the ids as saved.
  expect(agents.tutorLabel(prefs({ models: { codex: { model: "mini", effort: "" } } }), [], null)).toBe("codex · mini");
});

test("needsSetup waits while Docker Desktop is starting, unless no agent is installed", () => {
  expect(agents.needsSetup({ ...env("/bin/codex"), sandboxOk: false, sandboxStarting: true })).toBe(false);
  expect(agents.needsSetup({ ...env("/bin/codex"), sandboxOk: false, sandboxStarting: false })).toBe(true);
  expect(agents.needsSetup({ ...env(""), providers: [], sandboxOk: false, sandboxStarting: true })).toBe(true);
});
