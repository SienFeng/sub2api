// Codex 无人值守管控（分组设置）：表单状态与接口字段的换算。
// 都不拒绝请求、不回固定文字：Goal 自动续跑的回合改成普通请求按选定档位转发（第二个自动回合前目标转为“已暂停”），
// codex exec 与子代理请求排队逐个转发。
import {
  codexFilterGoalDefaultEffort,
  codexModeFilterEffortFromAPI,
  codexModeFilterEffortToAPI,
} from "./groupsReasoningEffort";

export interface CodexAutomationGuardFormState {
  codex_filter_goal: boolean;
  codex_filter_goal_effort: string;
  codex_exec_serial: boolean;
  codex_subagent_serial: boolean;
}

export interface CodexAutomationGuardAPIFields {
  codex_filter_goal?: boolean;
  codex_filter_goal_effort?: string;
  codex_exec_serial?: boolean;
  codex_subagent_serial?: boolean;
}

export function defaultCodexAutomationGuardForm(): CodexAutomationGuardFormState {
  return {
    codex_filter_goal: false,
    codex_filter_goal_effort: codexFilterGoalDefaultEffort,
    codex_exec_serial: false,
    codex_subagent_serial: false,
  };
}

export function codexAutomationGuardFormFromAPI(
  group: CodexAutomationGuardAPIFields,
): CodexAutomationGuardFormState {
  return {
    codex_filter_goal: group.codex_filter_goal ?? false,
    codex_filter_goal_effort: codexModeFilterEffortFromAPI(
      group.codex_filter_goal_effort,
      codexFilterGoalDefaultEffort,
    ),
    codex_exec_serial: group.codex_exec_serial ?? false,
    codex_subagent_serial: group.codex_subagent_serial ?? false,
  };
}

// 不支持的平台（非 OpenAI / Composite）一律提交关闭，与后端的清理规则一致；
// 转发档位选的是默认档位时提交空字符串，库里只记管理员另选的档位。
export function codexAutomationGuardToAPI(
  supported: boolean,
  form: CodexAutomationGuardFormState,
): Required<CodexAutomationGuardAPIFields> {
  return {
    codex_filter_goal: supported && form.codex_filter_goal,
    codex_filter_goal_effort: codexModeFilterEffortToAPI(
      supported,
      form.codex_filter_goal_effort,
      codexFilterGoalDefaultEffort,
    ),
    codex_exec_serial: supported && form.codex_exec_serial,
    codex_subagent_serial: supported && form.codex_subagent_serial,
  };
}
