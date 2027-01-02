// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type triageRecordingBot struct {
	mu      sync.Mutex
	texts   []string
	patches []struct {
		msgID string
		card  map[string]any
	}
}

func (b *triageRecordingBot) SendCard(context.Context, string, map[string]any) (string, error) {
	return "om_sent", nil
}
func (b *triageRecordingBot) ReplyCard(context.Context, string, map[string]any, bool) (string, error) {
	return "om_reply", nil
}
func (b *triageRecordingBot) SendText(_ context.Context, chatID, text string) (string, error) {
	b.mu.Lock()
	b.texts = append(b.texts, chatID+":"+text)
	b.mu.Unlock()
	return "om_txt", nil
}
func (b *triageRecordingBot) PatchCard(_ context.Context, messageID string, card map[string]any) error {
	b.mu.Lock()
	b.patches = append(b.patches, struct {
		msgID string
		card  map[string]any
	}{msgID: messageID, card: card})
	b.mu.Unlock()
	return nil
}

func (b *triageRecordingBot) lastPatchJSON() (string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.patches) == 0 {
		return "", ""
	}
	last := b.patches[len(b.patches)-1]
	raw, _ := json.Marshal(last.card)
	return last.msgID, string(raw)
}

func (b *triageRecordingBot) textCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.texts)
}

func newTriageTestEngine(t *testing.T) (*Engine, *store.Store, *triageRecordingBot) {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner"
	cfg.OwnerChatID = "on_owner"
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cmdBot := &triageRecordingBot{}
	eng := NewEngine(cfg, st, nil, cmdBot, nil)
	eng.SetLeaderEpoch(1)
	return eng, st, cmdBot
}

func persistTriageMeta(t *testing.T, st *store.Store, cardMsgID string, total, resolved, active int, ids ...string) {
	t.Helper()
	raw, err := json.Marshal(store.TriageCardMeta{
		TotalScanned:  total,
		ResolvedCount: resolved,
		ActiveCount:   active,
		ItemIDs:       ids,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetKV(store.TriageCardMetaKey(cardMsgID), string(raw)); err != nil {
		t.Fatal(err)
	}
}

func TestTriageCardActions_EndToEndApproveDismissAndPatchCard(t *testing.T) {
	eng, st, cmdBot := newTriageTestEngine(t)

	it1 := store.TriageItem{
		ID:              "trg_1111111111",
		Category:        "decision",
		Source:          "dm",
		Title:           "[私聊] Bob",
		Summary:         "S00230 今天先调库吗？",
		Evidence:        "近16h未回复私聊",
		ProposedReply:   "收到，S00230 按 12 月 22 日先调库处置。",
		TargetChatID:    "oc_lisi_dm",
		TargetMessageID: "om_lisi_msg",
		VerifierMode:    "persona_verified",
		CreatedAt:       time.Now(),
	}
	it2 := store.TriageItem{
		ID:            "trg_2222222222",
		Category:      "decision",
		Source:        "dm",
		Title:         "[私聊] 卢东阳",
		Summary:       "7月22日记录已核完",
		Evidence:      "近16h未回复私聊",
		ProposedReply: "",
		TargetChatID:  "oc_lu_dm",
		VerifierMode:  "heuristic_fallback",
		CreatedAt:     time.Now(),
	}
	_ = st.UpsertTriageItem(it1)
	_ = st.UpsertTriageItem(it2)
	persistTriageMeta(t, st, "om_triage_card_e2e", 25, 0, 23, it1.ID, it2.ID)

	var sentItems []store.TriageItem
	eng.SetShortcuts(ShortcutDeps{
		SendTriageReply: func(_ context.Context, item store.TriageItem) error {
			sentItems = append(sentItems, item)
			return nil
		},
	})

	// 1. Approve verified item -> sends via user-identity callback, NEVER via commandBot.SendText, and patches card.
	err := eng.HandleCardAction(context.Background(), CardAction{
		EventID:      "ev_approve_1",
		SenderOpenID: "ou_owner",
		MessageID:    "om_triage_card_e2e",
		ChatID:       "oc_cmd_p2p",
		Kind:         "triage_approve",
		TriageID:     it1.ID,
	})
	if err != nil {
		t.Fatalf("triage_approve failed: %v", err)
	}
	if len(sentItems) != 1 || sentItems[0].TargetMessageID != "om_lisi_msg" || sentItems[0].ProposedReply != it1.ProposedReply {
		t.Fatalf("expected user-identity send of it1, got %+v", sentItems)
	}
	if cmdBot.textCount() != 0 {
		t.Fatalf("commandBot.SendText MUST NEVER be called for colleague DM triage replies, got %d", cmdBot.textCount())
	}
	got1, _ := st.GetTriageItem(it1.ID)
	if !got1.Approved || !got1.Executed || got1.SendState != "sent" {
		t.Fatalf("unexpected persisted state for it1: %+v", got1)
	}
	mid, patched := cmdBot.lastPatchJSON()
	if mid != "om_triage_card_e2e" || !strings.Contains(patched, "已授权并以本人身份代发") || !strings.Contains(patched, "1 项待拍板") {
		t.Fatalf("expected in-place PatchCard showing item1 sent and 1 remaining, got mid=%q card=%s", mid, patched)
	}
	if strings.Contains(patched, `"triage_approve"`) {
		t.Fatalf("after it1 sent and it2 is heuristic fallback, no triage_approve button should remain: %s", patched)
	}

	// 2. Dismiss second item -> patches card to all handled (green) with zero buttons.
	err = eng.HandleCardAction(context.Background(), CardAction{
		EventID:      "ev_dismiss_2",
		SenderOpenID: "ou_owner",
		MessageID:    "om_triage_card_e2e",
		ChatID:       "oc_cmd_p2p",
		Kind:         "triage_dismiss",
		TriageID:     it2.ID,
	})
	if err != nil {
		t.Fatalf("triage_dismiss failed: %v", err)
	}
	got2, _ := st.GetTriageItem(it2.ID)
	if !got2.Dismissed || got2.Category != "resolved" || got2.Executed {
		t.Fatalf("unexpected persisted state for it2: %+v", got2)
	}
	_, patched2 := cmdBot.lastPatchJSON()
	if !strings.Contains(patched2, "全部 2 项已处理") || !strings.Contains(patched2, `"template":"green"`) || strings.Contains(patched2, `"triage_dismiss"`) {
		t.Fatalf("expected final patched card green with zero buttons: %s", patched2)
	}

	// 3. Adversarial out-of-order dismiss on already-executed it1 MUST NOT downgrade Executed status.
	err = eng.HandleCardAction(context.Background(), CardAction{
		EventID:      "ev_dismiss_after_approve",
		SenderOpenID: "ou_owner",
		MessageID:    "om_triage_card_e2e",
		ChatID:       "oc_cmd_p2p",
		Kind:         "triage_dismiss",
		TriageID:     it1.ID,
	})
	if err != nil {
		t.Fatalf("post-approve dismiss should no-op cleanly: %v", err)
	}
	got1After, _ := st.GetTriageItem(it1.ID)
	if !got1After.Executed || got1After.Dismissed {
		t.Fatalf("dismiss MUST NOT overwrite already-executed triage item: %+v", got1After)
	}
}

func TestTriageCardActions_AdversarialGuards(t *testing.T) {
	t.Run("blocks_legacy_template_and_heuristic_fallback", func(t *testing.T) {
		eng, st, cmdBot := newTriageTestEngine(t)
		var sendCount atomic.Int32
		eng.SetShortcuts(ShortcutDeps{
			SendTriageReply: func(context.Context, store.TriageItem) error {
				sendCount.Add(1)
				return nil
			},
		})
		legacy := store.TriageItem{
			ID:            "trg_legacy",
			Category:      "decision",
			Source:        "dm",
			Title:         "[私聊] Bob",
			ProposedReply: "已确认【[私聊] Bob】，请按约定方案继续推进。",
			TargetChatID:  "oc_lisi",
			VerifierMode:  "",
		}
		fallback := store.TriageItem{
			ID:            "trg_fb",
			Category:      "decision",
			Source:        "dm",
			Title:         "[私聊] 方孝梦",
			ProposedReply: "就算强塞了文字也不允许",
			TargetChatID:  "oc_fang",
			VerifierMode:  "heuristic_fallback",
		}
		_ = st.UpsertTriageItem(legacy)
		_ = st.UpsertTriageItem(fallback)

		if err := eng.HandleCardAction(context.Background(), CardAction{
			EventID: "ev_leg", SenderOpenID: "ou_owner", MessageID: "om_c1", Kind: "triage_approve", TriageID: legacy.ID,
		}); err == nil {
			t.Fatal("legacy template reply MUST be rejected")
		}
		if err := eng.HandleCardAction(context.Background(), CardAction{
			EventID: "ev_fb", SenderOpenID: "ou_owner", MessageID: "om_c2", Kind: "triage_approve", TriageID: fallback.ID,
		}); err == nil {
			t.Fatal("heuristic_fallback item MUST be rejected")
		}
		if sendCount.Load() != 0 || cmdBot.textCount() != 0 {
			t.Fatalf("blocked items must never send, userSends=%d botTexts=%d", sendCount.Load(), cmdBot.textCount())
		}
	})

	t.Run("never_falls_back_to_commandBot_when_user_sender_missing", func(t *testing.T) {
		eng, st, cmdBot := newTriageTestEngine(t)
		it := store.TriageItem{
			ID:            "trg_nosender",
			Category:      "decision",
			Source:        "dm",
			Title:         "[私聊] Bob",
			ProposedReply: "好的，明天发你",
			TargetChatID:  "oc_lisi",
			VerifierMode:  "persona_verified",
		}
		_ = st.UpsertTriageItem(it)

		err := eng.HandleCardAction(context.Background(), CardAction{
			EventID: "ev_ns", SenderOpenID: "ou_owner", MessageID: "om_ns", Kind: "triage_approve", TriageID: it.ID,
		})
		if err == nil {
			t.Fatal("expected refusal when SendTriageReply is nil")
		}
		if cmdBot.textCount() != 0 {
			t.Fatalf("MUST NOT fall back to commandBot.SendText, got %d", cmdBot.textCount())
		}
		got, _ := st.GetTriageItem(it.ID)
		if got.Executed || got.SendState != "failed" {
			t.Fatalf("expected Executed=false SendState=failed, got %+v", got)
		}
	})

	t.Run("concurrent_double_click_deduplicated_to_single_send", func(t *testing.T) {
		eng, st, _ := newTriageTestEngine(t)
		it := store.TriageItem{
			ID:              "trg_race",
			Category:        "decision",
			Source:          "dm",
			Title:           "[私聊] Bob",
			ProposedReply:   "已确认，按这个日期处理",
			TargetChatID:    "oc_lisi",
			TargetMessageID: "om_orig",
			VerifierMode:    "persona_verified",
		}
		_ = st.UpsertTriageItem(it)

		started := make(chan struct{}, 2)
		release := make(chan struct{})
		var calls atomic.Int32
		eng.SetShortcuts(ShortcutDeps{
			SendTriageReply: func(context.Context, store.TriageItem) error {
				calls.Add(1)
				started <- struct{}{}
				<-release
				return nil
			},
		})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = eng.HandleCardAction(context.Background(), CardAction{
				EventID: "ev_click_a", SenderOpenID: "ou_owner", MessageID: "om_race", Kind: "triage_approve", TriageID: it.ID,
			})
		}()
		<-started
		go func() {
			defer wg.Done()
			_ = eng.HandleCardAction(context.Background(), CardAction{
				EventID: "ev_click_b", SenderOpenID: "ou_owner", MessageID: "om_race", Kind: "triage_approve", TriageID: it.ID,
			})
		}()
		time.Sleep(40 * time.Millisecond)
		close(release)
		wg.Wait()

		if calls.Load() != 1 {
			t.Fatalf("concurrent clicks MUST invoke SendTriageReply at most once, got %d", calls.Load())
		}
	})

	t.Run("unknown_network_failure_blocks_duplicate_retry_while_precondition_allows_retry", func(t *testing.T) {
		eng, st, cmdBot := newTriageTestEngine(t)
		itUnknown := store.TriageItem{
			ID:              "trg_unk",
			Category:        "decision",
			Source:          "dm",
			Title:           "[私聊] Bob",
			ProposedReply:   "收到，我马上看",
			TargetChatID:    "oc_lisi",
			TargetMessageID: "om_u1",
			VerifierMode:    "persona_verified",
		}
		itPre := store.TriageItem{
			ID:              "trg_pre",
			Category:        "decision",
			Source:          "dm",
			Title:           "[私聊] 卢东阳",
			ProposedReply:   "明白，谢谢核对",
			TargetChatID:    "oc_lu",
			TargetMessageID: "om_p1",
			VerifierMode:    "persona_verified",
		}
		_ = st.UpsertTriageItem(itUnknown)
		_ = st.UpsertTriageItem(itPre)

		var unkCalls, preCalls atomic.Int32
		preFixed := false
		eng.SetShortcuts(ShortcutDeps{
			SendTriageReply: func(_ context.Context, item store.TriageItem) error {
				if item.ID == itUnknown.ID {
					unkCalls.Add(1)
					return errors.New("发送结果未知，请核对原聊天，系统不会重发")
				}
				preCalls.Add(1)
				if !preFixed {
					return fmt.Errorf("%w: 未找到用户态 profile", ErrTriageSendPrecondition)
				}
				return nil
			},
		})

		// Unknown error -> marked unknown, approve button removed, retry blocked!
		if err := eng.HandleCardAction(context.Background(), CardAction{
			EventID: "ev_u1", SenderOpenID: "ou_owner", MessageID: "om_card_u", Kind: "triage_approve", TriageID: itUnknown.ID,
		}); err == nil {
			t.Fatal("expected unknown error")
		}
		_, patchedU := cmdBot.lastPatchJSON()
		if !strings.Contains(patchedU, "代发结果未知") || strings.Contains(patchedU, `"triage_approve"`) {
			t.Fatalf("unknown state card must warn and remove approve button: %s", patchedU)
		}
		if err := eng.HandleCardAction(context.Background(), CardAction{
			EventID: "ev_u2", SenderOpenID: "ou_owner", MessageID: "om_card_u", Kind: "triage_approve", TriageID: itUnknown.ID,
		}); err == nil {
			t.Fatal("retry after unknown send MUST be rejected")
		}
		if unkCalls.Load() != 1 {
			t.Fatalf("unknown send MUST NOT be retried blindly, calls=%d", unkCalls.Load())
		}

		// Precondition error -> safe to retry once config is fixed!
		if err := eng.HandleCardAction(context.Background(), CardAction{
			EventID: "ev_p1", SenderOpenID: "ou_owner", MessageID: "om_card_p", Kind: "triage_approve", TriageID: itPre.ID,
		}); err == nil {
			t.Fatal("expected precondition error")
		}
		preFixed = true
		if err := eng.HandleCardAction(context.Background(), CardAction{
			EventID: "ev_p2", SenderOpenID: "ou_owner", MessageID: "om_card_p", Kind: "triage_approve", TriageID: itPre.ID,
		}); err != nil {
			t.Fatalf("retry after fixing precondition should succeed: %v", err)
		}
		gotPre, _ := st.GetTriageItem(itPre.ID)
		if !gotPre.Executed || gotPre.SendState != "sent" || preCalls.Load() != 2 {
			t.Fatalf("expected precondition retry to complete cleanly, got=%+v calls=%d", gotPre, preCalls.Load())
		}
	})

	t.Run("standby_and_closed_writegate_block_send", func(t *testing.T) {
		eng, st, _ := newTriageTestEngine(t)
		var calls atomic.Int32
		eng.SetShortcuts(ShortcutDeps{
			SendTriageReply: func(context.Context, store.TriageItem) error {
				calls.Add(1)
				return nil
			},
		})
		it := store.TriageItem{
			ID:            "trg_fence",
			Category:      "decision",
			Source:        "dm",
			Title:         "[私聊] Bob",
			ProposedReply: "好的收到",
			TargetChatID:  "oc_lisi",
			VerifierMode:  "persona_verified",
		}
		_ = st.UpsertTriageItem(it)

		eng.SetLeaderEpoch(store.StandbyEpoch)
		if err := eng.HandleCardAction(context.Background(), CardAction{
			EventID: "ev_sb", SenderOpenID: "ou_owner", Kind: "triage_approve", TriageID: it.ID,
		}); !errors.Is(err, store.ErrStaleLeaderEpoch) {
			t.Fatalf("expected ErrStaleLeaderEpoch on standby, got %v", err)
		}
		if err := eng.HandleCardAction(context.Background(), CardAction{
			EventID: "ev_sb_dismiss", SenderOpenID: "ou_owner", Kind: "triage_dismiss", TriageID: it.ID,
		}); !errors.Is(err, store.ErrStaleLeaderEpoch) {
			t.Fatalf("expected ErrStaleLeaderEpoch on standby dismiss, got %v", err)
		}
		if gotSB, _ := st.GetTriageItem(it.ID); gotSB.Dismissed || gotSB.Category == "resolved" {
			t.Fatalf("standby dismiss must not mutate store state: %+v", gotSB)
		}

		eng.SetLeaderEpoch(1)
		if _, err := st.SetWriteGate(false, "emergency freeze"); err != nil {
			t.Fatal(err)
		}
		if err := eng.HandleCardAction(context.Background(), CardAction{
			EventID: "ev_wg", SenderOpenID: "ou_owner", Kind: "triage_approve", TriageID: it.ID,
		}); !errors.Is(err, store.ErrWriteGateClosed) {
			t.Fatalf("expected ErrWriteGateClosed when gate closed, got %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("fenced engine must never send, calls=%d", calls.Load())
		}
	})
}
