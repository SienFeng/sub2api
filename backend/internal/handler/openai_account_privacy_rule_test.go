package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// After account switching is exhausted, an error rule may forward the upstream
// text. Identifiers of a shared OpenAI account are masked; administrator text
// and other platforms are left alone.
func TestFailoverExhaustedRuleMasksOpenAIAccountIdentifiers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const upstream = "Limit reached in organization org-MARKorg12345 for owner@example.com. Try again in 11.054s."
	const masked = "Limit reached in organization org-*** for ***. Try again in 11.054s."
	const custom = "请联系 help@example.com"
	for _, tc := range []struct {
		platform        string
		passthroughBody bool
		want            string
	}{
		{service.PlatformOpenAI, true, masked},
		{service.PlatformOpenAI, false, custom},
		{service.PlatformGrok, true, upstream},
	} {
		message, code := custom, http.StatusBadRequest
		rules := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{{
			ID: 1, Name: "r", Enabled: true, ErrorCodes: []int{http.StatusForbidden}, MatchMode: model.MatchModeAny,
			ResponseCode: &code, PassthroughBody: tc.passthroughBody, CustomMessage: &message,
		}}}, nil)
		for name, run := range map[string]func(*gin.Context, *service.UpstreamFailoverError){
			"responses": func(c *gin.Context, err *service.UpstreamFailoverError) {
				(&OpenAIGatewayHandler{errorPassthroughService: rules}).handleFailoverExhausted(c, err, false)
			},
			"messages": func(c *gin.Context, err *service.UpstreamFailoverError) {
				(&GatewayHandler{errorPassthroughService: rules}).handleFailoverExhausted(c, err, tc.platform, false)
			},
		} {
			t.Run(name+"/"+tc.platform, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+name, nil)
				setOpsSelectedAccount(c, 1, tc.platform)
				run(c, &service.UpstreamFailoverError{StatusCode: http.StatusForbidden, ResponseBody: []byte(`{"error":{"message":"` + upstream + `"}}`)})
				require.Equal(t, tc.want, gjson.Get(rec.Body.String(), "error.message").String(), rec.Body.String())
			})
		}
	}
}
