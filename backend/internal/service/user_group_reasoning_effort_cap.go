package service

import (
	"context"
	"log/slog"
)

// applyUserGroupReasoningEffortCap 把 (用户, 分组) 的专属推理上限折进本次请求自己的分组副本，
// 让所有读分组推理上限的地方（HTTP / Messages / WebSocket / 组合账号池的推理策略、Persistent 兜底、
// Codex Ultra / Persistent / Goal 过滤的转发档位）都按它来，不用逐个改调用点。
//
// 专属上限只会更严：分组没有上限或分组上限不低于它时，分组上限改成它、超限动作改成降档
// （分组设成超限拒绝时，对这个用户也是改成上限后转发，不拒绝），并去掉来源档位高于它的 deny 映射：
// 那些档位本来就会降到上限，不该再被拒绝；来源不高于它的 deny 映射是分组自己的规则，保留。
// 分组上限比它还低时什么都不改。返回是否改动了分组。
//
// group 必须是本次请求自己的副本（鉴权快照每次都新建分组）；映射切片与快照共用底层数组，只换新切片，不原地改。
func applyUserGroupReasoningEffortCap(group *Group, rawCap string) bool {
	if group == nil {
		return false
	}
	capEffort, err := normalizeMaxReasoningEffortForPlatform(group.Platform, rawCap)
	if err != nil || capEffort == "" {
		return false
	}
	capRank, _ := reasoningEffortRank(capEffort)
	if groupMax, err := normalizeMaxReasoningEffortForPlatform(group.Platform, group.MaxReasoningEffort); err == nil {
		if groupRank, ok := reasoningEffortRank(groupMax); ok && groupRank < capRank {
			return false
		}
	}
	group.MaxReasoningEffort = capEffort
	group.MaxReasoningEffortOverLimit = ReasoningEffortOverLimitDowngrade
	if len(group.ReasoningEffortMappings) > 0 {
		kept := make([]ReasoningEffortMapping, 0, len(group.ReasoningEffortMappings))
		for _, mapping := range group.ReasoningEffortMappings {
			if isReasoningEffortMappingDeny(mapping.To) {
				if fromRank, ok := reasoningEffortRank(mapping.From); ok && fromRank > capRank {
					continue
				}
			}
			kept = append(kept, mapping)
		}
		group.ReasoningEffortMappings = kept
	}
	return true
}

// applyUserGroupReasoningEffortCapForAuth 在 GetByKey 返回前把专属推理上限折进 apiKey.Group。
// 鉴权快照记下了已查询的分组时直接用快照里的值；没记下（建快照时查询失败、不走快照的回源路径）时查一次 DB，
// 查询失败按无专属上限放行并记日志，与 RPM override 的处理一致。
func (s *APIKeyService) applyUserGroupReasoningEffortCapForAuth(ctx context.Context, apiKey *APIKey) {
	if apiKey == nil || apiKey.Group == nil || apiKey.GroupID == nil || *apiKey.GroupID != apiKey.Group.ID {
		return
	}
	if len(reasoningEffortValuesForPlatform(apiKey.Group.Platform)) == 0 {
		return
	}
	capEffort := ""
	if apiKey.User != nil && apiKey.User.UserGroupMaxReasoningEffortGroupID == apiKey.Group.ID {
		capEffort = apiKey.User.UserGroupMaxReasoningEffort
	} else if s.userGroupRateRepo != nil {
		value, err := s.userGroupRateRepo.GetMaxReasoningEffortByUserAndGroup(ctx, apiKey.UserID, apiKey.Group.ID)
		if err != nil {
			slog.Warn("user_group_reasoning_effort_cap_lookup_failed", "user_id", apiKey.UserID, "group_id", apiKey.Group.ID, "error", err)
			return
		}
		if value != nil {
			capEffort = *value
		}
	}
	applyUserGroupReasoningEffortCap(apiKey.Group, capEffort)
}
