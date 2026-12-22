package inbox

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
)

const (
	styleMemoryVersion = 1
	maxStyleExamples   = 40
	maxSeenEntries     = 500
	maxPromptExamples  = 6
	maxCustomRules     = 6
)

var (
	whitespaceRun  = regexp.MustCompile(`\s+`)
	promptInjectRe = regexp.MustCompile(`(?i)<\|im_(?:start|end)\|>|ignore previous|忽略.{0,8}指令|system\s*:`)
)

// StyleExample stores a single redacted local feedback pair for style learning.
type StyleExample struct {
	SourceID   string    `json:"source_id"`
	PeerID     string    `json:"peer_id,omitempty"`
	At         time.Time `json:"at"`
	Incoming   string    `json:"incoming"`
	AIDraft    string    `json:"ai_draft"`
	OwnerReply string    `json:"owner_reply"`
	Outcome    string    `json:"outcome"`
}

// PeerToneProfile configures per-contact tone preference stored locally (0600).
type PeerToneProfile struct {
	PeerID     string    `json:"peer_id"`
	Name       string    `json:"name,omitempty"`
	Preset     string    `json:"preset"` // "" | concise | formal | english | warm
	CustomHint string    `json:"custom_hint,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// StyleStats tracks cumulative local drafting & self-learning metrics across restarts.
type StyleStats struct {
	SentAsIs       int `json:"sent_as_is"`
	SentEdited     int `json:"sent_edited"`
	OwnerReplied   int `json:"owner_replied"`
	Skipped        int `json:"skipped"`
	Superseded     int `json:"superseded"`
	CoalescedSaved int `json:"coalesced_saved"`
}

// StyleMemory is persisted locally (0600) in <home>/style_memory.json.
type StyleMemory struct {
	Version     int                        `json:"version"`
	UpdatedAt   time.Time                  `json:"updated_at"`
	Stats       StyleStats                 `json:"stats"`
	CustomRules []string                   `json:"custom_rules,omitempty"`
	PeerTones   map[string]PeerToneProfile `json:"peer_tones,omitempty"`
	Examples    []StyleExample             `json:"examples,omitempty"`
	Seen        map[string]string          `json:"seen,omitempty"`
	SeenOrder   []string                   `json:"seen_order,omitempty"`
}

// StyleFewShot is a compact sanitized contrast pair injected into model context.
type StyleFewShot struct {
	Incoming   string `json:"对方"`
	AIDraft    string `json:"原拟稿"`
	OwnerReply string `json:"用户实际回复"`
}

// StylePromptContext is the bounded, injection-safe style hint passed to drafters.
type StylePromptContext struct {
	Hints    []string       `json:"风格要点,omitempty"`
	Examples []StyleFewShot `json:"近期对照,omitempty"`
}

func (c StylePromptContext) Empty() bool {
	return len(c.Hints) == 0 && len(c.Examples) == 0
}

// StyleSummary is exposed read-only via Snapshot() for observability and weekly self-checks.
type StyleSummary struct {
	SentAsIs         int       `json:"sent_as_is"`
	SentEdited       int       `json:"sent_edited"`
	OwnerReplied     int       `json:"owner_replied"`
	Skipped          int       `json:"skipped"`
	Superseded       int       `json:"superseded"`
	CoalescedSaved   int       `json:"coalesced_saved"`
	TotalResolved    int       `json:"total_resolved"`
	AdoptionRatePct  float64   `json:"adoption_rate_pct"`
	ExamplesCount    int       `json:"examples_count"`
	CustomRulesCount int       `json:"custom_rules_count"`
	AvgOwnerRunes    int       `json:"avg_owner_runes"`
	AvgAIRunes       int       `json:"avg_ai_runes"`
	DebounceSec      int       `json:"debounce_sec"`
	UpdatedAt        time.Time `json:"updated_at,omitempty"`
}

type styleStore struct {
	mu   sync.Mutex
	path string
	data StyleMemory
}

func resolveStylePath(home string) string {
	if custom := strings.TrimSpace(os.Getenv("STUDIO_INBOX_STYLE_FILE")); custom != "" {
		return custom
	}
	return filepath.Join(home, "style_memory.json")
}

func openStyleStore(path string) *styleStore {
	s := &styleStore{
		path: path,
		data: StyleMemory{
			Version:   styleMemoryVersion,
			PeerTones: map[string]PeerToneProfile{},
			Seen:      map[string]string{},
		},
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Print("本地风格记忆读取失败，已使用空状态继续")
		}
		return s
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return s
	}
	var loaded StyleMemory
	if err := json.Unmarshal(b, &loaded); err != nil {
		log.Print("本地风格记忆文件损坏，已重置为安全空状态")
		return s
	}
	if loaded.Seen == nil {
		loaded.Seen = map[string]string{}
	}
	if loaded.PeerTones == nil {
		loaded.PeerTones = map[string]PeerToneProfile{}
	}
	if loaded.Version == 0 {
		loaded.Version = styleMemoryVersion
	}
	s.data = loaded
	return s
}

func (s *styleStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	s.data.Version = styleMemoryVersion
	s.data.UpdatedAt = time.Now().UTC()
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".style-memory-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *styleStore) markSeenLocked(key, outcome string) bool {
	if key == "" {
		return false
	}
	if _, exists := s.data.Seen[key]; exists {
		return false
	}
	s.data.Seen[key] = outcome
	s.data.SeenOrder = append(s.data.SeenOrder, key)
	for len(s.data.SeenOrder) > maxSeenEntries {
		oldest := s.data.SeenOrder[0]
		s.data.SeenOrder = s.data.SeenOrder[1:]
		delete(s.data.Seen, oldest)
	}
	return true
}

func (s *styleStore) appendExampleLocked(ex StyleExample) {
	s.data.Examples = append(s.data.Examples, ex)
	if len(s.data.Examples) > maxStyleExamples {
		s.data.Examples = s.data.Examples[len(s.data.Examples)-maxStyleExamples:]
	}
}

func cleanForLearning(raw string, maxRunes int) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if len([]rune(trimmed)) > 300 {
		return "", false
	}
	if sensitive.MatchString(trimmed) || credential.MatchString(trimmed) || productionChange.MatchString(trimmed) || promptInjectRe.MatchString(trimmed) {
		return "", false
	}
	cleaned := cleanText(trimmed)
	if cleaned == "" || strings.Contains(cleaned, "[已隐藏]") || strings.Contains(cleaned, "老大") || strings.Contains(cleaned, "SKIP") {
		return "", false
	}
	cleaned = strings.TrimSpace(whitespaceRun.ReplaceAllString(cleaned, " "))
	if cleaned == "" {
		return "", false
	}
	runes := []rune(cleaned)
	if len(runes) > maxRunes {
		cleaned = string(runes[:maxRunes]) + "…"
	}
	return cleaned, true
}

// RecordOwnerReply captures a redacted contrast pair when the owner replies directly instead of sending the AI draft.
func (s *styleStore) RecordOwnerReply(d Draft, ownerMsg lark.PrivateMessage) {
	if s == nil || d.Source == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.markSeenLocked(d.Source, "owner_replied") {
		return
	}
	s.data.Stats.OwnerReplied++
	if !ownerMsg.Deleted && (ownerMsg.Kind == "text" || ownerMsg.Kind == "post") && d.Reply != "" && d.Preview != "" {
		in, okIn := cleanForLearning(d.Preview, 80)
		ai, okAI := cleanForLearning(d.Reply, 100)
		own, okOwn := cleanForLearning(ownerMsg.Content, 100)
		if okIn && okAI && okOwn {
			s.appendExampleLocked(StyleExample{
				SourceID:   d.Source,
				PeerID:     d.SenderID,
				At:         time.Now().UTC(),
				Incoming:   in,
				AIDraft:    ai,
				OwnerReply: own,
				Outcome:    "owner_replied",
			})
		}
	}
	if err := s.saveLocked(); err != nil {
		log.Print("本地风格记忆保存失败")
	}
}

// RecordSent records a draft that the owner approved and sent as-is.
func (s *styleStore) RecordSent(d Draft) {
	if s == nil || d.Source == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.markSeenLocked(d.Source, "sent_as_is") {
		return
	}
	s.data.Stats.SentAsIs++
	if d.Reply != "" && d.Preview != "" {
		in, okIn := cleanForLearning(d.Preview, 80)
		ai, okAI := cleanForLearning(d.Reply, 100)
		if okIn && okAI {
			s.appendExampleLocked(StyleExample{
				SourceID:   d.Source,
				PeerID:     d.SenderID,
				At:         time.Now().UTC(),
				Incoming:   in,
				AIDraft:    ai,
				OwnerReply: ai,
				Outcome:    "sent_as_is",
			})
		}
	}
	if err := s.saveLocked(); err != nil {
		log.Print("本地风格记忆保存失败")
	}
}

// RecordEditedSend records a draft that the owner edited inline before sending — highest-signal style feedback.
func (s *styleStore) RecordEditedSend(origDraft Draft, finalText string) {
	if s == nil || origDraft.Source == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.markSeenLocked(origDraft.Source, "sent_edited") {
		return
	}
	s.data.Stats.SentEdited++
	if origDraft.Reply != "" && origDraft.Preview != "" && strings.TrimSpace(finalText) != "" {
		in, okIn := cleanForLearning(origDraft.Preview, 80)
		ai, okAI := cleanForLearning(origDraft.Reply, 100)
		own, okOwn := cleanForLearning(finalText, 100)
		if okIn && okAI && okOwn {
			s.appendExampleLocked(StyleExample{
				SourceID:   origDraft.Source,
				PeerID:     origDraft.SenderID,
				At:         time.Now().UTC(),
				Incoming:   in,
				AIDraft:    ai,
				OwnerReply: own,
				Outcome:    "sent_edited",
			})
		}
	}
	if err := s.saveLocked(); err != nil {
		log.Print("本地风格记忆保存失败")
	}
}

// RecordSkipped records a draft explicitly dismissed by the owner.
func (s *styleStore) RecordSkipped(sourceID string) {
	if s == nil || sourceID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.markSeenLocked(sourceID, "skipped") {
		return
	}
	s.data.Stats.Skipped++
	if err := s.saveLocked(); err != nil {
		log.Print("本地风格记忆保存失败")
	}
}

// RecordSuperseded records a pending draft invalidated by a newer incoming message.
func (s *styleStore) RecordSuperseded(sourceID string) {
	if s == nil || sourceID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.markSeenLocked(sourceID, "superseded") {
		return
	}
	s.data.Stats.Superseded++
	if err := s.saveLocked(); err != nil {
		log.Print("本地风格记忆保存失败")
	}
}

// RecordCoalesced records a wasted model call saved by burst debouncing.
func (s *styleStore) RecordCoalesced(msgID string) {
	if s == nil || msgID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.markSeenLocked("coalesced:"+msgID, "coalesced") {
		return
	}
	s.data.Stats.CoalescedSaved++
	if err := s.saveLocked(); err != nil {
		log.Print("本地风格记忆保存失败")
	}
}

// SetPeerTone saves or clears a per-contact tone preset & optional custom hint.
func (s *styleStore) SetPeerTone(peerID, name, preset, customHint string) error {
	if s == nil {
		return nil
	}
	peerID = strings.TrimSpace(peerID)
	if peerID == "" {
		return fmt.Errorf("缺少联系人 ID")
	}
	preset = strings.ToLower(strings.TrimSpace(preset))
	switch preset {
	case "", "default", "concise", "formal", "english", "warm":
		if preset == "default" {
			preset = ""
		}
	default:
		return fmt.Errorf("不支持的语气预设：%s", preset)
	}
	cleanedHint := ""
	if strings.TrimSpace(customHint) != "" {
		c, ok := cleanForLearning(customHint, 100)
		if !ok {
			return fmt.Errorf("语气备注包含不允许的内容或过长")
		}
		cleanedHint = c
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.PeerTones == nil {
		s.data.PeerTones = map[string]PeerToneProfile{}
	}
	if preset == "" && cleanedHint == "" {
		delete(s.data.PeerTones, peerID)
	} else {
		s.data.PeerTones[peerID] = PeerToneProfile{
			PeerID:     peerID,
			Name:       strings.TrimSpace(name),
			Preset:     preset,
			CustomHint: cleanedHint,
			UpdatedAt:  time.Now().UTC(),
		}
	}
	return s.saveLocked()
}

// PeerTonesMap returns a snapshot copy of configured per-contact tone profiles.
func (s *styleStore) PeerTonesMap() map[string]PeerToneProfile {
	if s == nil {
		return map[string]PeerToneProfile{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]PeerToneProfile, len(s.data.PeerTones))
	for k, v := range s.data.PeerTones {
		out[k] = v
	}
	return out
}

func peerTonePresetHint(preset string) string {
	switch preset {
	case "concise":
		return "对该联系人采用极简直给口吻：1–2 句说清核心结论，不要客套铺垫。"
	case "formal":
		return "对该联系人采用正式礼貌措辞：表达完整得体、条理清晰、少口语缩写。"
	case "english":
		return "For this contact, reply in simple, concise everyday English with clear next steps."
	case "warm":
		return "对该联系人保持温和友好、积极协作的语气，回应及时且自然。"
	default:
		return ""
	}
}

// PromptContext distills bounded, safe style hints and recent contrast examples for model drafters.
func (s *styleStore) PromptContext() StylePromptContext {
	return s.PromptContextForPeer("")
}

// PromptContextForPeer distills style hints prioritizing a specific contact's tone profile and examples.
func (s *styleStore) PromptContextForPeer(peerID string) StylePromptContext {
	if s == nil {
		return StylePromptContext{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var ctx StylePromptContext

	// 0. Contact-specific tone preset and custom hint take top priority.
	if peerID != "" && s.data.PeerTones != nil {
		if prof, ok := s.data.PeerTones[peerID]; ok {
			if h := peerTonePresetHint(prof.Preset); h != "" {
				ctx.Hints = append(ctx.Hints, h)
			}
			if prof.CustomHint != "" {
				if cleaned, ok := cleanForLearning(prof.CustomHint, 100); ok {
					ctx.Hints = append(ctx.Hints, cleaned)
				}
			}
		}
	}

	// 1. User-approved explicit custom rules (sanitized & capped).
	for _, r := range s.data.CustomRules {
		if len(ctx.Hints) >= maxCustomRules+2 {
			break
		}
		if cleaned, ok := cleanForLearning(r, 100); ok {
			ctx.Hints = append(ctx.Hints, cleaned)
		}
	}

	// 2. Collect owner-edited & owner-replied contrast pairs (prioritize same-peer examples first).
	var peerPairs, otherPairs []StyleExample
	for _, ex := range s.data.Examples {
		if (ex.Outcome == "owner_replied" || ex.Outcome == "sent_edited") && ex.OwnerReply != "" && ex.AIDraft != "" {
			if peerID != "" && ex.PeerID == peerID {
				peerPairs = append(peerPairs, ex)
			} else {
				otherPairs = append(otherPairs, ex)
			}
		}
	}
	ownerPairs := append(append([]StyleExample{}, otherPairs...), peerPairs...)
	if len(ownerPairs) >= 3 {
		var sumOwner, sumAI, exclOwner, exclAI int
		for _, ex := range ownerPairs {
			sumOwner += len([]rune(ex.OwnerReply))
			sumAI += len([]rune(ex.AIDraft))
			if strings.ContainsAny(ex.OwnerReply, "!！") {
				exclOwner++
			}
			if strings.ContainsAny(ex.AIDraft, "!！") {
				exclAI++
			}
		}
		avgOwner := int(math.Round(float64(sumOwner) / float64(len(ownerPairs))))
		avgAI := int(math.Round(float64(sumAI) / float64(len(ownerPairs))))
		if avgAI > 0 && float64(avgOwner) <= float64(avgAI)*0.72 {
			ctx.Hints = append(ctx.Hints, fmt.Sprintf("用户实际回复通常更简短（平均约 %d 字，AI 原稿约 %d 字），请更精炼直给、减少客套铺垫。", avgOwner, avgAI))
		} else if avgOwner > 0 && float64(avgOwner) >= float64(avgAI)*1.4 {
			ctx.Hints = append(ctx.Hints, fmt.Sprintf("用户实际回复通常比原稿更具体（平均约 %d 字），请尽量把关键信息一次说清。", avgOwner))
		}
		if exclAI >= len(ownerPairs)/2+1 && exclOwner == 0 {
			ctx.Hints = append(ctx.Hints, "用户日常回复极少使用感叹号，请保持平实克制语气。")
		}
	}

	// Prioritize peer-specific contrast pairs first; fall back to global pairs once >= 2 total examples exist.
	if len(peerPairs) >= 1 || len(ownerPairs) >= 2 {
		picked := make([]StyleExample, 0, maxPromptExamples)
		for i := len(peerPairs) - 1; i >= 0 && len(picked) < maxPromptExamples; i-- {
			picked = append(picked, peerPairs[i])
		}
		if len(ownerPairs) >= 2 {
			for i := len(otherPairs) - 1; i >= 0 && len(picked) < maxPromptExamples; i-- {
				picked = append(picked, otherPairs[i])
			}
		}
		for i := len(picked) - 1; i >= 0; i-- {
			ex := picked[i]
			ctx.Examples = append(ctx.Examples, StyleFewShot{
				Incoming:   ex.Incoming,
				AIDraft:    ex.AIDraft,
				OwnerReply: ex.OwnerReply,
			})
		}
	}

	return ctx
}

// Summary returns aggregate metrics for Studio UI / weekly self-iteration checks.
func (s *styleStore) Summary(debounceSec int) StyleSummary {
	if s == nil {
		return StyleSummary{DebounceSec: debounceSec}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.data.Stats
	total := st.SentAsIs + st.SentEdited + st.OwnerReplied + st.Skipped + st.Superseded
	var rate float64
	if total > 0 {
		rate = math.Round(float64(st.SentAsIs+st.SentEdited)*1000/float64(total)) / 10
	}
	var sumOwner, sumAI, cnt int
	for _, ex := range s.data.Examples {
		if (ex.Outcome == "owner_replied" || ex.Outcome == "sent_edited") && ex.OwnerReply != "" && ex.AIDraft != "" {
			sumOwner += len([]rune(ex.OwnerReply))
			sumAI += len([]rune(ex.AIDraft))
			cnt++
		}
	}
	avgOwner, avgAI := 0, 0
	if cnt > 0 {
		avgOwner = int(math.Round(float64(sumOwner) / float64(cnt)))
		avgAI = int(math.Round(float64(sumAI) / float64(cnt)))
	}
	return StyleSummary{
		SentAsIs:         st.SentAsIs,
		SentEdited:       st.SentEdited,
		OwnerReplied:     st.OwnerReplied,
		Skipped:          st.Skipped,
		Superseded:       st.Superseded,
		CoalescedSaved:   st.CoalescedSaved,
		TotalResolved:    total,
		AdoptionRatePct:  rate,
		ExamplesCount:    len(s.data.Examples),
		CustomRulesCount: len(s.data.CustomRules),
		AvgOwnerRunes:    avgOwner,
		AvgAIRunes:       avgAI,
		DebounceSec:      debounceSec,
		UpdatedAt:        s.data.UpdatedAt,
	}
}

// StyleSnapshot exposes sanitized learned examples and custom rules for Persona UI management.
type StyleSnapshot struct {
	Examples    []StyleExample `json:"examples"`
	CustomRules []string       `json:"custom_rules"`
	Summary     StyleSummary   `json:"summary"`
}

func (s *styleStore) ListSnapshot(debounceSec int) StyleSnapshot {
	if s == nil {
		return StyleSnapshot{Summary: StyleSummary{DebounceSec: debounceSec}}
	}
	sum := s.Summary(debounceSec)
	s.mu.Lock()
	defer s.mu.Unlock()
	exs := make([]StyleExample, len(s.data.Examples))
	copy(exs, s.data.Examples)
	// Return newest first for easier review & cleanup.
	for i, j := 0, len(exs)-1; i < j; i, j = i+1, j-1 {
		exs[i], exs[j] = exs[j], exs[i]
	}
	rules := make([]string, len(s.data.CustomRules))
	copy(rules, s.data.CustomRules)
	return StyleSnapshot{Examples: exs, CustomRules: rules, Summary: sum}
}

func (s *styleStore) DeleteExample(sourceID string) (bool, error) {
	if s == nil {
		return false, nil
	}
	id := strings.TrimSpace(sourceID)
	if id == "" {
		return false, fmt.Errorf("缺少样本标识")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	kept := make([]StyleExample, 0, len(s.data.Examples))
	for _, ex := range s.data.Examples {
		if ex.SourceID == id && !found {
			found = true
			continue
		}
		kept = append(kept, ex)
	}
	if !found {
		return false, nil
	}
	s.data.Examples = kept
	s.data.UpdatedAt = time.Now().UTC()
	return true, s.saveLocked()
}

func (s *styleStore) ClearExamples() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Examples = nil
	s.data.UpdatedAt = time.Now().UTC()
	return s.saveLocked()
}

func (s *styleStore) AddCustomRule(rule string) error {
	if s == nil {
		return nil
	}
	clean := strings.TrimSpace(whitespaceRun.ReplaceAllString(rule, " "))
	if clean == "" {
		return fmt.Errorf("风格规则不能为空")
	}
	if len([]rune(clean)) > 80 {
		clean = string([]rune(clean)[:80])
	}
	if promptInjectRe.MatchString(clean) {
		return fmt.Errorf("规则包含不安全指令关键词，已拦截")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.data.CustomRules {
		if strings.EqualFold(strings.TrimSpace(existing), clean) {
			return nil
		}
	}
	if len(s.data.CustomRules) >= maxCustomRules {
		return fmt.Errorf("最多保留 %d 条自定义风格规则，请先删除旧规则", maxCustomRules)
	}
	s.data.CustomRules = append(s.data.CustomRules, clean)
	s.data.UpdatedAt = time.Now().UTC()
	return s.saveLocked()
}

func (s *styleStore) DeleteCustomRule(index int) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < 0 || index >= len(s.data.CustomRules) {
		return false, nil
	}
	s.data.CustomRules = append(s.data.CustomRules[:index], s.data.CustomRules[index+1:]...)
	s.data.UpdatedAt = time.Now().UTC()
	return true, s.saveLocked()
}

func (m *Monitor) StyleMemorySnapshot() StyleSnapshot {
	return m.style.ListSnapshot(int(debounceWindow() / time.Second))
}

func (m *Monitor) DeleteStyleExample(sourceID string) (bool, error) {
	return m.style.DeleteExample(sourceID)
}

func (m *Monitor) ClearStyleExamples() error {
	return m.style.ClearExamples()
}

func (m *Monitor) AddStyleRule(rule string) error {
	return m.style.AddCustomRule(rule)
}

func (m *Monitor) DeleteStyleRule(index int) (bool, error) {
	return m.style.DeleteCustomRule(index)
}
