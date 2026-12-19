import { describe, expect, it } from "vitest";

import {
  codexAutomationGuardFormFromAPI,
  codexAutomationGuardToAPI,
  defaultCodexAutomationGuardForm,
} from "../groupsCodexAutomationGuard";

describe("groupsCodexAutomationGuard", () => {
  it("starts with everything off and the goal forwarded at medium", () => {
    expect(defaultCodexAutomationGuardForm()).toEqual({
      codex_filter_goal: false,
      codex_filter_goal_effort: "medium",
      codex_exec_serial: false,
      codex_subagent_serial: false,
    });
    expect(codexAutomationGuardFormFromAPI({})).toEqual(defaultCodexAutomationGuardForm());
  });

  it("reads the stored settings and shows an empty or unknown goal effort as the default", () => {
    expect(
      codexAutomationGuardFormFromAPI({
        codex_filter_goal: true,
        codex_filter_goal_effort: "HIGH",
        codex_exec_serial: true,
        codex_subagent_serial: true,
      }),
    ).toEqual({
      codex_filter_goal: true,
      codex_filter_goal_effort: "high",
      codex_exec_serial: true,
      codex_subagent_serial: true,
    });
    expect(
      codexAutomationGuardFormFromAPI({ codex_filter_goal_effort: "" }).codex_filter_goal_effort,
    ).toBe("medium");
    expect(
      codexAutomationGuardFormFromAPI({ codex_filter_goal_effort: "minimal" })
        .codex_filter_goal_effort,
    ).toBe("medium");
  });

  it("submits the default goal effort as empty and another choice as is", () => {
    const form = {
      codex_filter_goal: true,
      codex_filter_goal_effort: "medium",
      codex_exec_serial: true,
      codex_subagent_serial: false,
    };
    expect(codexAutomationGuardToAPI(true, form)).toEqual({
      codex_filter_goal: true,
      codex_filter_goal_effort: "",
      codex_exec_serial: true,
      codex_subagent_serial: false,
    });
    expect(
      codexAutomationGuardToAPI(true, { ...form, codex_filter_goal_effort: "low" })
        .codex_filter_goal_effort,
    ).toBe("low");
  });

  it("submits everything off for platforms without Codex", () => {
    expect(
      codexAutomationGuardToAPI(false, {
        codex_filter_goal: true,
        codex_filter_goal_effort: "high",
        codex_exec_serial: true,
        codex_subagent_serial: true,
      }),
    ).toEqual({
      codex_filter_goal: false,
      codex_filter_goal_effort: "",
      codex_exec_serial: false,
      codex_subagent_serial: false,
    });
  });
});
