package service

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// codexEnvironmentPart 是官方客户端 0.168.0 至 0.178.0 都在用的环境信息写法。
func codexEnvironmentPart(date, zone string) string {
	return fmt.Sprintf(`{"type":"input_text","text":"<environment_context>\n  <cwd>/Users/demo/\u9879\u76ee</cwd>\n  <shell>zsh</shell>\n  <current_date>%s</current_date>\n  <timezone>%s</timezone>\n</environment_context>"}`, date, zone)
}

// codexClockItem 是一条带环境信息的历史消息；metadata 是条目自带的时刻信息。
func codexClockItem(date, zone, metadata string) string {
	return fmt.Sprintf(`{"type":"message","role":"user","content":[%s],"internal_chat_message_metadata_passthrough":{%s}}`,
		codexEnvironmentPart(date, zone), metadata)
}

func codexUUIDv7At(at time.Time) string {
	id := uuid.Must(uuid.NewV7())
	ms := at.UnixMilli()
	for i := range 6 {
		id[i] = byte(ms >> (40 - 8*i))
	}
	return id.String()
}

func codexTimezoneAccount(zone string) *Account {
	return codexWireAccount(9001, codexFingerprintDevice, map[string]any{codexTimezoneExtraKey: zone})
}

// 官方客户端会在三处写出电脑的时区：环境信息、App 时间工具的结果、搜索位置设置。其余字节必须原样保留。
func TestFixCodexTimezone_ReplacesEveryOfficialPlaceAndNothingElse(t *testing.T) {
	body := func(date, zone string) string {
		toolResult := fmt.Sprintf(`{\"currentDate\":\"%s\",\"timeZone\":\"%s\"}`, date, zone)
		nestedResult := fmt.Sprintf(`\"{\\\"currentDate\\\":\\\"%s\\\",\\\"timeZone\\\":\\\"%s\\\"}\"`, date, zone)
		indentedResult := fmt.Sprintf(`{\n  \"currentDate\": \"%s\",\n  \"timeZone\": \"%s\"\n}`, date, zone)
		location := fmt.Sprintf(`{"type":"approximate","country":"US","city":"Los Angeles","timezone":"%s"}`, zone)
		escaped := strings.NewReplacer("<", `\u003c`, ">", `\u003e`).Replace(codexEnvironmentPart(date, zone))
		return `{"tools":[{"type":"function","name":"f"},{"type":"web_search","user_location":` + location + `}], "input":[` +
			strings.Join([]string{
				`{"type":"additional_tools","role":"developer","tools":[{"type":"web_search","user_location":` + location + `}]}`,
				codexClockItem(date, zone, `"turn_id":"t"`),
				`{"type":"message","role":"user","content":[{"type":"input_text","text":"a < b & c"},` + escaped + `]}`,
				`{"type":"custom_tool_call_output","call_id":"c1","output":[{"type":"input_text","text":"Script completed\n"},{"type":"input_text","text":"` + toolResult + `"},{"type":"input_text","text":"` + nestedResult + `"},{"type":"input_text","text":"` + indentedResult + `"}]}`,
				`{"type":"function_call_output","call_id":"c2","output":"` + toolResult + `"}`,
			}, " , ") +
			`],"settings":{"user_location":` + location + `},"store":false}`
	}
	// 没有任何时刻可用时按当天正午换算：洛杉矶 12 月 16 日正午是上海 12 月 17 日凌晨。
	require.Equal(t, body("2026-12-17", "Asia/Shanghai"), string(fixCodexTimezone([]byte(body("2026-12-16", "America/Los_Angeles")), codexTimezoneAccount("Asia/Shanghai"))))
	same := body("2026-12-16", "America/Los_Angeles")
	require.Equal(t, same, string(fixCodexTimezone([]byte(same), codexTimezoneAccount("America/Los_Angeles"))), "时区本来就一致时不改任何内容")
}

// 用户自己写的文字、命令输出、工具源码里也可能出现同样的字样，它们是真实内容，不能改。
func TestFixCodexTimezone_KeepsUserAndCommandText(t *testing.T) {
	environment := codexEnvironmentPart("2026-12-16", "America/Los_Angeles")
	quoted := strings.Replace(environment, `"text":"`, `"text":"这段是什么意思：`, 1)
	body := `{"input":[` + strings.Join([]string{
		`{"type":"message","role":"user","content":[` + quoted + `,{"type":"input_text","text":"<timezone>America/Los_Angeles</timezone>"}]}`,
		`{"type":"message","role":"user","content":"America/Los_Angeles timezone"}`,
		`{"type":"function_call_output","call_id":"c1","output":"config.json: {\"currentDate\":\"2026-12-16\",\"timeZone\":\"America/Los_Angeles\"}\n"}`,
		`{"type":"function_call","name":"f","arguments":"{\"timezone\":\"America/Los_Angeles\"}"}`,
		`{"type":"custom_tool_call_output","call_id":"c3"}`,
	}, ",") + `],"tools":[{"type":"web_search","user_location":{"type":"approximate","timezone":null}}]}`
	require.Equal(t, body, string(fixCodexTimezone([]byte(body), codexTimezoneAccount("Asia/Shanghai"))))
}

// 换时区后日期可能差一天，要按写下这条内容的真实时刻换算，否则模型会看到错误的日期。
func TestFixCodexTimezone_ConvertsDateByRecordedMoment(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	// 洛杉矶早上 7 点时上海还是同一天；到了洛杉矶的正午，上海已是第二天。
	morning := time.Date(2026, 12, 16, 7, 0, 0, 0, losAngeles)
	evening, yesterday := morning.Add(12*time.Hour), morning.AddDate(0, 0, -1)
	created := func(at time.Time) string { return fmt.Sprintf(`"create_time":%d.25`, at.Unix()) }
	turn := func(at time.Time) string { return `"turn_id":"` + codexUUIDv7At(at) + `"` }

	tests := []struct {
		name                      string
		metadata, thread, session string
		from, to                  string
		date, want                string
	}{
		{name: "条目创建时刻最准", metadata: created(morning) + "," + turn(evening), thread: codexUUIDv7At(evening), want: "2026-12-16"},
		{name: "压缩后重发的条目只剩回合编号", metadata: turn(morning), thread: codexUUIDv7At(evening), want: "2026-12-16"},
		{name: "条目没有时刻时用线程编号", metadata: `"turn_id":"not-a-uuid"`, thread: codexUUIDv7At(morning), want: "2026-12-16"},
		{name: "线程编号不含时刻时用会话编号", metadata: `"turn_id":""`, thread: uuid.NewString(), session: codexUUIDv7At(morning), want: "2026-12-16"},
		{name: "不属于这一天的时刻不能用", metadata: created(yesterday) + "," + turn(evening), thread: codexUUIDv7At(morning), want: "2026-12-17"},
		{name: "都没有时按当天正午", metadata: created(yesterday), thread: codexUUIDv7At(yesterday), want: "2026-12-17"},
		{name: "换到更西边的时区会退一天", metadata: created(morning), from: "Asia/Tokyo", to: "America/Los_Angeles", date: "2026-12-17", want: "2026-12-16"},
		{name: "认不出电脑的时区时只换名称", metadata: created(evening), from: "Mars/Base", want: "2026-12-16"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			from, to, date := cmp.Or(tt.from, "America/Los_Angeles"), cmp.Or(tt.to, "Asia/Shanghai"), cmp.Or(tt.date, "2026-12-16")
			body := func(date, zone string) string {
				return fmt.Sprintf(`{"input":[%s],"client_metadata":{"thread_id":%q,"session_id":%q}}`,
					codexClockItem(date, zone, tt.metadata), tt.thread, tt.session)
			}
			require.Equal(t, body(tt.want, to), string(fixCodexTimezone([]byte(body(date, from)), codexTimezoneAccount(to))))
		})
	}
}

// 没填时区、没开指纹收敛、不是 ChatGPT 登录的账号，都照电脑原来的时区发送。
func TestFixCodexTimezone_OnlyAppliesToConfiguredAccounts(t *testing.T) {
	body := `{"input":[` + codexClockItem("2026-12-16", "America/Los_Angeles", "") + `]}`
	zone := map[string]any{codexTimezoneExtraKey: "Asia/Shanghai"}
	apiKey := codexTimezoneAccount("Asia/Shanghai")
	apiKey.Type = AccountTypeAPIKey
	for name, account := range map[string]*Account{
		"没填时区":       codexWireAccount(9001, codexFingerprintDevice, nil),
		"没开指纹收敛":     codexWireAccount(9001, codexFingerprintOff, zone),
		"API Key 账号": apiKey,
		"没有账号":       nil,
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, body, string(fixCodexTimezone([]byte(body), account)))
		})
	}
	for _, mode := range []codexFingerprintMode{codexFingerprintDevice, codexFingerprintSession, codexFingerprintFull} {
		require.NotContains(t, string(fixCodexTimezone([]byte(body), codexWireAccount(9001, mode, zone))), "Los_Angeles", mode)
	}
}

// WebSocket 桥接中途换号时，重放给新账号的是上个账号改写过的内容，必须再换成新账号的时区。
func TestFixCodexTimezone_ReplayedContentFollowsNewAccount(t *testing.T) {
	// 重放时条目自带的时刻已经没有了，靠客户端原始线程编号里的时刻换算：此刻洛杉矶、柏林都是 12 月 16 日。
	thread := codexUUIDv7At(time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC))
	body := []byte(`{"type":"response.create","input":[` + codexClockItem("2026-12-16", "America/Los_Angeles", "") + `],"client_metadata":{"thread_id":"` + thread + `"}}`)
	first := fixCodexTimezone(body, codexTimezoneAccount("Asia/Shanghai"))
	require.Contains(t, string(first), "<current_date>2026-12-17<")
	items, exists, err := openAIWSExtractNormalizedInputSequence(first)
	require.NoError(t, err)
	replayed, safe, err := buildOpenAIWSCurrentTurnRetryPayload(first, items, exists, "gpt-6.1-sol")
	require.NoError(t, err)
	require.True(t, safe)
	require.Contains(t, string(replayed), `\u003ctimezone\u003eAsia/Shanghai`, "重放时尖括号会被转义，改写仍要认得出")

	text := gjson.GetBytes(fixCodexTimezone(replayed, codexTimezoneAccount("Europe/Berlin")), "input.0.content.0.text").String()
	require.Equal(t, gjson.Get(codexEnvironmentPart("2026-12-16", "Europe/Berlin"), "text").String(), text)
}

// codexClockTurns 是同一台电脑的两个回合：开头的环境信息，以及跨过零点后补发的更新。
func codexClockTurns(t *testing.T) (codexWireTurn, codexWireTurn) {
	t.Helper()
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	morning := time.Date(2026, 12, 16, 7, 0, 0, 0, losAngeles)
	item := func(at time.Time) string {
		return `[` + codexClockItem(at.Format(time.DateOnly), "America/Los_Angeles", fmt.Sprintf(`"create_time":%d.5`, at.Unix())) + `]`
	}
	first, second := codexWireMacRoot, codexWireMacRoot
	first.input, second.input = item(morning), item(morning.AddDate(0, 0, 1))
	second.turn, second.rootTurn = "019b2000-0001-7000-8000-0000000000a2", "019b2000-0001-7000-8000-0000000000a2"
	return first, second
}

// 不管请求来自哪台电脑、走哪条线路，上游看到的都是账号固定的时区。日期要按条目自带的时刻换算，
// 所以必须赶在网关清掉条目元数据之前改写；按正午换算会得到 12 月 17 日和 18 日。
func TestCodexWire_AccountTimezoneOnEveryPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	first, second := codexClockTurns(t)
	for _, path := range codexWirePaths() {
		for zone, want := range map[string]string{"": "America/Los_Angeles", "Asia/Shanghai": "Asia/Shanghai"} {
			t.Run(path.name+"/"+want, func(t *testing.T) {
				sent := path.send(t, codexTimezoneAccount(zone), first, second)
				if strings.HasPrefix(path.name, "ws_") {
					require.Len(t, sent.frames, 2)
				}
				for i, frame := range sent.frames {
					date := []string{"2026-12-16", "2026-12-17"}[i]
					require.JSONEq(t, codexEnvironmentPart(date, want), gjson.GetBytes(frame, "input.0.content.0").Raw, "第 %d 帧", i+1)
				}
			})
		}
	}
}

// Spark 影子账号借用母账号的登录凭据，时区也必须跟随母账号。
func TestCodexWire_ShadowAccountFollowsParentTimezone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	first, _ := codexClockTurns(t)
	parentID := int64(9100)
	for _, path := range codexWirePaths() {
		t.Run(path.name, func(t *testing.T) {
			shadow := codexWireAccount(9101, codexFingerprintOff, map[string]any{codexTimezoneExtraKey: "Asia/Tokyo"})
			shadow.ParentAccountID, shadow.QuotaDimension = &parentID, QuotaDimensionSpark
			shadow.Credentials = map[string]any{}
			delete(shadow.Extra, codexFingerprintSeedExtraKey)
			sent := path.send(t, shadow, first)
			require.JSONEq(t, codexEnvironmentPart("2026-12-16", codexWireParentTimezone), gjson.GetBytes(sent.frames[0], "input.0.content.0").Raw)
		})
	}
}

// 官方独立网页搜索把用户配置的搜索位置放在 settings 里，其中也带时区。
func TestCodexWire_SearchLocationUsesAccountTimezone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	turn := codexWireMacRoot
	turn.searchSettings = `{"user_location":{"type":"approximate","country":"US","timezone":"America/Los_Angeles"}}`
	for zone, want := range map[string]string{"": "America/Los_Angeles", "Asia/Shanghai": "Asia/Shanghai"} {
		sent := codexWireSendSearch(t, codexTimezoneAccount(zone), turn, turn.turn)
		require.JSONEq(t, `{"type":"approximate","country":"US","timezone":"`+want+`"}`, gjson.GetBytes(sent.frames[0], "settings.user_location").Raw)
	}
}

// 管理员填写的时区在新建和更新账号时都要校验：写错的名称一旦保存，账号就会照电脑原来的时区发送。
func TestAdminAccountCodexTimezoneValidation(t *testing.T) {
	const accountID = int64(207)
	extra := func(zone any) map[string]any {
		return map[string]any{codexFingerprintModeExtraKey: "device", codexTimezoneExtraKey: zone}
	}
	writes := map[string]func(any) (*Account, error){
		"create": func(zone any) (*Account, error) {
			svc := &adminServiceImpl{accountRepo: &upstreamBillingProbeAccountRepo{}}
			return svc.CreateAccount(context.Background(), &CreateAccountInput{
				Name: "codex-oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth, SkipDefaultGroupBind: true, Extra: extra(zone),
			})
		},
		"update": func(zone any) (*Account, error) {
			svc := &adminServiceImpl{accountRepo: &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{
				accountID: {ID: accountID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Extra: extra("Asia/Tokyo")},
			}}}
			return svc.UpdateAccount(context.Background(), accountID, &UpdateAccountInput{Extra: extra(zone)})
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			for raw, want := range map[string]string{"Asia/Shanghai": "Asia/Shanghai", " America/Argentina/Buenos_Aires\n": "America/Argentina/Buenos_Aires", "UTC": "UTC"} {
				account, err := write(raw)
				require.NoError(t, err)
				require.Equal(t, want, account.Extra[codexTimezoneExtraKey])
			}
			for _, rejected := range []any{"Local", "EST", "Shanghai", "Asia/Nowhere", "../etc/localtime", "UTC+8", 8.0, map[string]any{"zone": "UTC"}} {
				_, err := write(rejected)
				require.ErrorContains(t, err, codexTimezoneExtraKey, "%v", rejected)
			}
			for _, blank := range []any{"", "  ", nil} {
				account, err := write(blank)
				require.NoError(t, err)
				require.NotContains(t, account.Extra, codexTimezoneExtraKey)
			}
		})
	}

	// 编辑页选“不固定”时提交的 extra 里没有这个键，存着的时区要一并清掉，不能沿用旧值。
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{
		accountID: {ID: accountID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Extra: extra("Asia/Tokyo")},
	}}
	svc := &adminServiceImpl{accountRepo: repo}
	_, err := svc.UpdateAccount(context.Background(), accountID, &UpdateAccountInput{Extra: map[string]any{codexFingerprintModeExtraKey: "device"}})
	require.NoError(t, err)
	require.NotContains(t, repo.accounts[accountID].Extra, codexTimezoneExtraKey)
	require.Equal(t, "device", repo.accounts[accountID].Extra[codexFingerprintModeExtraKey])
}
