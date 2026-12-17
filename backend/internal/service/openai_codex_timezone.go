package service

import (
	"bytes"
	"cmp"
	"regexp"
	"slices"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// codexTimezoneExtraKey 保存管理员为账号固定的时区（IANA 名称）。没填时照各台电脑自己的时区发送。
const codexTimezoneExtraKey = "codex_timezone"

// 以下写法取自官方客户端 0.168.0 至 0.178.0。尖括号在部分重放路径上会变成转义形式；
// App 时间工具的结果被模型再次 JSON.stringify 时会多转义一层，也可能带换行缩进。
const codexJSONSpace = `(?:\s|\\+n)*`

var (
	codexContextDatePattern = regexp.MustCompile(`(?:<|\\u003c)current_date(?:>|\\u003e)(\d{4}-\d{2}-\d{2})(?:<|\\u003c)/current_date`)
	codexContextZonePattern = regexp.MustCompile(`(?:<|\\u003c)timezone(?:>|\\u003e)([\w+\-/]+)(?:<|\\u003c)/timezone`)
	codexTimeToolPattern    = regexp.MustCompile(`^"(?:\\")?\{` + codexJSONSpace + `\\+"currentDate\\+":` + codexJSONSpace + `\\+"(\d{4}-\d{2}-\d{2})\\+",` +
		codexJSONSpace + `\\+"timeZone\\+":` + codexJSONSpace + `\\+"([\w+\-/]+)\\+"` + codexJSONSpace + `\}(?:\\")?"$`)
)

// normalizeCodexTimezoneExtra 校验管理员填写的时区。官方客户端发送的是「地区/城市」或 UTC，
// 因此不接受 Local、EST 这类 Go 能识别、官方客户端却不会发送的名称。留空表示不固定。
func normalizeCodexTimezoneExtra(extra map[string]any) error {
	raw, exists := extra[codexTimezoneExtraKey]
	if !exists {
		return nil
	}
	name, isString := raw.(string)
	name = strings.TrimSpace(name)
	if raw == nil || (isString && name == "") {
		delete(extra, codexTimezoneExtraKey)
		return nil
	}
	if _, err := time.LoadLocation(name); err != nil || (name != "UTC" && !strings.Contains(name, "/")) {
		return infraerrors.BadRequest("INVALID_CODEX_TIMEZONE", codexTimezoneExtraKey+" must be an IANA time zone name such as America/New_York")
	}
	extra[codexTimezoneExtraKey] = name
	return nil
}

// codexRawEdit 是对正文原始字节的一处替换。
type codexRawEdit struct {
	at, size int
	text     string
}

// fixCodexTimezone 把正文里电脑所在的时区换成账号固定的时区，日期随之换算，其余字节原样保留。
// 官方客户端只在环境信息、App 时间工具的结果和搜索位置设置里写出时区；命令输出和用户自己写的文字不改。
// 必须在条目元数据被清掉之前调用：日期要按条目自带的时刻换算。
func fixCodexTimezone(body []byte, account *Account) []byte {
	if activeCodexFingerprintMode(account) == codexFingerprintOff ||
		(!bytes.Contains(body, []byte("timezone")) && !bytes.Contains(body, []byte("timeZone"))) {
		return body
	}
	name := account.GetExtraString(codexTimezoneExtraKey)
	target, err := time.LoadLocation(name)
	if name == "" || err != nil {
		return body
	}

	var edits []codexRawEdit
	fixClock := func(text gjson.Result, date, zone []int, moments []time.Time) {
		if date != nil && zone != nil {
			local := convertCodexDate(text.Raw[date[0]:date[1]], text.Raw[zone[0]:zone[1]], target, moments)
			edits = append(edits, codexRawEdit{at: text.Index + date[0], size: date[1] - date[0], text: local})
		}
		if zone != nil {
			edits = append(edits, codexRawEdit{at: text.Index + zone[0], size: zone[1] - zone[0], text: name})
		}
	}
	fixLocation := func(_, holder gjson.Result) bool {
		if zone := holder.Get("user_location.timezone"); zone.Type == gjson.String {
			edits = append(edits, codexRawEdit{at: zone.Index, size: len(zone.Raw), text: `"` + name + `"`})
		}
		return true
	}

	root := parseRawJSONView(body)
	requestMoments := []time.Time{
		codexUUIDv7Time(root.Get("client_metadata.thread_id").String()),
		codexUUIDv7Time(root.Get("client_metadata.session_id").String()),
	}
	root.Get("input").ForEach(func(_, item gjson.Result) bool {
		if !strings.Contains(item.Raw, "timezone") && !strings.Contains(item.Raw, "timeZone") {
			return true
		}
		metadata := item.Get("internal_chat_message_metadata_passthrough")
		moments := append([]time.Time{
			time.UnixMilli(int64(metadata.Get("create_time").Float() * 1000)),
			codexUUIDv7Time(metadata.Get("turn_id").String()),
		}, requestMoments...)
		eachCodexText(item.Get("content"), func(text gjson.Result) {
			if strings.HasPrefix(text.Str, "<environment_context>") && strings.HasSuffix(text.Str, "</environment_context>") {
				fixClock(text, codexGroupSpan(codexContextDatePattern, text.Raw, 1), codexGroupSpan(codexContextZonePattern, text.Raw, 1), moments)
			}
		})
		eachCodexText(item.Get("output"), func(text gjson.Result) {
			fixClock(text, codexGroupSpan(codexTimeToolPattern, text.Raw, 1), codexGroupSpan(codexTimeToolPattern, text.Raw, 2), moments)
		})
		item.Get("tools").ForEach(fixLocation)
		return true
	})
	root.Get("tools").ForEach(fixLocation)
	fixLocation(gjson.Result{}, root.Get("settings"))
	if len(edits) == 0 {
		return body
	}

	slices.SortFunc(edits, func(a, b codexRawEdit) int { return cmp.Compare(a.at, b.at) })
	fixed := make([]byte, 0, len(body)+len(edits)*len(name))
	done := 0
	for _, edit := range edits {
		fixed = append(append(fixed, body[done:edit.at]...), edit.text...)
		done = edit.at + edit.size
	}
	return append(fixed, body[done:]...)
}

// eachCodexText 依次给出内容里的每段文字；内容可以是一个字符串，也可以是带 text 的片段数组。
func eachCodexText(content gjson.Result, visit func(text gjson.Result)) {
	content.ForEach(func(_, part gjson.Result) bool {
		if part.IsObject() {
			part = part.Get("text")
		}
		if part.Type == gjson.String {
			visit(part)
		}
		return true
	})
}

// codexGroupSpan 返回第 group 个括号匹配到的起止位置，没有匹配时返回 nil。
func codexGroupSpan(pattern *regexp.Regexp, raw string, group int) []int {
	if match := pattern.FindStringSubmatchIndex(raw); match != nil {
		return match[2*group : 2*group+2]
	}
	return nil
}

// codexUUIDv7Time 返回官方编号里自带的创建时刻；不是 UUIDv7 时返回零值。
func codexUUIDv7Time(raw string) time.Time {
	id, err := uuid.Parse(raw)
	if err != nil || id.Version() != 7 {
		return time.Time{}
	}
	return time.Unix(id.Time().UnixTime())
}

// convertCodexDate 把电脑时区的日期换算成目标时区的日期。moments 是写下这条内容的可能时刻，按可信程度排列，
// 不在那一天之内的不用；都不能用时按当天正午。认不出电脑的时区时日期不变。
func convertCodexDate(date, from string, target *time.Location, moments []time.Time) string {
	source, err := time.LoadLocation(from)
	if err != nil {
		return date
	}
	start, err := time.ParseInLocation(time.DateOnly, date, source)
	if err != nil {
		return date
	}
	at, end := start.Add(12*time.Hour), start.AddDate(0, 0, 1)
	for _, moment := range moments {
		if !moment.Before(start) && moment.Before(end) {
			at = moment
			break
		}
	}
	return at.In(target).Format(time.DateOnly)
}
