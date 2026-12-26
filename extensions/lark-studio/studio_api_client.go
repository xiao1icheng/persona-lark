// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// loadDataFromStudioAPI fetches runtime config, tasks, triage, outbox, and inbox summaries
// strictly through Studio's local loopback HTTP API so the sidebar extension is decoupled from
// internal on-disk JSON schemas (state.json / config.json / inbox.json) whenever Studio is online.
func (a *app) loadDataFromStudioAPI(ctx context.Context) (studioConfig, studioState, studioMetrics, bool, bool) {
	if _, _, err := a.resolveStudioEndpoint(); err != nil {
		return studioConfig{}, studioState{}, studioMetrics{}, false, false
	}
	apiCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	var cfgResp struct {
		OK     bool         `json:"ok"`
		Config studioConfig `json:"config"`
	}
	if err := a.callStudioAPI(apiCtx, "GET", "/api/config", nil, &cfgResp); err != nil || !cfgResp.OK {
		return studioConfig{}, studioState{}, studioMetrics{}, false, false
	}
	cfg := cfgResp.Config
	if cfg.Models.Mode == "" {
		cfg.Models.Mode = "auto"
	}

	var st studioState
	var met studioMetrics
	st.Tasks = make(map[string]struct {
		TaskID string `json:"task_id"`
		Title  string `json:"title"`
		Status string `json:"status"`
	})
	st.TriageItems = make(map[string]struct {
		ID       string `json:"id"`
		Category string `json:"category"`
		Title    string `json:"title"`
		Summary  string `json:"summary"`
		Executed bool   `json:"executed"`
	})
	st.Outbox = make(map[string]struct {
		ID    string `json:"id"`
		State string `json:"state"`
	})

	var ovResp struct {
		OK            bool `json:"ok"`
		OutboxPending int  `json:"outbox_pending"`
		OutboxMetrics struct {
			Dead int `json:"dead"`
		} `json:"outbox_metrics"`
		Tasks []struct {
			TaskID string `json:"task_id"`
			Title  string `json:"title"`
			Status string `json:"status"`
		} `json:"tasks"`
		TriageItems []struct {
			ID       string `json:"id"`
			Category string `json:"category"`
			Title    string `json:"title"`
			Summary  string `json:"summary"`
			Executed bool   `json:"executed"`
		} `json:"triage_items"`
		Outbox []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"outbox"`
	}
	if err := a.callStudioAPI(apiCtx, "GET", "/api/overview", nil, &ovResp); err == nil && ovResp.OK {
		met.OutboxPending = ovResp.OutboxPending + ovResp.OutboxMetrics.Dead
		for _, t := range ovResp.Tasks {
			if t.TaskID != "" {
				st.Tasks[t.TaskID] = t
			}
		}
		for _, it := range ovResp.TriageItems {
			if it.ID != "" {
				st.TriageItems[it.ID] = it
			}
		}
		for _, ob := range ovResp.Outbox {
			if ob.ID != "" {
				st.Outbox[ob.ID] = ob
			}
		}
	}

	// GET /api/inbox returns inbox.Snapshot directly (no "ok" envelope; {"disabled":true} when disabled),
	// and inbox.Draft serializes Status/IsVipRadar in PascalCase.
	var inbResp struct {
		Disabled        bool              `json:"disabled"`
		Paused          bool              `json:"paused"`
		GroupAtMe       bool              `json:"group_at_me"`
		VipWatchEnabled bool              `json:"vip_watch_enabled"`
		VipWatchSenders map[string]string `json:"vip_watch_senders"`
		Drafts          []struct {
			Status     string `json:"Status"`
			IsVipRadar bool   `json:"IsVipRadar"`
		} `json:"drafts"`
	}
	if err := a.callStudioAPI(apiCtx, "GET", "/api/inbox", nil, &inbResp); err == nil && !inbResp.Disabled {
		met.InboxPaused = inbResp.Paused
		met.GroupAtMe = inbResp.GroupAtMe
		met.VipWatchEnabled = inbResp.VipWatchEnabled
		met.VipWatchCount = len(inbResp.VipWatchSenders)
		for _, d := range inbResp.Drafts {
			if d.Status == "pending" || d.Status == "redrafting" || d.Status == "investigating" {
				met.PendingDrafts++
				if d.IsVipRadar {
					met.VipPending++
				}
			}
		}
	}

	// Enrich with read-only local search caches (KB index & team feed) when present on disk.
	a.loadLocalCaches(a.resolveHome(), &met)

	configured := cfg.OwnerOpenID != "" || cfg.CommandBot.Enabled || cfg.CommandBot.AppID != "" || len(cfg.Knowledge) > 0 || cfg.PresetName != ""
	return cfg, st, met, configured, true
}

func (a *app) loadLocalCaches(home string, met *studioMetrics) {
	if rawIdx, err := os.ReadFile(filepath.Join(home, "local-kb-index.json")); err == nil {
		var idx localKBIndex
		if json.Unmarshal(rawIdx, &idx) == nil {
			for _, f := range idx.Files {
				met.IndexedChunks = append(met.IndexedChunks, f.Chunks...)
			}
			met.LocalKBChunks = len(met.IndexedChunks)
		}
	}
	if rawMan, err := os.ReadFile(filepath.Join(home, "kb-cache", "manifest.json")); err == nil {
		var man kbCacheManifest
		if json.Unmarshal(rawMan, &man) == nil {
			met.KBManifest = man
			met.CloudKBDocs = len(man.Docs)
		}
	}
	if rawFeed, err := os.ReadFile(filepath.Join(home, "team-cache", "feed.json")); err == nil {
		var feed teamFeedCache
		if json.Unmarshal(rawFeed, &feed) == nil {
			met.TeamFeed = feed
			met.HasTeamFeed = true
		}
	}
}
