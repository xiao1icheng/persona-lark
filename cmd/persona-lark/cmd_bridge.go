// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/accountpool"
	"github.com/xiao1icheng/persona-lark/internal/archive"
	"github.com/xiao1icheng/persona-lark/internal/bridge"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/digest"
	"github.com/xiao1icheng/persona-lark/internal/grouphook"
	"github.com/xiao1icheng/persona-lark/internal/inbox"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/scheduler"
	"github.com/xiao1icheng/persona-lark/internal/service"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"github.com/xiao1icheng/persona-lark/internal/studio"
	"github.com/xiao1icheng/persona-lark/internal/triage"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

func runBridge(args []string) {
	fs := flag.NewFlagSet("bridge", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	_ = fs.Parse(args)

	cfg, vault, st := loadCore(*home)
	_, _, _ = prompts.EnsurePersonaSteerSkill(cfg.PersonaHome)
	_, _, _ = prompts.EnsurePersonaMainBrainGuard(cfg.PersonaHome)
	execCfg := cfg.EffectiveExecution()
	var pc *persona.Client
	if execCfg.Mode != "standalone" {
		c, err := persona.NewFromConfig(cfg)
		if err != nil {
			if execCfg.Mode == "persona" {
				fatalf("连接 Persona 配置失败：%v", err)
			}
			fmt.Fprintf(os.Stderr, "[bridge] 未检测到 Persona Hub（%v），自动切换独立轻量引擎模式启动\n", redact.Text(err.Error()))
		} else {
			pc = c
		}
	}
	cleanupPID, err := service.WritePID(cfg.StudioHome)
	if err != nil {
		fatalf("写入 bridge.pid 失败：%v", err)
	}
	defer cleanupPID()

	var cmdBot bridge.Messenger
	if cfg.CommandBot.Enabled {
		cmdBot = lark.NewCLIClient(cfg.LarkBin, cfg.CommandBot.Profile)
	}
	var digBot bridge.Messenger
	if cfg.DigestBot.Enabled {
		digBot = lark.NewCLIClient(cfg.LarkBin, cfg.DigestBot.Profile)
	}
	var personaAPI bridge.PersonaAPI
	if pc != nil {
		personaAPI = pc
	}
	eng := bridge.NewEngine(cfg, st, personaAPI, cmdBot, digBot)
	eng.SetStandaloneRunner(standalone.NewWithPools(cfg.StudioHome, cfg.EffectiveAccountPools(), vault))
	eng.SetLaneClassifier(bridge.NewRemoteAnthropicLaneClassifier(cfg.PersonaHome, cfg.EffectiveQueue().EffectiveLanes().ClassifierModel))
	// Wrap both bots with WriteGate + LeaderEpoch fencing for scheduler, triage, and quota alerts.
	guardedCmdBot := bridge.NewGuardedMessenger(cmdBot, st, eng.LeaderEpoch)
	digBot = bridge.NewGuardedMessenger(digBot, st, eng.LeaderEpoch)

	streamCtx, cancelStreams := context.WithCancel(context.Background())
	defer cancelStreams()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	// Built-in background scheduler: daily morning triage (interactive Card 2.0 via CommandBot),
	// evening/weekly digests (read-only DigestBot), PG backup, 6-CLI busy-aware updates.
	morningJob := func(ctx context.Context) error {
		items := collectUnreadItems(ctx, cfg)
		if len(items) == 0 {
			return nil
		}
		var verifier triage.BatchVerifier
		if pc != nil {
			verifier = triage.NewPersonaBatchVerifier(pc, cfg, time.Second)
		}
		_, err := triage.NewRunner(cfg, st, guardedCmdBot, verifier).Run(ctx, items, true)
		return err
	}

	// Wire Lark shortcut commands (/todo, /triage, /inbox) cleanly into Bridge engine.
	todoProfile := strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE"))
	if todoProfile == "" {
		todoProfile = cfg.CommandBot.Profile
	}
	todoCLI := lark.NewCLIClient(cfg.LarkBin, todoProfile)
	var (
		leaderMu     sync.Mutex
		leaderCancel context.CancelFunc
		coalescer    *bridge.InboundCoalescer
		bridgeInbox  *inbox.Monitor
		groupHooks   *grouphook.Manager
	)
	getBridgeInbox := func() *inbox.Monitor {
		leaderMu.Lock()
		defer leaderMu.Unlock()
		return bridgeInbox
	}
	studioIPC := studio.NewLocalRuntimeClient(cfg.StudioHome)
	eng.SetShortcuts(bridge.ShortcutDeps{
		ListTodos: func(ctx context.Context) ([]cards.TodoCardItem, string) {
			if bi := getBridgeInbox(); bi != nil {
				items, note := bi.ListOpenTodos(ctx)
				out := make([]cards.TodoCardItem, 0, len(items))
				for _, it := range items {
					out = append(out, cards.TodoCardItem{ID: it.ID, Summary: it.Summary, Source: it.Source, Due: it.Due})
				}
				return out, note
			}
			if items, note, ok := studioIPC.ListTodos(ctx); ok {
				return items, note
			}
			larkItems, err := todoCLI.ListMyTasks(ctx, 20)
			if err != nil {
				if lark.IsMissingScopeError(err) {
					return nil, "提示：飞书任务尚未授权 `task:task:read`。"
				}
				return nil, "读取飞书任务失败，请检查 lark-cli 登录态。"
			}
			out := make([]cards.TodoCardItem, 0, len(larkItems))
			for _, it := range larkItems {
				out = append(out, cards.TodoCardItem{ID: it.ID, Summary: it.Summary, Source: "lark", Due: it.Due})
			}
			return out, ""
		},
		CompleteTodo: func(ctx context.Context, id, source string) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.CompleteTodo(ctx, id, source)
			}
			if handled, err := studioIPC.CompleteTodo(ctx, id, source); handled {
				return err
			}
			return todoCLI.CompleteTask(ctx, id)
		},
		InboxStatus: func(ctx context.Context) (bridge.InboxSnapshotView, bool) {
			if bi := getBridgeInbox(); bi != nil {
				s := bi.StatusSummary()
				return bridge.InboxSnapshotView{
					Paused:            s.Paused,
					Pending:           s.Pending,
					Snoozed:           s.Snoozed,
					DebounceSec:       s.Learning.DebounceSec,
					Coalesced:         s.Learning.CoalescedSaved,
					Samples:           s.Learning.ExamplesCount,
					AdoptionPct:       s.Learning.AdoptionRatePct,
					GroupAtMe:         s.GroupAtMe,
					GroupSkipAtAll:    s.GroupSkipAtAll,
					GroupFocusMode:    s.GroupFocusMode,
					GroupAckMode:      s.GroupAckMode,
					FocusChatsCount:   s.FocusChatsCount,
					AutoReply:         s.AutoReply,
					AutoReplyNotice:   s.AutoReplyNotice,
					AlwaysReviewCount: s.AlwaysReviewCount,
					VipWatchEnabled:   s.VipWatchEnabled,
					VipWatchCount:     s.VipWatchCount,
					VipUrgentAfterMin: s.VipUrgentAfterMin,
					VipFoldedCount:    s.VipFoldedCount,
				}, true
			}
			if v, ok := studioIPC.InboxStatus(ctx); ok {
				return bridge.InboxSnapshotView{
					Paused:            v.Paused,
					Pending:           v.Pending,
					Snoozed:           v.Snoozed,
					DebounceSec:       v.DebounceSec,
					Coalesced:         v.Coalesced,
					Samples:           v.Samples,
					AdoptionPct:       v.AdoptionPct,
					GroupAtMe:         v.GroupAtMe,
					GroupSkipAtAll:    v.GroupSkipAtAll,
					GroupFocusMode:    v.GroupFocusMode,
					GroupAckMode:      v.GroupAckMode,
					FocusChatsCount:   v.FocusChatsCount,
					AutoReply:         v.AutoReply,
					AutoReplyNotice:   v.AutoReplyNotice,
					AlwaysReviewCount: v.AlwaysReviewCount,
					VipWatchEnabled:   v.VipWatchEnabled,
					VipWatchCount:     v.VipWatchCount,
					VipUrgentAfterMin: v.VipUrgentAfterMin,
					VipFoldedCount:    v.VipFoldedCount,
				}, true
			}
			return bridge.InboxSnapshotView{}, false
		},
		SetInboxPause: func(ctx context.Context, paused bool) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.SetPaused(paused)
			}
			return studioIPC.SetInboxPause(ctx, paused)
		},
		SetInboxGroup: func(ctx context.Context, enabled bool) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.SetGroupAtMe(enabled)
			}
			return studioIPC.SetInboxGroup(ctx, enabled)
		},
		SetInboxAuto: func(ctx context.Context, enabled bool) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.SetAutoReply(enabled)
			}
			return studioIPC.SetInboxAuto(ctx, enabled)
		},
		SetInboxGroupAck: func(ctx context.Context, mode string) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.SetGroupAckMode(mode)
			}
			return studioIPC.SetInboxGroupAckMode(ctx, mode)
		},
		SetInboxVip: func(ctx context.Context, enabled bool) error {
			if bi := getBridgeInbox(); bi != nil {
				return bi.SetVipWatchEnabled(enabled)
			}
			return studioIPC.SetInboxVip(ctx, enabled)
		},
		TriggerTriage: func(ctx context.Context) error {
			items := collectUnreadItems(ctx, cfg)
			if len(items) == 0 {
				if guardedCmdBot != nil && strings.TrimSpace(cfg.OwnerChatID) != "" {
					_, _ = guardedCmdBot.SendText(ctx, cfg.OwnerChatID, "近 16 小时内暂无未回复的私聊或群聊 @我 消息，无需处理。")
				}
				return nil
			}
			var verifier triage.BatchVerifier
			if pc != nil {
				verifier = triage.NewPersonaBatchVerifier(pc, cfg, time.Second)
			}
			_, err := triage.NewRunner(cfg, st, guardedCmdBot, verifier).Run(ctx, items, true)
			return err
		},
		SendTriageReply: func(ctx context.Context, item store.TriageItem) error {
			profile := resolvePersonalLarkProfile(cfg)
			if profile == "" {
				return fmt.Errorf("%w: 未找到已登录用户态的 lark-cli profile", bridge.ErrTriageSendPrecondition)
			}
			userCLI := lark.NewCLIClient(cfg.LarkBin, profile)
			idemKey := "triage-" + strings.TrimSpace(item.ID)
			if len(idemKey) > 50 {
				idemKey = idemKey[:50]
			}
			if mid := strings.TrimSpace(item.TargetMessageID); mid != "" {
				return userCLI.ReplyAsUser(ctx, mid, item.ProposedReply, idemKey)
			}
			if cid := strings.TrimSpace(item.TargetChatID); cid != "" {
				return userCLI.SendTextAsUser(ctx, cid, item.ProposedReply, idemKey)
			}
			return fmt.Errorf("%w: 缺少目标会话或原消息 ID", bridge.ErrTriageSendPrecondition)
		},
		OnTaskStart: func(ctx context.Context, title, prompt, role string, readOnly bool) string {
			if readOnly {
				return ""
			}
			liveCfg := cfg
			if latest, err := config.Load(cfg.StudioHome); err == nil && latest != nil {
				liveCfg = latest
			}
			yx := liveCfg.EffectiveDigest().Yunxiao
			if !yx.Enabled || !yx.EffectiveAutoMarkReqInProgress() || strings.TrimSpace(yx.OrgID) == "" {
				return ""
			}
			tok, err := vault.Get(yx.TokenKey)
			if err != nil || strings.TrimSpace(tok) == "" {
				return ""
			}
			serials := digest.ExtractWorkitemSerials(title, prompt)
			if len(serials) == 0 {
				return ""
			}
			ycfg := digest.YunxiaoConfig{
				APIBase:    yx.APIBase,
				OrgID:      yx.OrgID,
				AssigneeID: yx.AssigneeID,
				Token:      tok,
				Timeout:    8 * time.Second,
			}
			var updated []string
			for _, sn := range serials {
				kvKey := "yx_req_inprog:" + sn
				if st.GetKV(kvKey) != "" {
					continue
				}
				tr, err := digest.MarkReqInProgress(ctx, ycfg, sn)
				if err != nil {
					continue
				}
				if tr.Updated {
					_ = st.SetKV(kvKey, tr.ToStatus)
					updated = append(updated, fmt.Sprintf("%s（%s→%s）", tr.Serial, tr.FromStatus, tr.ToStatus))
				} else if tr.Reason == "already_started_or_later" || tr.Reason == "not_req" {
					_ = st.SetKV(kvKey, tr.Reason)
				}
			}
			if len(updated) == 0 {
				return ""
			}
			return "已自动更新云效需求单进入中间态：" + strings.Join(updated, "、")
		},
	})

	digestDeps := scheduler.DigestDeps{
		Vault:   vault,
		Persona: pc,
		InboxSummary: func(ctx context.Context) *digest.InboxDigestSummary {
			if bi := getBridgeInbox(); bi != nil {
				s := bi.StatusSummary()
				todos, _ := bi.ListOpenTodos(ctx)
				var titles []string
				for i, td := range todos {
					if i >= 5 {
						break
					}
					titles = append(titles, td.Summary)
				}
				return &digest.InboxDigestSummary{
					Enabled: true, Paused: s.Paused, PendingDrafts: s.Pending,
					SnoozedDrafts: s.Snoozed, OpenTodos: len(todos), TopTodoTitles: titles,
				}
			}
			if v, ok := studioIPC.InboxStatus(ctx); ok {
				todos, _, _ := studioIPC.ListTodos(ctx)
				var titles []string
				for i, td := range todos {
					if i >= 5 {
						break
					}
					titles = append(titles, td.Summary)
				}
				return &digest.InboxDigestSummary{
					Enabled: true, Paused: v.Paused, PendingDrafts: v.Pending,
					SnoozedDrafts: v.Snoozed, OpenTodos: len(todos), TopTodoTitles: titles,
				}
			}
			return nil
		},
		SystemHealth: func(ctx context.Context) *digest.SystemDigestHealth {
			var usage persona.UsageSummary
			if pc != nil {
				usage = pc.GetUsage(ctx, cfg.PersonaHome)
			}
			fo := models.LoadFailoverState(st)
			rem, prov := models.PrimaryRemainingQuota(cfg, fo, usage)
			multiSnap := accountpool.Open(cfg.StudioHome, cfg.EffectiveAccountPools()).SnapshotAll(time.Now().UTC())
			codexSnap := multiSnap.Providers["codex"]
			dwell := ""
			if fo.DwellUntil != nil {
				dwell = fo.DwellUntil.Format(time.RFC3339)
			}
			return &digest.SystemDigestHealth{
				RoutingMode:        cfg.Models.Mode,
				RemainingQuotaPct:  rem,
				QuotaWindowLabel:   prov,
				FailoverActive:     fo.Active,
				FailoverDwellUntil: dwell,
				CodexPoolHealthy:   codexSnap.Healthy,
				CodexPoolTotal:     codexSnap.Total,
				AccountPoolSummary: accountpool.FormatSummary(multiSnap),
			}
		},
	}

	sched := scheduler.New(cfg, st, scheduler.DefaultHandlersWithDeps(cfg, st, digBot, morningJob, digestDeps))

	// Strict Leader/Standby lifecycle isolation:
	// Standby instances NEVER run ReconcileOnStartup, inbound streams, queue dispatch, scheduler, archive, or quota mutations.
	startLeaderRuntime := func(epoch int64) {
		leaderMu.Lock()
		if leaderCancel != nil {
			eng.SetLeaderEpoch(epoch)
			leaderMu.Unlock()
			return
		}
		lCtx, lCancel := context.WithCancel(streamCtx)
		leaderCancel = lCancel
		eng.SetLeaderEpoch(epoch)

		var localCoalescer *bridge.InboundCoalescer
		if cfg.CommandBot.Enabled {
			resolvedLark := config.ResolveBinary(cfg.LarkBin)
			debounceWin := cfg.EffectiveInboundDebounce()
			localCoalescer = bridge.NewInboundCoalescer(eng, debounceWin, func(tid string, batch []bridge.InboundMessage, err error) {
				if err != nil {
					mid := ""
					if len(batch) > 0 {
						mid = batch[0].MessageID
					}
					fmt.Fprintf(os.Stderr, "[bridge] inbound batch (%d msg, first=%s) rejected: %v\n", len(batch), mid, err)
					return
				}
				if tid != "" && len(batch) > 0 {
					first := batch[0]
					if len(batch) > 1 {
						fmt.Fprintf(os.Stderr, "[bridge] dispatched coalesced task %s for %d messages (first=%s last=%s type=%s)\n", tid, len(batch), first.MessageID, batch[len(batch)-1].MessageID, first.MsgType)
					} else {
						fmt.Fprintf(os.Stderr, "[bridge] dispatched task %s for message %s (type=%s reply_to=%s)\n", tid, first.MessageID, first.MsgType, first.ReplyToMessageID)
					}
				}
			})
			coalescer = localCoalescer
			eng.SetPendingInboundChecker(localCoalescer.IsPending)
			msgStream := &lark.EventStream{Bin: resolvedLark, Profile: cfg.CommandBot.Profile, EventKey: "im.message.receive_v1"}
			go func() {
				_ = msgStream.Run(lCtx, func(ev map[string]any) {
					im, ok := parseInboundMessage(ev)
					if !ok {
						fmt.Fprintf(os.Stderr, "[bridge] skipped unrecognized inbound event keys=%d\n", len(ev))
						return
					}
					if tid, buffered, err := localCoalescer.Submit(lCtx, im); err != nil {
						fmt.Fprintf(os.Stderr, "[bridge] inbound message %s rejected: %v\n", im.MessageID, err)
					} else if !buffered && tid != "" {
						fmt.Fprintf(os.Stderr, "[bridge] dispatched task %s for message %s (type=%s reply_to=%s)\n", tid, im.MessageID, im.MsgType, im.ReplyToMessageID)
					}
				})
			}()
			cardStream := &lark.EventStream{Bin: resolvedLark, Profile: cfg.CommandBot.Profile, EventKey: "card.action.trigger"}
			go func() {
				_ = cardStream.Run(lCtx, func(ev map[string]any) {
					if act, ok := parseCardAction(ev); ok {
						if act.Kind == "answer_form" || act.Kind == "focus_client" || act.Kind == "triage_approve" || act.Kind == "triage_dismiss" {
							fmt.Fprintf(os.Stderr, "[bridge] received card action kind=%s has_qid=%v triage_id=%s form_fields=%d msg=%s\n", act.Kind, act.QuestionID != "", act.TriageID, len(act.FormValues), act.MessageID)
						}
						eng.DispatchCardActionAsync(lCtx, act, func(err error) {
							fmt.Fprintf(os.Stderr, "[bridge] card action %s rejected: %v\n", act.Kind, err)
						})
					} else {
						tag, _ := ev["action_tag"].(string)
						name, _ := ev["action_name"].(string)
						mid, _ := ev["message_id"].(string)
						rawVal, _ := ev["action_value"].(string)
						hasForm := ev["form_value"] != nil && strings.TrimSpace(fmt.Sprint(ev["form_value"])) != ""
						fmt.Fprintf(os.Stderr, "[bridge] ignored card callback tag=%s name=%s has_val=%v has_form=%v msg=%s\n", tag, name, strings.TrimSpace(rawVal) != "", hasForm, mid)
					}
				})
			}()
			go eng.StartCatchupLoop(lCtx)
		}
		if p := strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE")); p != "" {
			if mon, mErr := inbox.Open(lCtx, cfg.StudioHome, p); mErr == nil {
				bridgeInbox = mon
				go mon.Run(lCtx)
			}
		}
		if hooks := cfg.EffectiveGroupCommandHooks(); len(hooks) > 0 {
			resolvedLark := config.ResolveBinary(cfg.LarkBin)
			botClients := make(map[string]grouphook.Messenger)
			var botClientsMu sync.Mutex
			messengerFor := func(profile string) grouphook.Messenger {
				p := strings.TrimSpace(profile)
				if p == "" {
					return nil
				}
				botClientsMu.Lock()
				defer botClientsMu.Unlock()
				if cli, ok := botClients[p]; ok {
					return cli
				}
				cli := lark.NewCLIClient(resolvedLark, p)
				botClients[p] = cli
				return cli
			}
			notifyOwner := func(nCtx context.Context, hookID, title, level, body, idemKey string) {
				targetBot := guardedCmdBot
				botRole := "command"
				if targetBot == nil {
					targetBot = digBot
					botRole = "digest"
				}
				if targetBot == nil {
					return
				}
				ownerChat := ""
				if botRole == "command" {
					ownerChat = strings.TrimSpace(st.GetKV("bridge:command_p2p_chat_id"))
				}
				if ownerChat == "" {
					ownerChat = strings.TrimSpace(cfg.OwnerChatID)
				}
				if ownerChat == "" {
					return
				}
				card := cards.HookNoticeCard(title, fmt.Sprintf("群指令路由 · %s", hookID), level, body)
				_, _ = bridge.ReliableSendFenced(nCtx, st, targetBot, botRole, idemKey, "send_card", ownerChat, false, card, "", eng.LeaderEpoch())
			}
			ghMgr := grouphook.NewManager(hooks, grouphook.Deps{
				Store:        st,
				MessengerFor: messengerFor,
				NotifyOwner:  notifyOwner,
			})
			groupHooks = ghMgr
			for _, prof := range ghMgr.Profiles() {
				p := prof
				ghStream := &lark.EventStream{Bin: resolvedLark, Profile: p, EventKey: "im.message.receive_v1"}
				fmt.Fprintf(os.Stderr, "[bridge] started isolated group command hook stream profile=%s hooks=%d\n", p, len(hooks))
				go func() {
					_ = ghStream.Run(lCtx, func(ev map[string]any) {
						ghMgr.HandleEvent(lCtx, p, ev)
					})
				}()
			}
		}
		leaderMu.Unlock()

		// Only the active Leader reconciles stale tasks/outbox from a prior crashed Leader.
		if n := eng.ReconcileOnStartup(lCtx); n > 0 {
			fmt.Fprintf(os.Stderr, "[bridge] reconciled %d stale task(s) left from prior run\n", n)
		}
		go eng.StartOutboxWorker(lCtx, 5*time.Second)
		go eng.StartQueueDispatcher(lCtx, 1*time.Second)
		go eng.StartOutboundAutoApproveLoop(lCtx, 1500*time.Millisecond)
		go eng.StartProgressMonitor(lCtx, 10*time.Second)
		go sched.Run(lCtx)

		// Background QuotaGuard + Persona launcher reconciler loop (leader-only).
		go func() {
			notifyQuota := func(title, body string) {
				if digBot == nil || strings.TrimSpace(cfg.OwnerChatID) == "" {
					return
				}
				card := cards.IncidentAlertCard(title, "多模型配额自动守护", body)
				idem := fmt.Sprintf("quota-guard:%s:%d", title, time.Now().UTC().Unix()/300)
				_, _ = bridge.ReliableSendFenced(lCtx, st, digBot, "digest", idem, "send_card", cfg.OwnerChatID, false, card, "", eng.LeaderEpoch())
			}
			userHome, _ := os.UserHomeDir()
			quotaCoord := models.NewQuotaCoordinator()
			runCycle := func() {
				if eng.LeaderEpoch() == store.StandbyEpoch {
					return
				}
				now := time.Now().UTC()
				liveCfg := cfg.Clone()
				if latestCfg, loadErr := config.Load(cfg.StudioHome); loadErr == nil && latestCfg != nil {
					liveCfg = latestCfg
				}
				quotaCoord.RunCycle(lCtx, liveCfg, st, pc, userHome, notifyQuota, now)
			}

			select {
			case <-lCtx.Done():
				return
			case <-time.After(3 * time.Second):
				runCycle()
			}

			ticker := time.NewTicker(2 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-lCtx.Done():
					return
				case <-ticker.C:
					runCycle()
				}
			}
		}()

		// Background incremental group chat archive loop (leader-only).
		if acfg := cfg.EffectiveArchive(); acfg.Enabled && cfg.CommandBot.Enabled && len(cfg.Triage.WatchChatIDs) > 0 {
			go func() {
				arch := archive.Open(cfg.StudioHome)
				cli := lark.NewCLIClient(cfg.LarkBin, cfg.CommandBot.Profile)
				interval := time.Duration(acfg.IntervalMin) * time.Minute
				if interval < time.Minute {
					interval = 10 * time.Minute
				}
				syncOnce := func() {
					rep := arch.SyncAll(lCtx, cli, cfg.Triage.WatchChatIDs, 24*time.Hour)
					if rep.TotalAdded > 0 || rep.TotalRevised > 0 {
						_ = st.AddAudit("archive_sync", fmt.Sprintf("增量归档 %d 个群：新增 %d 条，修订 %d 条", rep.ChatsSynced, rep.TotalAdded, rep.TotalRevised))
					}
				}
				syncOnce()
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				for {
					select {
					case <-lCtx.Done():
						return
					case <-ticker.C:
						syncOnce()
					}
				}
			}()
		}
	}

	stopLeaderRuntime := func() {
		leaderMu.Lock()
		eng.SetLeaderEpoch(store.StandbyEpoch)
		c := leaderCancel
		leaderCancel = nil
		coalescer = nil
		bridgeInbox = nil
		gh := groupHooks
		groupHooks = nil
		leaderMu.Unlock()
		if c != nil {
			c()
		}
		if gh != nil {
			gh.Wait(15 * time.Second)
		}
	}

	// Single-writer leader lease with epoch fencing (fail-closed standby until lease is won).
	eng.SetLeaderEpoch(store.StandbyEpoch)
	hostName, _ := os.Hostname()
	if strings.TrimSpace(hostName) == "" {
		hostName = "local"
	}
	leaderOwnerID := fmt.Sprintf("%s:%d:%d", hostName, os.Getpid(), time.Now().UTC().UnixNano())
	eng.LeaderOwner = leaderOwnerID
	if lease, won, lErr := st.AcquireOrRenewLease(leaderOwnerID, os.Getpid(), 45*time.Second, time.Now().UTC()); lErr == nil {
		if won {
			fmt.Fprintf(os.Stderr, "[bridge] acquired leader lease epoch=%d owner=%s\n", lease.Epoch, leaderOwnerID)
			startLeaderRuntime(lease.Epoch)
		} else {
			fmt.Fprintf(os.Stderr, "[bridge] standby mode: active leader is %s (epoch=%d), all workers paused until lease expires\n", lease.OwnerID, lease.Epoch)
		}
	} else {
		fmt.Fprintf(os.Stderr, "[bridge] standby mode: failed initial lease acquire (%v), will retry in 15s\n", lErr)
	}
	defer func() {
		stopLeaderRuntime()
		_ = st.ReleaseLease(leaderOwnerID)
	}()
	go func() {
		tk := time.NewTicker(15 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-streamCtx.Done():
				return
			case <-tk.C:
				lease, won, lErr := st.AcquireOrRenewLease(leaderOwnerID, os.Getpid(), 45*time.Second, time.Now().UTC())
				if lErr != nil {
					continue
				}
				if won {
					if eng.LeaderEpoch() != lease.Epoch {
						fmt.Fprintf(os.Stderr, "[bridge] promoted/renewed leader lease epoch=%d\n", lease.Epoch)
					}
					startLeaderRuntime(lease.Epoch)
				} else if eng.LeaderEpoch() != store.StandbyEpoch {
					fmt.Fprintf(os.Stderr, "[bridge] lost leader lease to %s (epoch=%d), demoting to standby\n", lease.OwnerID, lease.Epoch)
					stopLeaderRuntime()
				}
			}
		}
	}()

	// Cross-platform drain marker watcher (enables graceful --drain on Windows without SIGHUP).
	drainFile := service.DrainMarkerPath(cfg.StudioHome)
	_ = os.Remove(drainFile)
	drainTrigger := make(chan struct{}, 1)
	go func() {
		tk := time.NewTicker(2 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-streamCtx.Done():
				return
			case <-tk.C:
				if _, err := os.Stat(drainFile); err == nil {
					_ = os.Remove(drainFile)
					select {
					case drainTrigger <- struct{}{}:
					default:
					}
					return
				}
			}
		}
	}()

	_ = st.AddAudit("bridge_start", fmt.Sprintf("双 Bot 桥接引擎与内置定时调度已启动（PID %d · mode=%s）", os.Getpid(), execCfg.Mode))
	fmt.Printf("Persona Lark Studio Bridge %s 运行中（PID %d · mode=%s），等待飞书长连接事件…\n", Version, os.Getpid(), execCfg.Mode)

	select {
	case sig := <-sigCh:
		fmt.Printf("收到信号 %s，开始执行 --drain 优雅排空…\n", sig)
	case <-drainTrigger:
		fmt.Println("收到跨平台排空标记（bridge.drain），开始执行 --drain 优雅排空…")
	}
	cancelStreams()
	leaderMu.Lock()
	activeCoalescer := coalescer
	leaderMu.Unlock()
	if activeCoalescer != nil {
		activeCoalescer.FlushAll(context.Background())
	}
	if err := eng.Drain(time.Duration(cfg.DrainTimeoutS) * time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "排空提示：%v\n", err)
	}
	fmt.Println("桥接引擎已安全退出。")
}

func collectUnreadItems(ctx context.Context, cfg *config.Config) []triage.RawInboxItem {
	var items []triage.RawInboxItem
	seen := map[string]bool{}
	appendUnique := func(it triage.RawInboxItem, dedupKey string) {
		if dedupKey != "" {
			if seen[dedupKey] {
				return
			}
			seen[dedupKey] = true
		}
		items = append(items, it)
	}

	// 1. Personal unreplied group @me and P2P messages (covers all non-muted groups, even outside FocusChats).
	for _, it := range collectPersonalUnreadAtMe(ctx, cfg) {
		appendUnique(it, it.Source+":"+it.ChatID+":"+it.Title+":"+it.Body)
	}

	// 2. Explicitly watched group archives (if WatchChatIDs are configured).
	if cfg.CommandBot.Enabled && len(cfg.Triage.WatchChatIDs) > 0 {
		cli := lark.NewCLIClient(cfg.LarkBin, cfg.CommandBot.Profile)
		if cfg.EffectiveArchive().Enabled {
			arch := archive.Open(cfg.StudioHome)
			rep := arch.SyncAll(ctx, cli, cfg.Triage.WatchChatIDs, 24*time.Hour)
			added := 0
			for _, r := range rep.Results {
				for _, m := range r.NewOrRevised {
					if m.Deleted || strings.TrimSpace(m.Body) == "" {
						continue
					}
					title := "群聊增量消息"
					if len(m.Revisions) > 0 {
						title = "群聊已修订消息"
					}
					appendUnique(triage.RawInboxItem{
						Source:    "group",
						ChatID:    m.ChatID,
						MessageID: m.MessageID,
						Title:     title,
						Body:      m.Body,
					}, "arch:"+m.ChatID+":"+m.MessageID)
					added++
				}
			}
			if added == 0 {
				for _, m := range arch.RecentMessages(cfg.Triage.WatchChatIDs, time.Now().Add(-16*time.Hour), 40) {
					appendUnique(triage.RawInboxItem{
						Source:    "group",
						ChatID:    m.ChatID,
						MessageID: m.MessageID,
						Title:     "群聊归档消息",
						Body:      m.Body,
					}, "arch:"+m.ChatID+":"+m.MessageID)
				}
			}
			return items
		}
		since := time.Now().Add(-16 * time.Hour)
		for _, cid := range cfg.Triage.WatchChatIDs {
			msgs, err := cli.ListChatMessages(ctx, cid, since)
			if err != nil {
				continue
			}
			for _, m := range msgs {
				body, _ := m["content"].(string)
				if body == "" {
					body, _ = m["text"].(string)
				}
				mid, _ := m["message_id"].(string)
				appendUnique(triage.RawInboxItem{
					Source:    "group",
					ChatID:    cid,
					MessageID: mid,
					Title:     "会话未读消息",
					Body:      body,
				}, "")
			}
		}
	}
	return items
}

// resolvePersonalLarkProfile returns the user-authenticated lark-cli profile used for personal
// unread scanning and owner-authorized replies (--as user), never falling back to a bot-only profile.
func resolvePersonalLarkProfile(cfg *config.Config) string {
	if p := strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE")); p != "" {
		return p
	}
	if cfg != nil && strings.TrimSpace(cfg.StudioHome) != "" {
		var prefs struct {
			Profile string `json:"Profile"`
		}
		if raw, err := os.ReadFile(filepath.Join(cfg.StudioHome, "inbox.json")); err == nil {
			_ = json.Unmarshal(raw, &prefs)
			if p := strings.TrimSpace(prefs.Profile); p != "" {
				return p
			}
		}
	}
	if cfg != nil {
		if p := strings.TrimSpace(cfg.EffectiveKnowledgeSync().Profile); p != "" {
			return p
		}
		if p := strings.TrimSpace(cfg.EffectiveTeamCollab().Profile); p != "" {
			return p
		}
	}
	return ""
}

// collectPersonalUnreadAtMe scans the owner's last 16h of group @me and P2P messages,
// filtering out @all broadcasts, muted chats/senders, and items the owner already replied to.
func collectPersonalUnreadAtMe(ctx context.Context, cfg *config.Config) []triage.RawInboxItem {
	var prefs struct {
		Profile            string            `json:"Profile"`
		GroupSkipAtAll     *bool             `json:"GroupSkipAtAll"`
		MutedChats         map[string]string `json:"MutedChats"`
		MutedSenders       map[string]string `json:"MutedSenders"`
		VipWatchEnabled    bool              `json:"VipWatchEnabled"`
		VipWatchSenders    map[string]string `json:"VipWatchSenders"`
		VipWatchMutedChats map[string]string `json:"VipWatchMutedChats"`
	}
	if cfg != nil && strings.TrimSpace(cfg.StudioHome) != "" {
		if raw, err := os.ReadFile(filepath.Join(cfg.StudioHome, "inbox.json")); err == nil {
			_ = json.Unmarshal(raw, &prefs)
		}
	}
	profile := resolvePersonalLarkProfile(cfg)
	if profile == "" {
		return nil
	}
	skipAtAll := true
	if prefs.GroupSkipAtAll != nil {
		skipAtAll = *prefs.GroupSkipAtAll
	}
	larkBin := ""
	if cfg != nil {
		larkBin = cfg.LarkBin
	}
	cli := lark.NewCLIClient(larkBin, profile)
	tCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	ownerID, err := cli.User(tCtx)
	if err != nil || ownerID == "" {
		return nil
	}
	now := time.Now().Truncate(time.Second)
	since := now.Add(-16 * time.Hour)

	var rawMsgs []lark.PrivateMessage
	if gmsgs, gerr := cli.SearchGroupAtMe(tCtx, since, now); gerr == nil {
		rawMsgs = append(rawMsgs, gmsgs...)
	}
	if prefs.VipWatchEnabled && len(prefs.VipWatchSenders) > 0 {
		var vipIDs []string
		for k := range prefs.VipWatchSenders {
			if strings.HasPrefix(strings.TrimSpace(k), "ou_") {
				vipIDs = append(vipIDs, strings.TrimSpace(k))
			}
		}
		if len(vipIDs) > 0 {
			if vmsgs, verr := cli.SearchGroupBySenders(tCtx, vipIDs, since, now); verr == nil {
				for _, vm := range vmsgs {
					if _, muted := prefs.VipWatchMutedChats[vm.Chat]; !muted {
						rawMsgs = append(rawMsgs, vm)
					}
				}
			}
		}
	}
	if pmsgs, perr := cli.SearchPrivate(tCtx, since, now); perr == nil {
		rawMsgs = append(rawMsgs, pmsgs...)
	}
	if len(rawMsgs) == 0 {
		return nil
	}

	// Keep the latest incoming candidate per (chat, sender) and verify via RecentFor whether owner already replied.
	type cand struct {
		msg lark.PrivateMessage
	}
	byChat := map[string][]cand{}
	var chatOrder []string
	seenMsg := map[string]bool{}
	for _, m := range rawMsgs {
		if m.Deleted || m.Sender.Type != "user" || m.Sender.Agent || m.Sender.ID == ownerID || strings.TrimSpace(m.Content) == "" {
			continue
		}
		isVip := prefs.VipWatchEnabled && m.Type == "group" && prefs.VipWatchSenders[m.Sender.ID] != ""
		if isVip {
			if _, muted := prefs.VipWatchMutedChats[m.Chat]; muted {
				continue
			}
		} else {
			if m.Type == "group" && skipAtAll && m.IsAtAll(ownerID) {
				continue
			}
			if _, muted := prefs.MutedChats[m.Chat]; muted {
				continue
			}
			if _, muted := prefs.MutedSenders[m.Sender.ID]; muted {
				continue
			}
		}
		if seenMsg[m.ID] {
			continue
		}
		seenMsg[m.ID] = true
		if _, ok := byChat[m.Chat]; !ok {
			chatOrder = append(chatOrder, m.Chat)
		}
		byChat[m.Chat] = append(byChat[m.Chat], cand{msg: m})
	}

	var out []triage.RawInboxItem
	checkedChats := 0
	for _, cid := range chatOrder {
		if checkedChats >= 18 || len(out) >= 25 {
			break
		}
		checkedChats++
		cands := byChat[cid]
		if len(cands) == 0 {
			continue
		}
		ct := cands[0].msg.Type
		recent, rErr := cli.RecentFor(tCtx, cid, ct)
		// Determine which message IDs appear BEFORE any owner reply in recent (descending order).
		unreplied := map[string]bool{}
		if rErr == nil && len(recent) > 0 {
			for _, rm := range recent {
				if rm.Sender.ID == ownerID {
					break
				}
				unreplied[rm.ID] = true
			}
		}
		for _, c := range cands {
			if rErr == nil && len(recent) > 0 && !unreplied[c.msg.ID] {
				continue // owner already replied newer than this message
			}
			sender := strings.TrimSpace(c.msg.Sender.Name)
			if sender == "" {
				sender = c.msg.Sender.ID
			}
			src := "dm"
			title := "[私聊] " + sender
			hint := "近16h未回复私聊"
			if c.msg.Type == "group" {
				src = "group"
				if strings.TrimSpace(c.msg.ChatName) != "" {
					title = fmt.Sprintf("[群·%s] %s", c.msg.ChatName, sender)
				} else {
					title = "[群聊@我] " + sender
				}
				hint = "近16h未回复群聊@我"
			}
			out = append(out, triage.RawInboxItem{
				Source:       src,
				ChatID:       cid,
				MessageID:    c.msg.ID,
				Title:        title,
				Body:         redact.Text(c.msg.Content),
				EvidenceHint: hint,
			})
			if len(out) >= 25 {
				break
			}
		}
	}
	return out
}
