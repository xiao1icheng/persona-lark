// Author: xiaolicheng
package digest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const DefaultYunxiaoAPIBase = "https://openapi-rdc.aliyuncs.com"

var (
	validIdentifierRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	yunxiaoStatusRank = map[string]int{
		"待确认": 0, "待处理": 1, "处理中": 2, "开发中": 3,
		"开发完成": 4, "测试中": 5, "测试完成": 6, "已修复": 7, "暂不修复": 8,
	}
	yunxiaoCategories = []struct {
		Key   string
		Label string
	}{
		{Key: "Req", Label: "需求"},
		{Key: "Bug", Label: "缺陷"},
	}
)

// YunxiaoConfig configures read-only Yunxiao OpenAPI querying.
// Tokens are passed transiently in memory from Vault and never persisted to config or logs.
type YunxiaoConfig struct {
	APIBase    string
	OrgID      string
	AssigneeID string
	Token      string
	Timeout    time.Duration
	HTTPClient *http.Client
}

// WorkItem is one sanitized open Yunxiao work item assigned to the owner.
type WorkItem struct {
	ID           string `json:"id"`
	SerialNumber string `json:"serial_number"`
	Subject      string `json:"subject"`
	Category     string `json:"category"` // Req | Bug
	Status       string `json:"status"`
	StatusStage  string `json:"status_stage"`
	ProjectID    string `json:"project_id"`
	URL          string `json:"url"`
}

// StatusBucket groups open items under their original Yunxiao status name.
type StatusBucket struct {
	Status string     `json:"status"`
	Items  []WorkItem `json:"items"`
}

// YunxiaoSummary summarizes read-only open requirements and bugs assigned to the owner.
type YunxiaoSummary struct {
	Enabled         bool           `json:"enabled"`
	OK              bool           `json:"ok"`
	Incomplete      bool           `json:"incomplete"`
	Warning         string         `json:"warning,omitempty"`
	TotalOpen       int            `json:"total_open"`
	ReqCount        int            `json:"req_count"`
	BugCount        int            `json:"bug_count"`
	ProjectsScanned int            `json:"projects_scanned"`
	RawItemsScanned int            `json:"raw_items_scanned"`
	ReqGroups       []StatusBucket `json:"req_groups,omitempty"`
	BugGroups       []StatusBucket `json:"bug_groups,omitempty"`
}

func validateIdent(v string) (string, error) {
	v = strings.TrimSpace(v)
	if !validIdentifierRe.MatchString(v) {
		return "", errors.New("invalid_identifier")
	}
	return v, nil
}

// EscapeLarkPlain collapses whitespace, clips to maxRunes, and HTML-escapes Lark Markdown
// control characters so external work-item titles cannot inject mentions, links, or formatting.
func EscapeLarkPlain(text string, maxRunes int) string {
	fields := strings.Fields(text)
	clean := strings.Join(fields, " ")
	if maxRunes > 0 {
		runes := []rune(clean)
		if len(runes) > maxRunes {
			clean = string(runes[:maxRunes-1]) + "…"
		}
	}
	var sb strings.Builder
	sb.Grow(len(clean) + 16)
	for _, r := range clean {
		switch r {
		case '<', '>', '[', ']', '(', ')', '*', '~', '`', '@', '&', '\\', '_', '#', ':':
			fmt.Fprintf(&sb, "&#%d;", r)
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

type yunxiaoRow struct {
	ID            string `json:"id"`
	SerialNumber  string `json:"serialNumber"`
	Subject       string `json:"subject"`
	CategoryID    string `json:"categoryId"`
	LogicalStatus string `json:"logicalStatus"`
	StatusStageID any    `json:"statusStageId"`
	AssignedTo    *struct {
		ID string `json:"id"`
	} `json:"assignedTo"`
	Status *struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
	} `json:"status"`
	Space *struct {
		ID string `json:"id"`
	} `json:"space"`
}

type yunxiaoProject struct {
	ID string `json:"id"`
}

func stageString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strconv.Itoa(int(x))
	case int:
		return strconv.Itoa(x)
	default:
		return ""
	}
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func newYunxiaoHTTPClient(base *http.Client) *http.Client {
	if base != nil {
		cp := *base
		cp.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		return &cp
	}
	return &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func fetchPagesRaw(ctx context.Context, client *http.Client, endpoint, token string, filters map[string]any) ([]json.RawMessage, error) {
	var rows []json.RawMessage
	seenIDs := map[string]struct{}{}
	page := 1
	total, totalPages := -1, -1

	for {
		bodyMap := make(map[string]any, len(filters)+2)
		for k, v := range filters {
			bodyMap[k] = v
		}
		bodyMap["page"] = page
		bodyMap["perPage"] = 200
		payload, err := json.Marshal(bodyMap)
		if err != nil {
			return nil, err
		}

		var resp *http.Response
		var lastErr error
		for attempt := 0; attempt < 2; attempt++ {
			if ctx.Err() != nil {
				return nil, errors.New("yunxiao_timeout")
			}
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
			if reqErr != nil {
				return nil, reqErr
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-yunxiao-token", token)
			resp, lastErr = client.Do(req)
			if lastErr == nil {
				if resp.StatusCode < 500 {
					break
				}
				_ = resp.Body.Close()
				if attempt == 0 {
					continue
				}
			}
		}
		if lastErr != nil {
			return nil, lastErr
		}
		rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("yunxiao_search_failed:%d", resp.StatusCode)
		}
		hdrTotal, err1 := strconv.Atoi(strings.TrimSpace(resp.Header.Get("x-total")))
		hdrPages, err2 := strconv.Atoi(strings.TrimSpace(resp.Header.Get("x-total-pages")))
		if err1 != nil || err2 != nil || hdrTotal < 0 || hdrPages < 0 {
			return nil, errors.New("invalid_page_headers")
		}
		var batch []json.RawMessage
		if err := json.Unmarshal(rawBody, &batch); err != nil {
			return nil, errors.New("invalid_page_json")
		}
		if page == 1 {
			total, totalPages = hdrTotal, hdrPages
		}
		if hdrTotal != total || hdrPages != totalPages || (total > 0 && (len(batch) == 0 || totalPages == 0)) || (total == 0 && totalPages > 1) {
			return nil, errors.New("invalid_page")
		}
		for _, raw := range batch {
			var idHolder struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &idHolder); err != nil {
				return nil, errors.New("invalid_row")
			}
			id, err := validateIdent(idHolder.ID)
			if err != nil {
				return nil, err
			}
			seenIDs[id] = struct{}{}
			rows = append(rows, raw)
		}
		if page >= totalPages {
			if len(seenIDs) != total || len(rows) != total {
				return nil, errors.New("incomplete_pages")
			}
			return rows, nil
		}
		page++
	}
}

// FetchYunxiao queries visible projects and open work items assigned to AssigneeID (strictly read-only).
// Any pagination gap, duplicate ID, redirect, scope mismatch, or auth error degrades cleanly to Incomplete=true.
func FetchYunxiao(ctx context.Context, cfg YunxiaoConfig) YunxiaoSummary {
	summary := YunxiaoSummary{Enabled: true}
	fail := func() YunxiaoSummary {
		summary.OK = false
		summary.Incomplete = true
		summary.Warning = "云效读取不完整，本次不显示数量，请到云效核对。"
		return summary
	}

	orgID, err := validateIdent(cfg.OrgID)
	if err != nil {
		return fail()
	}
	assigneeID, err := validateIdent(cfg.AssigneeID)
	if err != nil {
		return fail()
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return fail()
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if apiBase == "" {
		apiBase = DefaultYunxiaoAPIBase
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 25 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := newYunxiaoHTTPClient(cfg.HTTPClient)
	baseURL := fmt.Sprintf("%s/oapi/v1/projex/organizations/%s/", apiBase, orgID)

	rawProjects, err := fetchPagesRaw(runCtx, client, baseURL+"projects:search", token, map[string]any{})
	if err != nil || len(rawProjects) == 0 {
		return fail()
	}
	projects := make([]yunxiaoProject, 0, len(rawProjects))
	for _, rp := range rawProjects {
		var p yunxiaoProject
		if err := json.Unmarshal(rp, &p); err != nil {
			return fail()
		}
		if _, err := validateIdent(p.ID); err != nil {
			return fail()
		}
		projects = append(projects, p)
	}
	summary.ProjectsScanned = len(projects)

	type projRes struct {
		rows []yunxiaoRow
		err  error
	}
	sem := make(chan struct{}, 3)
	resCh := make(chan projRes, len(projects))
	var wg sync.WaitGroup
	for _, p := range projects {
		wg.Add(1)
		go func(proj yunxiaoProject) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-runCtx.Done():
				resCh <- projRes{err: runCtx.Err()}
				return
			}
			var combined []yunxiaoRow
			for _, cat := range yunxiaoCategories {
				rawItems, err := fetchPagesRaw(runCtx, client, baseURL+"workitems:search", token, map[string]any{
					"category":  cat.Key,
					"spaceType": "Project",
					"spaceId":   proj.ID,
				})
				if err != nil {
					resCh <- projRes{err: err}
					return
				}
				for _, ri := range rawItems {
					var row yunxiaoRow
					if err := json.Unmarshal(ri, &row); err != nil {
						resCh <- projRes{err: err}
						return
					}
					if row.CategoryID != cat.Key || row.Space == nil || row.Space.ID != proj.ID {
						resCh <- projRes{err: errors.New("scope_mismatch")}
						return
					}
					combined = append(combined, row)
				}
			}
			resCh <- projRes{rows: combined}
		}(p)
	}
	wg.Wait()
	close(resCh)

	var allRows []yunxiaoRow
	for pr := range resCh {
		if pr.err != nil {
			return fail()
		}
		allRows = append(allRows, pr.rows...)
	}
	summary.RawItemsScanned = len(allRows)

	grouped, err := groupYunxiaoRows(allRows, assigneeID)
	if err != nil {
		return fail()
	}
	summary.ReqGroups = toSortedBuckets(grouped["Req"])
	summary.BugGroups = toSortedBuckets(grouped["Bug"])
	for _, b := range summary.ReqGroups {
		summary.ReqCount += len(b.Items)
	}
	for _, b := range summary.BugGroups {
		summary.BugCount += len(b.Items)
	}
	summary.TotalOpen = summary.ReqCount + summary.BugCount
	summary.OK = true
	return summary
}

func groupYunxiaoRows(rows []yunxiaoRow, assigneeID string) (map[string]map[string][]WorkItem, error) {
	groups := map[string]map[string][]WorkItem{
		"Req": {},
		"Bug": {},
	}
	seen := map[string]struct{}{}
	for _, row := range rows {
		ident, err := validateIdent(row.ID)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[ident]; dup {
			return nil, errors.New("duplicate_work_item")
		}
		seen[ident] = struct{}{}

		if row.LogicalStatus != "NORMAL" || row.AssignedTo == nil || row.AssignedTo.ID != assigneeID {
			continue
		}
		// Stages 4 and 5 are terminal (done/closed/cancelled). Stage 3 includes fixed/wontfix unclosed bugs.
		stage := stageString(row.StatusStageID)
		if stage == "4" || stage == "5" {
			continue
		}
		if !isAllDigits(stage) || row.Status == nil {
			return nil, errors.New("missing_status")
		}
		statusName := strings.TrimSpace(row.Status.DisplayName)
		if statusName == "" {
			statusName = strings.TrimSpace(row.Status.Name)
		}
		if statusName == "" {
			return nil, errors.New("missing_status")
		}
		if row.CategoryID != "Req" && row.CategoryID != "Bug" {
			continue
		}
		if row.Space == nil {
			return nil, errors.New("missing_space")
		}
		projID, err := validateIdent(row.Space.ID)
		if err != nil {
			return nil, err
		}
		serial, err := validateIdent(row.SerialNumber)
		if err != nil {
			return nil, err
		}
		itemURL := fmt.Sprintf("https://devops.aliyun.com/projex/project/%s/%s#openWorkitemIdentifier=%s",
			projID, strings.ToLower(row.CategoryID), ident)
		groups[row.CategoryID][statusName] = append(groups[row.CategoryID][statusName], WorkItem{
			ID:           ident,
			SerialNumber: serial,
			Subject:      EscapeLarkPlain(row.Subject, 48),
			Category:     row.CategoryID,
			Status:       statusName,
			StatusStage:  stage,
			ProjectID:    projID,
			URL:          itemURL,
		})
	}
	return groups, nil
}

func toSortedBuckets(m map[string][]WorkItem) []StatusBucket {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		ri, oki := yunxiaoStatusRank[names[i]]
		rj, okj := yunxiaoStatusRank[names[j]]
		if oki && okj && ri != rj {
			return ri < rj
		}
		if oki != okj {
			return oki
		}
		return names[i] < names[j]
	})
	out := make([]StatusBucket, 0, len(names))
	for _, n := range names {
		items := m[n]
		sort.Slice(items, func(i, j int) bool {
			return items[i].SerialNumber < items[j].SerialNumber
		})
		out = append(out, StatusBucket{Status: n, Items: items})
	}
	return out
}
