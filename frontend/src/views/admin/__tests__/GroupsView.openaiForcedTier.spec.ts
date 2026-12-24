import { defineComponent, h } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import { createPinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminGroup } from "@/types";
import GroupsView from "@/views/admin/GroupsView.vue";

const {
  listGroups,
  getModelAllowlistCandidates,
  getUsageSummary,
  getCapacitySummary,
  getLiveCapability,
  createGroup,
  updateGroup,
} = vi.hoisted(() => ({
  listGroups: vi.fn(),
  getModelAllowlistCandidates: vi.fn(),
  getUsageSummary: vi.fn(),
  getCapacitySummary: vi.fn(),
  getLiveCapability: vi.fn(),
  createGroup: vi.fn(),
  updateGroup: vi.fn(),
}));

vi.mock("@/api/admin", () => ({
  adminAPI: {
    groups: {
      list: listGroups,
      getAll: vi.fn(),
      getModelAllowlistCandidates,
      getUsageSummary,
      getCapacitySummary,
      getLiveCapability,
      create: createGroup,
      update: updateGroup,
      delete: vi.fn(),
      duplicate: vi.fn(),
      updateSortOrder: vi.fn(),
    },
    accounts: {
      list: vi.fn(),
      getById: vi.fn(),
    },
  },
}));

const { getModelDefaultPricing } = vi.hoisted(() => ({ getModelDefaultPricing: vi.fn(async () => ({ found: false })) }));
vi.mock("@/api/admin/channels", () => ({ default: { getModelDefaultPricing } }));

vi.mock("@/stores/app", () => ({
  useAppStore: () => ({
    showError: vi.fn(),
    showSuccess: vi.fn(),
  }),
}));

vi.mock("@/stores/onboarding", () => ({
  useOnboardingStore: () => ({
    isCurrentStep: vi.fn(() => false),
    nextStep: vi.fn(),
  }),
}));

vi.mock("vue-i18n", async () => {
  const actual = await vi.importActual<typeof import("vue-i18n")>("vue-i18n");
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key }),
  };
});

const sourceGroup = {
  id: 42,
  name: "OpenAI",
  description: null,
  platform: "openai",
  rate_multiplier: 1,
  rpm_limit: 0,
  is_exclusive: false,
  status: "active",
  subscription_type: "standard",
  daily_limit_usd: null,
  weekly_limit_usd: null,
  monthly_limit_usd: null,
  long_context_pricing_enabled: true,
  openai_sub_long_context_pricing: false,
  openai_long_context_threshold: 0,
  force_openai_fast: false,
  force_openai_ultrafast: false,
  free_openai_fast: false,
  codex_filter_ultra: false,
  codex_filter_persistent: false,
  codex_filter_ultra_effort: "",
  codex_filter_persistent_effort: "",
  codex_filter_goal: false,
  codex_filter_goal_effort: "",
  codex_exec_serial: false,
  codex_subagent_serial: false,
  model_pricing: [],
  profit_control_enabled: false,
  profit_min_margin: 0,
  profit_safety_buffer: 0,
  allow_image_generation: false,
  allow_batch_image_generation: false,
  image_rate_independent: false,
  image_rate_multiplier: 1,
  batch_image_discount_multiplier: 0.5,
  batch_image_hold_multiplier: 0.6,
  image_price_1k: null,
  image_price_2k: null,
  image_price_4k: null,
  video_rate_independent: false,
  video_rate_multiplier: 1,
  video_price_480p: null,
  video_price_720p: null,
  video_price_1080p: null,
  web_search_price_per_call: null,
  search_price_per_1k: null,
  audio_realtime_price_per_min: null,
  audio_tts_price_per_million_chars: null,
  audio_stt_price_per_hour: null,
  peak_rate_enabled: false,
  peak_start: "",
  peak_end: "",
  peak_rate_multiplier: 1,
  claude_code_only: false,
  fallback_group_id: null,
  fallback_group_id_on_invalid_request: null,
  allow_messages_dispatch: false,
  allow_live: false,
  require_oauth_only: false,
  require_privacy_set: false,
  created_at: "2026-09-05T00:00:00Z",
  updated_at: "2026-09-05T00:00:00Z",
  model_routing: null,
  model_routing_enabled: false,
  mcp_xml_inject: true,
  supported_model_scopes: [],
  account_count: 1,
  active_account_count: 1,
  rate_limited_account_count: 0,
  models_list_config: undefined,
  codex_models_manifest_config: {
    enabled: false,
    account_ids: [],
    fallback_to_scheduler: false,
  },
  sort_order: 10,
} satisfies AdminGroup;

const AppLayoutStub = defineComponent({
  template: "<main><slot /></main>",
});

const TablePageLayoutStub = defineComponent({
  template: '<section><slot name="filters" /><slot name="table" /><slot name="pagination" /></section>',
});

const DataTableStub = defineComponent({
  props: {
    data: { type: Array, default: () => [] },
  },
  template: '<div><div v-if="data.length"><slot name="cell-actions" :row="data[0]" /></div></div>',
});

const BaseDialogStub = defineComponent({
  props: {
    show: { type: Boolean, default: false },
  },
  template: '<div v-if="show"><slot /><slot name="footer" /></div>',
});

// 表单提交前会调用这些子组件的 validate()，自动桩不提供该方法。
const ValidatingFieldStub = defineComponent({
  setup(_, { expose }) {
    expose({ validate: () => true, resetValidation: () => undefined });
    return () => h("div");
  },
});

const mountView = () =>
  mount(GroupsView, {
    global: {
      plugins: [createPinia()],
      stubs: {
        AppLayout: AppLayoutStub,
        TablePageLayout: TablePageLayoutStub,
        DataTable: DataTableStub,
        Pagination: true,
        BaseDialog: BaseDialogStub,
        ConfirmDialog: true,
        EmptyState: true,
        Select: true,
        PlatformIcon: true,
        Icon: true,
        GroupCapacityBadge: true,
        GroupRateMultipliersModal: true,
        GroupRPMOverridesModal: true,
        ReasoningEffortPolicyFields: ValidatingFieldStub,
        CodexManifestAccountsField: ValidatingFieldStub,
        PricingEntryCard: true,
        VueDraggable: true,
      },
    },
  });

const openEditDialog = async (group: AdminGroup) => {
  listGroups.mockResolvedValue({
    items: [group],
    total: 1,
    page: 1,
    page_size: 20,
    pages: 1,
  });
  const wrapper = mountView();
  await flushPromises();
  const editButton = wrapper
    .findAll("button")
    .find((button) => button.text().includes("common.edit"));
  expect(editButton).toBeTruthy();
  await editButton!.trigger("click");
  await flushPromises();
  return wrapper;
};

const toggle = (
  wrapper: ReturnType<typeof mountView>,
  name: "fast" | "ultrafast",
) => wrapper.get(`[data-testid="edit-force-openai-${name}"]`);

const isOn = (wrapper: ReturnType<typeof mountView>, name: "fast" | "ultrafast") =>
  toggle(wrapper, name).attributes("aria-checked") === "true";

const submit = async (wrapper: ReturnType<typeof mountView>) => {
  await wrapper.get("#edit-group-form").trigger("submit");
  await flushPromises();
  expect(updateGroup).toHaveBeenCalledTimes(1);
  expect(updateGroup.mock.calls[0][0]).toBe(sourceGroup.id);
  return updateGroup.mock.calls[0][1];
};

describe("GroupsView OpenAI forced service tier", () => {
  beforeEach(() => {
    localStorage.clear();
    listGroups.mockReset();
    getModelAllowlistCandidates.mockReset();
    getUsageSummary.mockReset();
    getCapacitySummary.mockReset();
    getLiveCapability.mockReset();
    createGroup.mockReset();
    updateGroup.mockReset();

    getModelAllowlistCandidates.mockResolvedValue([]);
    getUsageSummary.mockResolvedValue([]);
    getCapacitySummary.mockResolvedValue([]);
    getLiveCapability.mockResolvedValue({ supported: false });
    updateGroup.mockResolvedValue({});
  });

  it("shows both switches off for a group that follows the client", async () => {
    const wrapper = await openEditDialog(sourceGroup);

    expect(isOn(wrapper, "fast")).toBe(false);
    expect(isOn(wrapper, "ultrafast")).toBe(false);

    wrapper.unmount();
  });

  it.each([
    [{ force_openai_fast: true, force_openai_ultrafast: false }],
    [{ force_openai_fast: false, force_openai_ultrafast: true }],
    [{ force_openai_fast: true, force_openai_ultrafast: true }],
  ])("loads and resaves the stored flags %o unchanged", async (flags) => {
    const wrapper = await openEditDialog({ ...sourceGroup, ...flags });

    expect(isOn(wrapper, "fast")).toBe(flags.force_openai_fast);
    expect(isOn(wrapper, "ultrafast")).toBe(flags.force_openai_ultrafast);
    expect(await submit(wrapper)).toMatchObject(flags);

    wrapper.unmount();
  });

  it("turning on Ultra Fast keeps Force Fast as the fallback for other models", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      force_openai_fast: true,
    });

    await toggle(wrapper, "ultrafast").trigger("click");
    expect(isOn(wrapper, "fast")).toBe(true);
    expect(isOn(wrapper, "ultrafast")).toBe(true);

    expect(await submit(wrapper)).toMatchObject({
      force_openai_fast: true,
      force_openai_ultrafast: true,
    });

    wrapper.unmount();
  });

  it("the two switches toggle independently", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      force_openai_fast: true,
      force_openai_ultrafast: true,
    });

    await toggle(wrapper, "fast").trigger("click");
    expect(isOn(wrapper, "fast")).toBe(false);
    expect(isOn(wrapper, "ultrafast")).toBe(true);

    expect(await submit(wrapper)).toMatchObject({
      force_openai_fast: false,
      force_openai_ultrafast: true,
    });

    wrapper.unmount();
  });

  it("clears both flags when both switches are turned off", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      force_openai_fast: true,
      force_openai_ultrafast: true,
    });

    await toggle(wrapper, "fast").trigger("click");
    await toggle(wrapper, "ultrafast").trigger("click");

    expect(await submit(wrapper)).toMatchObject({
      force_openai_fast: false,
      force_openai_ultrafast: false,
    });

    wrapper.unmount();
  });
});

const codexFilter = (
  wrapper: ReturnType<typeof mountView>,
  name: "ultra" | "persistent" | "goal",
) => wrapper.find(`[data-testid="edit-codex-filter-${name}"]`);

// Select 被替换成桩组件，直接读它的 props、发 update:modelValue 模拟选择。
const codexFilterEffort = (
  wrapper: ReturnType<typeof mountView>,
  name: "ultra" | "persistent" | "goal",
) => wrapper.findComponent(`[data-testid="edit-codex-filter-${name}-effort"]`);

describe("GroupsView Codex mode filters", () => {
  beforeEach(() => {
    localStorage.clear();
    listGroups.mockReset();
    getModelAllowlistCandidates.mockReset();
    getUsageSummary.mockReset();
    getCapacitySummary.mockReset();
    getLiveCapability.mockReset();
    createGroup.mockReset();
    updateGroup.mockReset();

    getModelAllowlistCandidates.mockResolvedValue([]);
    getUsageSummary.mockResolvedValue([]);
    getCapacitySummary.mockResolvedValue([]);
    getLiveCapability.mockResolvedValue({ supported: false });
    updateGroup.mockResolvedValue({});
  });

  it("loads the stored filters and resaves them unchanged", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      codex_filter_ultra: true,
      codex_filter_persistent: false,
    });

    expect(codexFilter(wrapper, "ultra").attributes("aria-checked")).toBe("true");
    expect(codexFilter(wrapper, "persistent").attributes("aria-checked")).toBe("false");
    expect(await submit(wrapper)).toMatchObject({
      codex_filter_ultra: true,
      codex_filter_persistent: false,
    });

    wrapper.unmount();
  });

  it("turns each filter on independently", async () => {
    const wrapper = await openEditDialog(sourceGroup);

    await codexFilter(wrapper, "persistent").trigger("click");
    expect(codexFilter(wrapper, "ultra").attributes("aria-checked")).toBe("false");
    expect(codexFilter(wrapper, "persistent").attributes("aria-checked")).toBe("true");

    expect(await submit(wrapper)).toMatchObject({
      codex_filter_ultra: false,
      codex_filter_persistent: true,
    });

    wrapper.unmount();
  });

  it("hides the filters and submits them off for groups outside OpenAI", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      platform: "anthropic",
      codex_filter_ultra: true,
      codex_filter_persistent: true,
      codex_filter_ultra_effort: "high",
      codex_filter_persistent_effort: "low",
    });

    expect(codexFilter(wrapper, "ultra").exists()).toBe(false);
    expect(codexFilter(wrapper, "persistent").exists()).toBe(false);
    expect(codexFilterEffort(wrapper, "ultra").exists()).toBe(false);
    expect(await submit(wrapper)).toMatchObject({
      codex_filter_ultra: false,
      codex_filter_persistent: false,
      codex_filter_ultra_effort: "",
      codex_filter_persistent_effort: "",
    });

    wrapper.unmount();
  });

  it("shows the forward effort only while its filter is on and saves the choice", async () => {
    const wrapper = await openEditDialog(sourceGroup);

    expect(codexFilterEffort(wrapper, "ultra").exists()).toBe(false);
    expect(codexFilterEffort(wrapper, "persistent").exists()).toBe(false);

    await codexFilter(wrapper, "ultra").trigger("click");
    const ultra = codexFilterEffort(wrapper, "ultra");
    expect(ultra.exists()).toBe(true);
    expect(codexFilterEffort(wrapper, "persistent").exists()).toBe(false);
    expect(ultra.props("modelValue")).toBe("xhigh");
    expect(
      (ultra.props("options") as Array<{ value: string; label: string }>).map((option) => option.label),
    ).toEqual(["Low", "Medium", "High", "XHigh", "Max"]);

    ultra.vm.$emit("update:modelValue", "high");
    await flushPromises();

    expect(await submit(wrapper)).toMatchObject({
      codex_filter_ultra: true,
      codex_filter_ultra_effort: "high",
      codex_filter_persistent_effort: "",
    });

    wrapper.unmount();
  });

  it("loads stored forward efforts and submits the default as empty", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      codex_filter_ultra: true,
      codex_filter_persistent: true,
      codex_filter_ultra_effort: "max",
      codex_filter_persistent_effort: "low",
    });

    expect(codexFilterEffort(wrapper, "ultra").props("modelValue")).toBe("max");
    const persistent = codexFilterEffort(wrapper, "persistent");
    expect(persistent.props("modelValue")).toBe("low");

    persistent.vm.$emit("update:modelValue", "medium");
    await flushPromises();

    expect(await submit(wrapper)).toMatchObject({
      codex_filter_ultra_effort: "max",
      codex_filter_persistent_effort: "",
    });

    wrapper.unmount();
  });

  it("filters Goal with its own forward effort, medium by default", async () => {
    const wrapper = await openEditDialog(sourceGroup);

    expect(codexFilter(wrapper, "goal").attributes("aria-checked")).toBe("false");
    expect(codexFilterEffort(wrapper, "goal").exists()).toBe(false);

    await codexFilter(wrapper, "goal").trigger("click");
    const goal = codexFilterEffort(wrapper, "goal");
    expect(goal.exists()).toBe(true);
    expect(goal.props("modelValue")).toBe("medium");
    expect(
      (goal.props("options") as Array<{ value: string }>).map((option) => option.value),
    ).toEqual(["low", "medium", "high", "xhigh", "max"]);
    expect(await submit(wrapper)).toMatchObject({
      codex_filter_goal: true,
      codex_filter_goal_effort: "",
    });

    wrapper.unmount();
  });

  it("saves another Goal forward effort as chosen", async () => {
    const wrapper = await openEditDialog(sourceGroup);

    await codexFilter(wrapper, "goal").trigger("click");
    codexFilterEffort(wrapper, "goal").vm.$emit("update:modelValue", "low");
    await flushPromises();
    expect(await submit(wrapper)).toMatchObject({
      codex_filter_goal: true,
      codex_filter_goal_effort: "low",
    });

    wrapper.unmount();
  });

  it("loads a stored Goal filter and resaves it unchanged", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      codex_filter_goal: true,
      codex_filter_goal_effort: "high",
    });

    expect(codexFilter(wrapper, "goal").attributes("aria-checked")).toBe("true");
    expect(codexFilterEffort(wrapper, "goal").props("modelValue")).toBe("high");
    expect(await submit(wrapper)).toMatchObject({
      codex_filter_goal: true,
      codex_filter_goal_effort: "high",
    });

    wrapper.unmount();
  });
});

type CodexGuardToggle = "exec-serial" | "subagent-serial";

const codexGuardToggle = (wrapper: ReturnType<typeof mountView>, name: CodexGuardToggle) =>
  wrapper.find(`[data-testid="edit-codex-${name}"]`);

const codexGuardIsOn = (wrapper: ReturnType<typeof mountView>, name: CodexGuardToggle) =>
  codexGuardToggle(wrapper, name).attributes("aria-checked") === "true";

describe("GroupsView Codex unattended-run controls", () => {
  beforeEach(() => {
    localStorage.clear();
    listGroups.mockReset();
    getModelAllowlistCandidates.mockReset();
    getUsageSummary.mockReset();
    getCapacitySummary.mockReset();
    getLiveCapability.mockReset();
    createGroup.mockReset();
    updateGroup.mockReset();

    getModelAllowlistCandidates.mockResolvedValue([]);
    getUsageSummary.mockResolvedValue([]);
    getCapacitySummary.mockResolvedValue([]);
    getLiveCapability.mockResolvedValue({ supported: false });
    updateGroup.mockResolvedValue({});
  });

  it("starts with both queues off", async () => {
    const wrapper = await openEditDialog(sourceGroup);

    expect(codexGuardIsOn(wrapper, "exec-serial")).toBe(false);
    expect(codexGuardIsOn(wrapper, "subagent-serial")).toBe(false);
    // 旧版的步数上限和 App 自动化回合已经去掉。
    expect(wrapper.find('[data-testid="edit-codex-step-limit-enabled"]').exists()).toBe(false);
    expect(wrapper.find('[data-testid="edit-codex-automation-mode"]').exists()).toBe(false);

    const payload = JSON.parse(JSON.stringify(await submit(wrapper)));
    expect(payload).toMatchObject({
      codex_exec_serial: false,
      codex_subagent_serial: false,
    });
    for (const removed of [
      "codex_goal_single_turn",
      "codex_turn_step_limit",
      "codex_automation_mode",
      "codex_exec_limit",
    ]) {
      expect(payload).not.toHaveProperty(removed);
    }

    wrapper.unmount();
  });

  it("loads the stored queues and resaves them unchanged", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      codex_exec_serial: true,
      codex_subagent_serial: true,
    });

    expect(codexGuardIsOn(wrapper, "exec-serial")).toBe(true);
    expect(codexGuardIsOn(wrapper, "subagent-serial")).toBe(true);
    expect(await submit(wrapper)).toMatchObject({
      codex_exec_serial: true,
      codex_subagent_serial: true,
    });

    wrapper.unmount();
  });

  it("turns each queue on independently", async () => {
    const wrapper = await openEditDialog(sourceGroup);

    await codexGuardToggle(wrapper, "subagent-serial").trigger("click");
    expect(codexGuardIsOn(wrapper, "exec-serial")).toBe(false);
    expect(codexGuardIsOn(wrapper, "subagent-serial")).toBe(true);
    expect(await submit(wrapper)).toMatchObject({
      codex_exec_serial: false,
      codex_subagent_serial: true,
    });

    wrapper.unmount();
  });

  it("hides the controls and submits them off for groups outside OpenAI", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      platform: "anthropic",
      codex_filter_goal: true,
      codex_filter_goal_effort: "high",
      codex_exec_serial: true,
      codex_subagent_serial: true,
    });

    expect(wrapper.find('[data-testid="edit-codex-automation-guard"]').exists()).toBe(false);
    expect(codexFilter(wrapper, "goal").exists()).toBe(false);
    expect(await submit(wrapper)).toMatchObject({
      codex_filter_goal: false,
      codex_filter_goal_effort: "",
      codex_exec_serial: false,
      codex_subagent_serial: false,
    });

    wrapper.unmount();
  });
});

describe("GroupsView long-context pricing for subscription accounts", () => {
  const selector = '[data-testid="openai-sub-long-context-pricing"]';
  const checked = (wrapper: ReturnType<typeof mountView>) =>
    (wrapper.get(selector).element as HTMLInputElement).checked;
  // 总开关是同一个分区里排在前面的那个复选框。
  const ladder = (wrapper: ReturnType<typeof mountView>) =>
    wrapper
      .findAll("label")
      .find((label) => label.text().includes("admin.groups.modelPricing.longContextHint"))!
      .get("input");

  beforeEach(() => {
    localStorage.clear();
    listGroups.mockReset();
    updateGroup.mockReset();
    createGroup.mockReset();
    getModelAllowlistCandidates.mockResolvedValue([]);
    getUsageSummary.mockResolvedValue([]);
    getCapacitySummary.mockResolvedValue([]);
    getLiveCapability.mockResolvedValue({ supported: false });
    updateGroup.mockResolvedValue({});
    createGroup.mockResolvedValue({});
    getModelDefaultPricing.mockReset();
    getModelDefaultPricing.mockResolvedValue({ found: true, long_context_threshold: 272000 });
  });

  const threshold = '[data-testid="openai-long-context-threshold"]';

  it("follows the official threshold when left empty and shows the current value", async () => {
    const wrapper = await openEditDialog(sourceGroup);
    expect((wrapper.get(threshold).element as HTMLInputElement).value).toBe("");
    expect(wrapper.find('[data-testid="openai-long-context-official"]').exists()).toBe(true);
    expect(await submit(wrapper)).toMatchObject({ openai_long_context_threshold: 0 });
    wrapper.unmount();
  });

  it("still saves when the official threshold cannot be loaded", async () => {
    getModelDefaultPricing.mockRejectedValue(new Error("offline"));
    const wrapper = await openEditDialog(sourceGroup);
    expect(wrapper.find('[data-testid="openai-long-context-official"]').exists()).toBe(false);
    await wrapper.get(threshold).setValue("400000");
    expect(await submit(wrapper)).toMatchObject({ openai_long_context_threshold: 400000 });
    wrapper.unmount();
  });

  it("loads a custom threshold and returns to official when cleared", async () => {
    const wrapper = await openEditDialog({ ...sourceGroup, openai_long_context_threshold: 400000 });
    expect((wrapper.get(threshold).element as HTMLInputElement).value).toBe("400000");
    await wrapper.get(threshold).setValue("");
    expect(await submit(wrapper)).toMatchObject({ openai_long_context_threshold: 0 });
    wrapper.unmount();
  });

  it("is off by default and submits true once checked", async () => {
    const wrapper = await openEditDialog(sourceGroup);
    expect(checked(wrapper)).toBe(false);

    await wrapper.get(selector).setValue(true);
    expect(await submit(wrapper)).toMatchObject({
      long_context_pricing_enabled: true,
      openai_sub_long_context_pricing: true,
    });
    wrapper.unmount();
  });

  it("loads the stored value and resaves it unchanged", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      openai_sub_long_context_pricing: true,
    } as AdminGroup);
    expect(checked(wrapper)).toBe(true);
    expect(await submit(wrapper)).toMatchObject({
      openai_sub_long_context_pricing: true,
    });
    wrapper.unmount();
  });

  it("hides and clears it when tier pricing is turned off", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      openai_sub_long_context_pricing: true,
      openai_long_context_threshold: 400000,
    } as AdminGroup);
    await ladder(wrapper).setValue(false);
    expect(wrapper.find(selector).exists()).toBe(false);
    expect(await submit(wrapper)).toMatchObject({
      long_context_pricing_enabled: false,
      openai_sub_long_context_pricing: false,
      openai_long_context_threshold: 0,
    });
    wrapper.unmount();
  });

  it("submits both settings when creating an OpenAI group", async () => {
    listGroups.mockResolvedValue({ items: [], total: 0, page: 1, page_size: 20, pages: 0 });
    const wrapper = mountView();
    await flushPromises();
    await wrapper
      .findAll("button")
      .find((button) => button.text().includes("admin.groups.createGroup"))!
      .trigger("click");
    const form = wrapper.get("#create-group-form");
    expect(form.find(selector).exists()).toBe(false);
    await form.get('input[type="text"]').setValue("new group");
    form.findAllComponents({ name: "Select" })
      .find((select) => (select.props("options") as { value: string }[] | undefined)?.some((option) => option.value === "openai"))!
      .vm.$emit("update:modelValue", "openai");
    await flushPromises();
    expect((form.get(selector).element as HTMLInputElement).checked).toBe(false);
    await form.get(selector).setValue(true);
    await form.get(threshold).setValue("400000");
    await form.trigger("submit");
    await flushPromises();
    expect(createGroup.mock.calls[0][0]).toMatchObject({
      platform: "openai",
      openai_sub_long_context_pricing: true,
      openai_long_context_threshold: 400000,
    });
    wrapper.unmount();
  });

  it("is not offered for groups outside OpenAI", async () => {
    const wrapper = await openEditDialog({
      ...sourceGroup,
      platform: "anthropic",
      openai_sub_long_context_pricing: true,
    } as AdminGroup);
    expect(wrapper.find(selector).exists()).toBe(false);
    expect(await submit(wrapper)).toMatchObject({
      openai_sub_long_context_pricing: false,
    });
    wrapper.unmount();
  });
});
