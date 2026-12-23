import { describe, expect, it } from "vitest";

import {
  codexAutomationGuardFormFromAPI,
  codexAutomationGuardToAPI,
  defaultCodexAutomationGuardForm,
} from "../groupsCodexAutomationGuard";

const turnLimitOff = {
  codex_turn_limit: false,
  codex_turn_limit_minutes: 30,
  codex_turn_limit_effort: "low",
  codex_disable_computer_use: false,
};

describe("groupsCodexAutomationGuard", () => {
  it("starts with everything off and the goal forwarded at medium", () => {
    expect(defaultCodexAutomationGuardForm()).toEqual({
      codex_filter_goal: false,
      codex_filter_goal_effort: "medium",
      codex_exec_serial: false,
      codex_subagent_serial: false,
      ...turnLimitOff,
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
      ...turnLimitOff,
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
      ...turnLimitOff,
    };
    expect(codexAutomationGuardToAPI(true, form)).toEqual({
      codex_filter_goal: true,
      codex_filter_goal_effort: "",
      codex_exec_serial: true,
      codex_subagent_serial: false,
      ...turnLimitOff,
      codex_turn_limit_effort: "",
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
        codex_turn_limit: true,
        codex_turn_limit_minutes: 45,
        codex_turn_limit_effort: "medium",
        codex_disable_computer_use: true,
      }),
    ).toEqual({
      codex_filter_goal: false,
      codex_filter_goal_effort: "",
      codex_exec_serial: false,
      codex_subagent_serial: false,
      codex_turn_limit: false,
      codex_turn_limit_minutes: 30,
      codex_turn_limit_effort: "",
      codex_disable_computer_use: false,
    });
  });

  it("reads and submits the turn limit and the computer-control switch", () => {
    const stored = {
      codex_turn_limit: true,
      codex_turn_limit_minutes: 45,
      codex_turn_limit_effort: "medium",
      codex_disable_computer_use: true,
    };
    const form = codexAutomationGuardFormFromAPI(stored);
    expect(form).toMatchObject(stored);
    expect(codexAutomationGuardToAPI(true, form)).toMatchObject(stored);
    expect(
      codexAutomationGuardFormFromAPI({ codex_turn_limit_effort: "" }).codex_turn_limit_effort,
    ).toBe("low");
  });

  it("does not let a hidden, unusable minutes value block saving", () => {
    const form = { ...defaultCodexAutomationGuardForm(), codex_turn_limit_minutes: "" as unknown as number };
    expect(codexAutomationGuardToAPI(true, form).codex_turn_limit_minutes).toBe(30);
    // 开着的时候不替管理员改数字，由输入框和后端报错。
    expect(
      codexAutomationGuardToAPI(true, { ...form, codex_turn_limit: true, codex_turn_limit_minutes: 3 })
        .codex_turn_limit_minutes,
    ).toBe(3);
  });
});
