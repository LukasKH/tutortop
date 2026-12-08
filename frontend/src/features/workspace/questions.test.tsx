// @vitest-environment jsdom
import { afterEach, describe, expect, test, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QuestionsForm } from "@/features/workspace/questions";

afterEach(cleanup);

const form = {
  thread: "plan",
  questions: [
    { id: "why", question: "Why Go?" },
    { id: "know", question: "What do you know?" },
  ],
};

function show(askExtra?: boolean) {
  const onAnswer = vi.fn(async () => {});
  render(<QuestionsForm form={form} layout="page" askExtra={askExtra} onAnswer={onAnswer} onDismiss={() => {}} />);
  return onAnswer;
}

const send = () => screen.getByRole("button", { name: "Send" }) as HTMLButtonElement;
const type = (label: string | RegExp, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });

describe("QuestionsForm", () => {
  test("has no open box unless asked for one", async () => {
    const onAnswer = show();
    expect(screen.queryByLabelText(/Anything else/)).toBeNull();
    type("Why Go?", "servers");
    type("What do you know?", "Python");
    fireEvent.click(send());
    await waitFor(() => expect(onAnswer).toHaveBeenCalledWith({ why: "servers", know: "Python" }, ""));
  });

  test("the open box is optional and sent trimmed with the answers", async () => {
    const onAnswer = show(true);
    type(/Anything else/, "  Use the Go tour  ");
    expect(send().disabled).toBe(true); // the questions still need answers

    type("Why Go?", "servers");
    type("What do you know?", "Python");
    expect(send().disabled).toBe(false);
    fireEvent.click(send());
    await waitFor(() => expect(onAnswer).toHaveBeenCalledWith({ why: "servers", know: "Python" }, "Use the Go tour"));
  });

  test("sends with the open box left empty", async () => {
    const onAnswer = show(true);
    type("Why Go?", "servers");
    type("What do you know?", "Python");
    fireEvent.click(send());
    await waitFor(() => expect(onAnswer).toHaveBeenCalledWith({ why: "servers", know: "Python" }, ""));
  });
});
