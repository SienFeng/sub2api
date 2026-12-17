package service

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCodexTurnMetadataRewritePreservesHeaderSafeJSON(t *testing.T) {
	account := newTestOAuthAccount(1, map[string]any{codexFingerprintModeExtraKey: "session"})
	account.Credentials = map[string]any{"chatgpt_account_id": "test-account"}
	ids := resolveCodexFingerprintIDsFromRequest(account, http.Header{})
	require.NotNil(t, ids)

	rewriters := map[string]func(*testing.T, string) string{
		"account_header": func(t *testing.T, raw string) string {
			h := make(http.Header)
			h.Set(openAIWSTurnMetadataHeader, raw)
			applyCodexAccountIdentityHeaders(h, account, 77)
			return h.Get(openAIWSTurnMetadataHeader)
		},
		"account_body_map": func(t *testing.T, raw string) string {
			cm := map[string]any{openAIWSTurnMetadataHeader: raw}
			require.True(t, applyCodexAccountIdentityClientMetadataMap(map[string]any{"client_metadata": cm}, account, 77, ""))
			value, ok := cm[openAIWSTurnMetadataHeader].(string)
			require.True(t, ok)
			return value
		},
		"account_body_raw": func(t *testing.T, raw string) string {
			body, err := json.Marshal(map[string]any{"client_metadata": map[string]any{openAIWSTurnMetadataHeader: raw}})
			require.NoError(t, err)
			updated, changed, err := applyCodexAccountIdentityClientMetadataRaw(body, account, 77, "")
			require.NoError(t, err)
			require.True(t, changed)
			return gjson.GetBytes(updated, "client_metadata."+openAIWSTurnMetadataHeader).String()
		},
		"fingerprint_header": func(t *testing.T, raw string) string {
			h := make(http.Header)
			h.Set(openAIWSTurnMetadataHeader, raw)
			applyCodexFingerprintHeaders(h, ids)
			return h.Get(openAIWSTurnMetadataHeader)
		},
		"fingerprint_body_map": func(t *testing.T, raw string) string {
			cm := map[string]any{openAIWSTurnMetadataHeader: raw}
			require.True(t, applyCodexFingerprintClientMetadata(map[string]any{"client_metadata": cm}, ids))
			value, ok := cm[openAIWSTurnMetadataHeader].(string)
			require.True(t, ok)
			return value
		},
		"fingerprint_body_raw": func(t *testing.T, raw string) string {
			body, err := json.Marshal(map[string]any{"client_metadata": map[string]any{openAIWSTurnMetadataHeader: raw}})
			require.NoError(t, err)
			updated, changed, err := applyCodexFingerprintClientMetadataRaw(body, ids)
			require.NoError(t, err)
			require.True(t, changed)
			return gjson.GetBytes(updated, "client_metadata."+openAIWSTurnMetadataHeader).String()
		},
	}

	for _, raw := range []string{
		`{"installation_id":"client-install","workspaces":{"C:\\work\\中文🚀":{}}}`,
		`{"installation_id":"client-install","workspaces":{"C:\\work\\中文🚀":{"label":"café"}},"literal":"\\u4e2d","quote":"\"\\","controls":"\b\f\n\r\t\u0000\u007f","timestamp":1789302780858,"enabled":true}`,
		`{"installation_id":"client-install","workspaces":{"C:\\work\\\u4e2d\u6587\ud83d\ude80":{"label":"caf\u00e9"}},"literal":"\\u4e2d","quote":"\"\\","controls":"\b\f\n\r\t\u0000\u007f","timestamp":1789302780858,"enabled":true}`,
		`{"installation_id":"client-install","workspaces":{"C:\\work\\ascii":{}},"literal":"\\u4e2d"}`,
	} {
		var original map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &original))
		for name, rewrite := range rewriters {
			t.Run(name, func(t *testing.T) {
				updated := rewrite(t, raw)
				var decoded map[string]any
				require.NoError(t, json.Unmarshal([]byte(updated), &decoded))
				for key, value := range original {
					if key != "installation_id" {
						require.Equal(t, value, decoded[key], key)
					}
				}
				require.NotEqual(t, original["installation_id"], decoded["installation_id"])
				for _, b := range []byte(updated) {
					require.True(t, b >= 0x20 && b < 0x7f, "non-printable ASCII header byte: 0x%02x", b)
				}
			})
		}
	}
}

// 「仅设备」档去掉顶层 workspaces，其余字段的顺序、写法和请求头可用的 ASCII 转义都不变；
// 嵌套在别的字段里的同名键不动。
func TestConvergeCodexDeviceTurnMetadataDropsWorkspaces(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "official_order",
			raw:  `{"installation_id":"client-install","session_id":"s1","sandbox":"seatbelt","workspaces":{"/Users/demo/项目":{"associated_remote_urls":{"origin":"https://github.com/demo/repo.git"},"latest_git_commit_hash":"abc","has_changes":true}},"turn_started_at_unix_ms":1765800000000}`,
			want: `{"installation_id":"account-install","session_id":"s1","sandbox":"seatbelt","turn_started_at_unix_ms":1765800000000}`,
		},
		{
			name: "workspaces_first",
			raw:  `{"workspaces":{"C:\\work\\中文🚀":{}},"installation_id":"client-install","extra":{"workspaces":"kept"}}`,
			want: `{"installation_id":"account-install","extra":{"workspaces":"kept"}}`,
		},
		{
			name: "only_workspaces",
			raw:  `{"workspaces":{"/repo":{"has_changes":false}}}`,
			want: `{}`,
		},
		{
			name: "no_workspaces",
			raw:  `{"installation_id":"client-install","literal":"\\u4e2d","label":"café"}`,
			want: `{"installation_id":"account-install","literal":"\\u4e2d","label":"caf\u00e9"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := convergeCodexDeviceTurnMetadata(tc.raw, "account-install")
			require.Equal(t, tc.want, got)
			for _, b := range []byte(got) {
				require.True(t, b >= 0x20 && b < 0x7f, "non-printable ASCII header byte: 0x%02x", b)
			}
		})
	}

	// 其它档位用的通用改写不删任何字段。
	raw := `{"installation_id":"client-install","workspaces":{"/repo":{}}}`
	kept, ok := rewriteCodexTurnMetadataStrings(raw, func(_, value string) string { return value })
	require.True(t, ok)
	require.Equal(t, raw, kept)
}
