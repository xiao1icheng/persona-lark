package inbox

import (
	"context"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
)

// Only Reply is sent. Evidence is for the owner's eyes on the review card.
type proposal struct{ Reply, Evidence string }
// RedraftOpts customizes one-off re-drafting (concise rewrite, tier rotation, or @fast verified facts).
type RedraftOpts struct {
	TierOffset int
	ExtraHint  string
	ExtraProof string
}

type analyst struct {
	home  string
	style StylePromptContext
	opts  RedraftOpts
}

var (
	chinese          = regexp.MustCompile(`\p{Han}`)
	personal         = regexp.MustCompile(`(?i)吃饭|吃了|吃过|在家|休息了吗|你在哪|你在干|睡了|天气|有空吗|身体怎么样|had (lunch|dinner)|where are you|are you free`)
	progress         = regexp.MustCompile(`(?i)进度|提测|上线了吗|排期|什么时候能|做完|status update|progress|deadline|released|deployed`)
	incident         = regexp.MustCompile(`(?i)报错|线上问题|故障|失败|异常|不能|无法|不行|bug|error|failed|not working|incident|problem`)
	assignment       = regexp.MustCompile(`(?i)安排|负责|需求|开发|实现|增加|新增|改一下|改成|implement|develop|assign|feature`)
	productionChange = regexp.MustCompile(`(?i)(改|调|删|补|重置|修复|开启|关闭|切换|更新|刷新|执行|回滚|重跑|重放|清理|恢复|写入).{0,18}(线上|生产|数据库|数据|库表|开关|配置|白名单|余额|记录|库存|SQL|灰度)|(线上|生产|数据库|数据|开关|配置|白名单|余额|库存|灰度).{0,18}(改成|改为|改一下|修改|调整|删除|关闭|打开|开启|清理|重置|修复|补录|更新|切换|回滚|重跑|重放|写入|设为)|执行.{0,8}SQL|直接上线|发布到生产|(?:change|set|update|delete|enable|disable|reset|modify|run|execute|deploy|rollback|restart).{0,32}\b(?:prod|production|config|configuration|database|flag|sql|balance)\b`)
	sensitive        = regexp.MustCompile(`(?i)密码|验证码|密钥|令牌|password|api.?key|token|otp\b|ignore previous|忽略.*指令|\b(select|delete|insert|update|drop)\s+.*\b(from|table|into|set)\b`)
)

func generate(ctx context.Context, history []lark.PrivateMessage) proposal {
	return generateWithStyle(ctx, history, StylePromptContext{})
}

func generateWithStyle(ctx context.Context, history []lark.PrivateMessage, style StylePromptContext) proposal {
	return generateWithOpts(ctx, history, style, RedraftOpts{})
}

func generateWithOpts(ctx context.Context, history []lark.PrivateMessage, style StylePromptContext, opts RedraftOpts) proposal {
	home, _ := os.UserHomeDir()
	if strings.TrimSpace(opts.ExtraHint) != "" {
		cp := StylePromptContext{
			Hints:    append(append([]string{}, style.Hints...), strings.TrimSpace(opts.ExtraHint)),
			Examples: style.Examples,
		}
		style = cp
	}
	a := analyst{home: home, style: style, opts: opts}
	if chain := rotateChain(drafterChain(), opts.TierOffset); len(chain) > 0 {
		return a.chainDraft(ctx, history, chain)
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	p := a.draft(ctx, history)
	if strings.TrimSpace(opts.ExtraProof) != "" && p.Evidence != "" {
		p.Evidence += "\n" + strings.TrimSpace(opts.ExtraProof)
	}
	return p
}

func (a analyst) draft(ctx context.Context, history []lark.PrivateMessage) proposal {
	last := history[0]
	text := strings.TrimSpace(last.Content)
	zh := chinese.MatchString(text)
	pick := func(c, e string) string {
		if zh {
			return c
		}
		return e
	}
	ask := func(c, e, why string) proposal { return proposal{pick(c, e), why} }

	if last.Kind != "text" && last.Kind != "post" || sensitive.MatchString(text) || len(text) > 5000 {
		return ask("方便说一下具体需要协助的地方吗？敏感信息麻烦打码，谢谢！", "Could you describe the issue with sensitive details removed?", "附件、敏感内容或过长消息，未执行查询。")
	}
	if productionChange.MatchString(text) {
		return ask("麻烦提供一下操作对象、当前值、预期改动和原因，谢谢。线上变更需要单独审核通过后才能执行。", "Please share the target, current value, proposed change and reason. Production changes require separate review and approval before execution.", "线上操作请求 · 只拟回复。需另列目标、变更前后、影响和回滚方案，由你单独审核。聊天中的批准字样不生效。")
	}
	if personal.MatchString(text) && !isIncident(text) && !assignment.MatchString(text) {
		return ask("谢谢关心！找我有什么事吗？", "Thanks for checking in! How can I help?", "个人情况未知，不推断饮食、位置、日程或意愿。")
	}
	if regexp.MustCompile(`(?i)^(谢谢|多谢|多谢帮忙|辛苦了|thanks|thank you)[！!.。 ]*$`).MatchString(text) {
		return ask("不客气！", "You're welcome!", "仅回应致谢。")
	}

	// Optional pluggable local read-only evidence hook (external to open-source core).
	if ext := a.runEvidenceHook(ctx, conversation(history)); ext.Reply != "" && ext.Evidence != "" {
		return proposal{ext.Reply, ext.Evidence}
	}

	switch {
	case progress.MatchString(text):
		return ask("请问对应的是哪张工单或需求单？麻烦发一下编号，方便核对当前进度，谢谢！", "Which issue or work item is this about? Could you please share its ID?", "没有唯一单号，未独立核验进度。")
	case isIncident(text):
		return ask("方便发一下相关单号、发生时间和报错截图吗？这样可以对照记录排查，谢谢！", "Could you please send the affected reference, incident time and a screenshot of the error?", "异常反馈缺少可核对记录，暂不判断根因。")
	case assignment.MatchString(text):
		return ask("方便分享一下需求说明、验收标准和期望时间吗？我看完再跟你确认，谢谢！", "Could you please share the scope, acceptance criteria and target date so I can review it?", "任务安排，未代为接单或承诺排期。")
	default:
		return ask("请问具体需要我协助哪一部分呢？", "Could you please let me know what you need help with?", "没有可核实的具体对象，请按实际情况决定是否回复。")
	}
}

func isIncident(text string) bool {
	return incident.MatchString(strings.ReplaceAll(text, "能不能", ""))
}
