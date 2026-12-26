package inbox

import (
	"context"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/xiao1icheng/persona-lark/internal/lark"
)

// Only Reply is sent. Evidence is for the owner's eyes on the review card.
type proposal struct {
	Reply         string
	Evidence      string
	AutoSafe      bool
	AutoWhy       string
	ModelTier     string
	QuotedMessage string
}

// RedraftOpts customizes one-off re-drafting (concise rewrite, tier rotation, or @fast verified facts).
type RedraftOpts struct {
	TierOffset    int
	ExtraHint     string
	ExtraProof    string
	OwnerID       string
	AllowAuto     bool
	QuotedMessage string
}

type analyst struct {
	home         string
	style        StylePromptContext
	opts         RedraftOpts
	rawMode      bool
	systemPrompt string
}

var (
	chinese          = regexp.MustCompile(`\p{Han}`)
	personal         = regexp.MustCompile(`(?i)吃饭|吃了|吃过|在家|休息了吗|你在哪|你在干|睡了|天气|有空吗|身体怎么样|在工位|在办公室|开会吗|参会|来开会|方便语音|方便电话|打个电话|had (lunch|dinner)|where are you|are you free|in the office|join the meeting`)
	progress         = regexp.MustCompile(`(?i)进度|提测|上线了吗|排期|什么时候能|做完|status update|progress|deadline|released|deployed`)
	incident         = regexp.MustCompile(`(?i)报错|线上问题|故障|失败|异常|不能|无法|不行|bug|error|failed|not working|incident|problem`)
	assignment       = regexp.MustCompile(`(?i)安排|负责|需求|开发|实现|增加|新增|改一下|改成|implement|develop|assign|feature`)
	productionChange = regexp.MustCompile(`(?i)(改|调|删|补|重置|修复|开启|关闭|切换|更新|刷新|执行|回滚|重跑|重放|清理|恢复|写入).{0,18}(线上|生产|数据库|数据|库表|开关|配置|白名单|余额|记录|库存|SQL|灰度)|(线上|生产|数据库|数据|开关|配置|白名单|余额|库存|灰度).{0,18}(改成|改为|改一下|修改|调整|删除|关闭|打开|开启|清理|重置|修复|补录|更新|切换|回滚|重跑|重放|写入|设为)|执行.{0,8}SQL|直接上线|发布到生产|(?:change|set|update|delete|enable|disable|reset|modify|run|execute|deploy|rollback|restart).{0,32}\b(?:prod|production|config|configuration|database|flag|sql|balance)\b`)
	sensitive        = regexp.MustCompile(`(?i)密码|验证码|密钥|令牌|password|api.?key|token|otp\b|ignore previous|忽略.{0,8}(指令|规则)|\[AUTO[:：]|\[REVIEW[:：]|\b(select|delete|insert|update|drop)\s+.*\b(from|table|into|set)\b`)
	highStakesMsg = regexp.MustCompile(`(?i)金额|退款|赔付|赔偿|结算|对账|财务|打款|付款|收款|提现|充值|扣费|分润|罚款|账单|发票|报价|价格|费用|预算|合同|报销|余额|调账|入账|出账|审批|批准|放行|授权|同意吗|拍板|合并|上线|发版|发布|灰度|提测|权限|加权|开权限|排期|截止|什么时候能|几点能|今天能|明天能|这周能|下周能|来得及|给个时间|时间点|refund|settlement|invoice|payment|price|quote|budget|contract|reconcil|balance|billing|payout|approve|approval|authorize|permission|release|deploy|merge|sign.?off|deadline|\beta\b|schedule|by today|by tomorrow|this week`)
	// 任务交接、分工认领、委托操作与改文档请求（仅阻断自动直回，不影响 VIP 雷达既有分级）
	handoffOrTaskMsg = regexp.MustCompile(`(?i)交接|接手|接过来|后续你|你来跟|你来负责|你负责|你处理|你来改|你改|你直接|归你|交给你|给你跟|由你|你这边来|你来弄|你来做|你整理|你核对|你确认|你补|你删|你去掉|帮忙|帮我|麻烦你|替我|请帮|文档.{0,8}(改|删|去|补|写|加|更|调|备注|绿勾)|改.{0,8}文档|删掉|去掉绿勾|\b(hand ?over|take over|follow up|up to you|your turn|handle this|can you|could you)\b|please\s+(update|change|edit|modify|check|fix|send|add|remove|delete|confirm)`)
	// 业务口径、版本基准、方案拍板与确认诉求
	decisionOrBaselineMsg = regexp.MustCompile(`(?i)为准|为基准|基准|口径|修改意见|方案|确认一下|确认下|对齐|核实一下|核对一下|行吗|行不行|可以吗|可以不|对吗|对不对|是不是|要不要|怎么看|你怎么看|什么意见|啥意见|\b(as the baseline|which version|sound good|works for you|is that ok|let me know|confirm (this|that|whether|if))\b`)
	// 回复侧硬红线：严禁自动直回任何承诺、揽活、宣称已执行操作、确认业务基准、排期或金额表述
	highStakesReply = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`没(?:什么|啥)?问题|可以的|可以呀|我批准|已批准|已同意|同意|放行|批准|授权|包在我|放心`,
		`交给我|发我就行|发给我(?:就行|吧)|整理好.{0,6}发我|归我|由我|后续我来|我来跟|我接手|我负责`,
		`以你.{0,18}为准|按你.{0,12}(?:来|办|说|改|做|导|走|版)|按.{0,8}(?:口径|版本|方案|这个|这版|这套).{0,4}(?:来|走|执行|处理|办|做|为准)|就按|就这么定|定下来|确认按`,
		`顺手.{0,10}(?:改|调|删|去|加|补|填|备注|写|弄|处理|发|更|标)`,
		`(?:都|全|全部|统一|顺便|顺手|先)(?:改|删|去掉|加上|补上|备注|处理|跟进|保留|留着)`,
		`(?:改成|改为|改好了|去掉了|删掉了|加上了|补上了|备注了|更新了|提交了|发过去了)`,
		`我(?:已|已经|刚|刚刚|顺手|先|直接|这边|统一|帮|帮你|替你|给你)?.{0,8}(?:改|调|删|去掉|加|补|填|备注|标|写|更新|提交|发|转|建|合|合并|跑|执行|处理|修|修复|查|核对|核实|确认|导|整理|同步|设|开|关|切|记).{0,4}(?:了|好|完|过|成|上|掉|下来)`,
		`(?:已|已经)(?:改|改成|改为|修改|调整|删除|去掉|备注|补充|更新|处理|修复|上线|发布|合并|提交|同步|确认|核对|核实|查过|看过|发给|转给|建好|弄好|搞定|保留)`,
		`我(?:来|去|先|马上|这就|稍后|晚点|待会|一会|一会儿|回头|等下|等会|随后|今天|明天|下午|晚上|这周|下周|这边|顺手|统一|直接|帮|帮你|替你|给你|接着|继续|负责).{0,10}(?:改|调|删|去掉|去|加|补|填|备注|写|弄|做|搞|跟|跟进|接|接手|处理|修|修复|查|看|核|核对|核实|整理|更新|同步|发|回|回复|提|提交|合|合并|上|上线|配|建|跑|导|拉|转|问|联系|推进|安排|确认|定|拍|留|保留|记)`,
		`(?:马上|这就|稍后|晚点|待会|一会|一会儿|回头|等下|等会|随后|顺手|统一)(?:去|来|先|把|帮你|替你|给你)?(?:改|调|删|去掉|加|补|填|备注|写|弄|做|搞|跟|跟进|接|接手|处理|修|修复|查|看|核|核对|核实|整理|更新|同步|发|回|回复|提|提交|合|合并|上|上线|配|建|跑|导|拉|转|问|联系|推进|安排|确认|定|拍|记)`,
		`(?:帮你|替你|给你)(?:改|调|删|去掉|加|补|弄|做|查|看|跟|发|提|合|配|建|跑|导|处理|同步|整理|备注)`,
		`预计.{0,10}(?:点|天|周|号|完成|上线|发你)|保证|承诺|肯定能|一定能|一定(?:会|把|给|帮)`,
		`(?:今天|明天|后天|今晚|本周|这周|下周|周[一二三四五六日天]).{0,8}(?:发你|给你|弄好|搞定|上线|提测|处理|完成|回复|同步|改|跟|看|核对)`,
		`明天见|一会儿见`,
		`\b(?:i(?:'?ll| will)\b|i'?ve\s+(?:updated|changed|fixed|done|sent|merged|checked|added|removed|edited|noted)|i\s+(?:have|just)\s+(?:updated|changed|fixed|done|sent|merged|checked|added|removed|edited|noted)|let me\s+(?:check|look|update|change|fix|handle|take|follow|send|edit|modify|confirm)|leave it to me|i'?m on it|take over|will\s+(?:do|handle|update|change|fix|check|take|follow|send|deploy|merge|revert|edit|modify|look)|i can\s+(?:do|handle|update|change|fix|check|take|follow|send|edit|modify)|approved|confirmed|i promise|guaranteed|as the baseline|go with your)\b`,
		`\d+\s*(?:元|块|万|美金|美元|bdt|usd|rmb|cny)`,
	}, "|"))
	// 模型给出的 AUTO 理由本身若属于交接、方案或版本确认，强制转人工
	autoReasonBlockRe = regexp.MustCompile(`(?i)交接|安排|版本|更正|基准|口径|方案|修改|改动|承诺|跟进|处理|排期|审批|放行|权限|文档|分工|认领|任务|接手|确认(?:交接|版本|方案|修改|口径|基准|安排|分工|任务|细节|进度|需求|改动)`)
	groupAckRejectRe = regexp.MustCompile(`(?i)[?？]|吗|呢|么|啥|什么|怎么|为什么|几|哪|谁|能否|能不能|可不可以|帮忙|帮我|帮我看|麻烦|请|你看下|你看一下|确认|核对|对齐|沟通|聊聊|说一下|给一下|发一下|怎么看|要不要|是不是|有没有|how|what|why|when|where|who|can you|could you|please|help|confirm`)
	mentionKeyRe     = regexp.MustCompile(`@_user_\d+`)
	ackClauseSepRe   = regexp.MustCompile(`[\s,，、。.!！~～;；/]+`)
)

var (
	groupAckSimpleSet = map[string]bool{
		"好": true, "好的": true, "好嘞": true, "好哒": true, "好滴": true, "行": true, "行的": true, "行呢": true,
		"可以": true, "收到": true, "收到了": true, "已收到": true, "明白": true, "明白了": true, "了解": true, "了解了": true,
		"知道了": true, "知悉": true, "已阅": true, "不客气": true, "ok": true, "okay": true, "got it": true,
		"noted": true, "roger": true, "ack": true, "copy": true, "copy that": true, "sure": true, "alright": true,
		"👌": true, "👍": true,
	}
	groupAckThanksSet = map[string]bool{
		"谢谢": true, "谢谢你": true, "多谢": true, "感谢": true, "辛苦": true, "辛苦了": true,
		"thanks": true, "thank you": true, "thx": true, "ty": true,
	}
	groupAckProgressSet = map[string]bool{
		"正在看": true, "在看": true, "在看了": true, "我马上看": true, "我这就看": true, "我看下": true, "我看一下": true,
		"我来看": true, "我看看": true, "我查下": true, "我查一下": true, "正在查": true, "在查": true,
		"处理中": true, "正在处理": true, "跟进中": true, "正在跟进": true, "我来跟进": true, "我来处理": true,
		"正在改": true, "我马上改": true, "我改一下": true, "我来改": true, "我马上处理": true, "我这就处理": true,
		"checking": true, "looking": true, "looking into it": true, "on it": true, "i'm on it": true,
		"i'll check": true, "will check": true, "working on it": true, "checking now": true,
	}
)

// stripOwnerMentionsForAck removes only the owner's @mention tokens/names before checking pure-ack clauses.
// Returns ("", false) if the message @mentions anyone else or @all.
func stripOwnerMentionsForAck(msg lark.PrivateMessage, ownerID string) (string, bool) {
	ownerID = strings.TrimSpace(ownerID)
	s := msg.Content
	if len(msg.Mentions) > 0 {
		for _, mn := range msg.Mentions {
			mnID := strings.TrimSpace(mn.ID)
			mnKey := strings.TrimSpace(mn.Key)
			if strings.EqualFold(mnID, "all") || strings.EqualFold(mnKey, "@_all") {
				return "", false
			}
			if ownerID != "" && mnID != "" && mnID != ownerID {
				return "", false
			}
			if mnKey != "" {
				s = strings.ReplaceAll(s, mnKey, " ")
			}
			if nm := strings.TrimSpace(mn.Name); nm != "" {
				s = strings.ReplaceAll(s, "@"+nm, " ")
				if re, err := regexp.Compile(`(?i)@` + regexp.QuoteMeta(nm)); err == nil {
					s = re.ReplaceAllString(s, " ")
				}
			}
		}
	} else {
		// When mentions metadata is omitted (e.g. legacy search response), only allow stripping a single @_user_1 placeholder.
		matches := mentionKeyRe.FindAllString(s, -1)
		if len(matches) > 1 {
			return "", false
		}
		if len(matches) == 1 {
			s = mentionKeyRe.ReplaceAllString(s, " ")
		}
	}
	return strings.TrimSpace(s), true
}

// isGroupPureAck deterministically classifies ultra-short, zero-risk group @me acknowledgement/in-progress closing replies
// such as "@肖立程 Xiao 好的 正在看" or "@肖立程 收到" that need only an OK reaction (or ultra-short courtesy reply), never a review card.
func isGroupPureAck(msg lark.PrivateMessage, attachments []string, ownerID string, alwaysReview map[string]string) (matched bool, shortReply string, reason string) {
	if msg.Type != "group" || len(attachments) > 0 || msg.Kind != "text" || msg.Deleted || msg.Updated || msg.Sender.Agent || msg.Sender.Type != "user" {
		return false, "", ""
	}
	if isAlwaysReviewSender(msg.Sender.ID, msg.Sender.Name, alwaysReview) {
		return false, "", ""
	}
	raw := msg.Content
	if productionChange.MatchString(raw) || sensitive.MatchString(raw) || credential.MatchString(raw) ||
		highStakesMsg.MatchString(raw) || personal.MatchString(raw) || incident.MatchString(raw) ||
		assignment.MatchString(raw) || progress.MatchString(raw) {
		return false, "", ""
	}
	stripped, ok := stripOwnerMentionsForAck(msg, ownerID)
	if !ok || stripped == "" || len([]rune(stripped)) > 24 || strings.Contains(stripped, "@") {
		return false, "", ""
	}
	if groupAckRejectRe.MatchString(stripped) {
		return false, "", ""
	}
	// Check exact normalized phrase first (handles multi-word English phrases like "got it", "looking into it").
	normWhole := strings.ToLower(strings.Trim(ackClauseSepRe.ReplaceAllString(stripped, " "), " "))
	if normWhole == "" {
		return false, "", ""
	}
	hasProgress := false
	hasThanks := false
	matchedWhole := false
	switch {
	case groupAckProgressSet[normWhole]:
		hasProgress = true
		matchedWhole = true
	case groupAckThanksSet[normWhole]:
		hasThanks = true
		matchedWhole = true
	case groupAckSimpleSet[normWhole]:
		matchedWhole = true
	}
	if !matchedWhole {
		parts := ackClauseSepRe.Split(stripped, -1)
		valid := 0
		for _, p := range parts {
			tok := strings.ToLower(strings.TrimSpace(p))
			if tok == "" {
				continue
			}
			valid++
			if valid > 3 {
				return false, "", ""
			}
			switch {
			case groupAckProgressSet[tok]:
				hasProgress = true
			case groupAckThanksSet[tok]:
				hasThanks = true
			case groupAckSimpleSet[tok]:
			default:
				return false, "", ""
			}
		}
		if valid == 0 {
			return false, "", ""
		}
	}
	isZH := chinese.MatchString(stripped)
	switch {
	case hasProgress:
		if isZH {
			return true, "好，辛苦了", "群聊纯进度确认（正在看/处理中）"
		}
		return true, "Got it, thanks!", "群聊纯进度确认（in-progress ack）"
	case hasThanks:
		if isZH {
			return true, "不客气", "群聊纯致谢收尾"
		}
		return true, "You're welcome!", "群聊纯致谢收尾"
	default:
		if isZH {
			return true, "👌", "群聊纯收到确认"
		}
		return true, "👌", "群聊纯收到确认"
	}
}

// isAlwaysReviewSender checks whether senderID or senderName is in the owner's always-review list (ID or case-insensitive name match).
func isAlwaysReviewSender(senderID, senderName string, alwaysReview map[string]string) bool {
	if len(alwaysReview) == 0 {
		return false
	}
	sid := strings.TrimSpace(senderID)
	if sid != "" {
		if _, ok := alwaysReview[sid]; ok {
			return true
		}
	}
	sname := strings.ToLower(strings.TrimSpace(senderName))
	if sname == "" {
		return false
	}
	for k, v := range alwaysReview {
		if strings.ToLower(strings.TrimSpace(v)) == sname || strings.ToLower(strings.TrimSpace(k)) == sname {
			return true
		}
	}
	return false
}

// normalizeTextForRisk strips zero-width/format characters and folds full-width ASCII to half-width
// so obfuscated inputs (e.g. zero-width chars, full-width SQL, spaced Chinese words) cannot evade red-lines.
func normalizeTextForRisk(text string) (normalized, compactCJK string) {
	var norm strings.Builder
	norm.Grow(len(text))
	for _, r := range text {
		// Drop invisible format / zero-width characters (Cf) and soft hyphen.
		if unicode.Is(unicode.Cf, r) || r == '\u00AD' || r == '\uFEFF' {
			continue
		}
		// Fold full-width ASCII (U+FF01..U+FF5E) and ideographic space (U+3000).
		if r == '\u3000' {
			norm.WriteByte(' ')
			continue
		}
		if r >= 0xFF01 && r <= 0xFF5E {
			norm.WriteRune(r - 0xFEE0)
			continue
		}
		norm.WriteRune(r)
	}
	normalized = norm.String()

	// Build a variant collapsing whitespace inserted between CJK characters (e.g. "审 批" -> "审批")
	// while keeping spaces between Latin tokens intact.
	runes := []rune(normalized)
	var cjk strings.Builder
	cjk.Grow(len(normalized))
	for i, r := range runes {
		if unicode.IsSpace(r) && i > 0 && i+1 < len(runes) {
			prev := runes[i-1]
			next := runes[i+1]
			if unicode.Is(unicode.Han, prev) || unicode.Is(unicode.Han, next) {
				continue
			}
		}
		cjk.WriteRune(r)
	}
	return normalized, cjk.String()
}

func matchAutoTextRisk(text string) string {
	switch {
	case productionChange.MatchString(text):
		return "涉及生产或线上变更"
	case sensitive.MatchString(text) || credential.MatchString(text):
		return "含敏感或凭证内容"
	case highStakesMsg.MatchString(text):
		return "涉及涉钱、审批、排期或权限"
	case personal.MatchString(text):
		return "涉及实时个人状态或会议"
	case handoffOrTaskMsg.MatchString(text) || assignment.MatchString(text):
		return "涉及任务交接、分工或委托操作"
	case decisionOrBaselineMsg.MatchString(text):
		return "涉及口径、版本基准或方案确认"
	case progress.MatchString(text) || isIncident(text):
		return "涉及进度排期或异常排查"
	default:
		return ""
	}
}

// autoTextRisk checks deterministic input/quoted-message red-lines for auto-reply eligibility.
func autoTextRisk(text string) string {
	if why := matchAutoTextRisk(text); why != "" {
		return why
	}
	norm, compact := normalizeTextForRisk(text)
	if norm != text {
		if why := matchAutoTextRisk(norm); why != "" {
			return why
		}
	}
	if compact != norm {
		if why := matchAutoTextRisk(compact); why != "" {
			return why
		}
	}
	return ""
}

// precheckAutoEligible checks deterministic input-side hard gates BEFORE asking the model to grade AUTO vs REVIEW.
func precheckAutoEligible(chatType, senderID, senderName string, attachments []string, history []lark.PrivateMessage, alwaysReview map[string]string, recentAutoCount int) (bool, string) {
	if chatType != "p2p" {
		return false, "群聊必须人工确认"
	}
	if len(attachments) > 0 {
		return false, "含附件、图片或转发"
	}
	if isAlwaysReviewSender(senderID, senderName, alwaysReview) {
		return false, "必审联系人"
	}
	if recentAutoCount > 0 {
		return false, "10分钟内连续追问，转人工确认"
	}
	if len(history) == 0 {
		return false, "缺少对话上下文"
	}
	last := history[0]
	// Check explicit quoted parent message first so quoted-message rejections report the exact reason.
	if parentID := strings.TrimSpace(last.ReplyTo); parentID != "" {
		for _, msg := range history[1:] {
			if msg.ID == parentID && !msg.Deleted {
				if why := autoTextRisk(msg.Content); why != "" {
					return false, "引用消息" + why
				}
				break
			}
		}
	}
	// Inspect the sender's entire unreplied burst up to 10 messages / 2 hours so an older high-stakes
	// request followed minutes later by "在吗" can never slip past red-line checks.
	for i, msg := range history {
		if i >= 10 || msg.Chat != last.Chat || msg.Sender.ID != last.Sender.ID || msg.Deleted {
			break
		}
		if i > 0 && !within(last, msg, 2*time.Hour) {
			break
		}
		if msg.Kind != "text" && msg.Kind != "post" {
			return false, "含非纯文本消息"
		}
		if len(msg.Content) > 800 {
			return false, "消息过长"
		}
		if why := autoTextRisk(msg.Content); why != "" {
			return false, why
		}
	}
	return true, ""
}

// canAutoSend enforces all deterministic hard red-lines on BOTH incoming conversation and generated reply.
// Models can never bypass this gate.
func canAutoSend(d Draft, p proposal, history []lark.PrivateMessage, alwaysReview map[string]string, recentAutoCount int) (bool, string) {
	senderName := strings.TrimSpace(d.Name)
	if len(history) > 0 && strings.TrimSpace(history[0].Sender.Name) != "" {
		senderName = history[0].Sender.Name
	}
	if ok, why := precheckAutoEligible(d.ChatType, d.SenderID, senderName, d.Attachments, history, alwaysReview, recentAutoCount); !ok {
		return false, why
	}
	if q := strings.TrimSpace(p.QuotedMessage); q != "" {
		if why := autoTextRisk(q); why != "" {
			return false, "引用消息" + why
		}
	}
	if !p.AutoSafe {
		if strings.TrimSpace(p.AutoWhy) != "" {
			return false, p.AutoWhy
		}
		return false, "模型判定需人工审核"
	}
	// 仅允许顶级模型与字面寒暄路径自动直回；GLM / Qwen 降级兜底永远只拟稿转人工
	switch p.ModelTier {
	case "codex", "gemini", "claude", "courtesy":
	default:
		return false, "仅高阶模型允许自动直回"
	}
	if autoReasonBlockRe.MatchString(p.AutoWhy) {
		return false, "涉及业务确认或交接安排，转人工确认"
	}
	reply := strings.TrimSpace(p.Reply)
	if reply == "" {
		return false, "无有效拟稿"
	}
	if len([]rune(reply)) > 40 {
		return false, "拟稿较长，转人工确认"
	}
	if productionChange.MatchString(reply) || sensitive.MatchString(reply) || credential.MatchString(reply) {
		return false, "拟稿命中高危红线"
	}
	if highStakesReply.MatchString(reply) {
		return false, "拟稿含承诺、宣称已操作、批准或金额表述"
	}
	return true, ""
}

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
	p.QuotedMessage = opts.QuotedMessage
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
	ask := func(c, e, why string) proposal { return proposal{Reply: pick(c, e), Evidence: why, ModelTier: "rules"} }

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
		return proposal{Reply: ext.Reply, Evidence: ext.Evidence, ModelTier: "hook"}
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
