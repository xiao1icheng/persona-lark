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
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	workitemSerialRe   = regexp.MustCompile(`\b([A-Z]{2,8}-\d{1,6})\b`)
	nonWorkitemPrefix  = map[string]bool{
		"AES": true, "API": true, "ARM": true, "AWS": true, "BDT": true, "CD": true, "CI": true,
		"CLI": true, "CNY": true, "CPU": true, "CSS": true, "CVE": true, "DB": true, "DNS": true,
		"ERR": true, "EVT": true, "GCP": true, "GIT": true, "GPU": true, "HTML": true, "HTTP": true,
		"HTTPS": true, "ID": true, "IP": true, "ISO": true, "JDK": true, "JSON": true, "JWT": true,
		"L0": true, "L1": true, "L2": true, "LOG": true, "MD": true, "MR": true, "NO": true,
		"OK": true, "OS": true, "OTP": true, "P0": true, "P1": true, "P2": true, "P3": true,
		"PG": true, "PM": true, "PR": true, "QA": true, "RAM": true, "RFC": true, "RMB": true,
		"RSA": true, "SDK": true, "SHA": true, "SQL": true, "SSD": true, "SSH": true, "SSL": true,
		"TCP": true, "TLS": true, "UDP": true, "UI": true, "URI": true, "URL": true, "USD": true,
		"UTF": true, "UX": true, "V1": true, "V2": true, "V3": true, "WAL": true, "XML": true,
	}
	pendingStartStatusSet = map[string]bool{
		"待处理": true, "待开发": true, "待确认": true, "待排期": true, "未开始": true, "待分析": true, "需求池": true, "新建": true,
		"open": true, "to do": true, "todo": true, "backlog": true, "pending": true, "new": true,
	}
	inProgressPreferredOrder = []string{
		"处理中", "开发中", "进行中", "研发中", "实现中",
		"In Progress", "Developing", "Doing", "In Development",
	}
	midStageExcludeRe = regexp.MustCompile(`(?i)(测试|验收|发布|上线|完成|关闭|挂起|暂停|取消|作废|拒绝|待|test|verify|done|closed|cancel|reject|pending|todo)`)
)

// WorkitemTransitionResult describes the outcome of attempting to move a Yunxiao Req to 「处理中」.
type WorkitemTransitionResult struct {
	Serial     string `json:"serial"`
	WorkitemID string `json:"workitem_id,omitempty"`
	Updated    bool   `json:"updated"`
	Skipped    bool   `json:"skipped"`
	FromStatus string `json:"from_status,omitempty"`
	ToStatus   string `json:"to_status,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// ExtractWorkitemSerials returns up to 3 deduplicated candidate Yunxiao workitem serial numbers (e.g. PROJ-101)
// found in the supplied texts, filtering out common technical tokens such as UTF-8, SHA-256, or HTTP-200.
func ExtractWorkitemSerials(texts ...string) []string {
	var out []string
	seen := map[string]bool{}
	for _, txt := range texts {
		// Scan at most the leading 1200 bytes of each text block so long pasted logs cannot trigger unintended items.
		if len(txt) > 1200 {
			txt = txt[:1200]
		}
		for _, m := range workitemSerialRe.FindAllStringSubmatch(txt, -1) {
			if len(m) < 2 {
				continue
			}
			serial := strings.ToUpper(strings.TrimSpace(m[1]))
			prefix, _, ok := strings.Cut(serial, "-")
			if !ok || nonWorkitemPrefix[prefix] || seen[serial] {
				continue
			}
			seen[serial] = true
			out = append(out, serial)
			if len(out) >= 3 {
				return out
			}
		}
	}
	return out
}

func isPendingStartStatusName(name string) bool {
	return pendingStartStatusSet[strings.ToLower(strings.TrimSpace(name))]
}

func isReqCategory(cat string) bool {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case "req", "requirement", "需求":
		return true
	default:
		return false
	}
}

func yunxiaoJSONDo(ctx context.Context, client *http.Client, method, endpoint, token string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("x-yunxiao-token", token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	return resp.StatusCode, raw, err
}

// MarkReqInProgress inspects a single Yunxiao workitem by serialNumber (or id) and, strictly when it is an active
// Requirement (category=Req) still in a pending-start status (e.g. 待处理/待开发), transitions it to 「处理中」
// (falling back to 开发中/进行中/In Progress only if 「处理中」 is absent from the item's workflow).
// Bugs, Tasks, archived items, and requirements already in progress/testing/done are never modified.
func MarkReqInProgress(ctx context.Context, cfg YunxiaoConfig, serial string) (WorkitemTransitionResult, error) {
	res := WorkitemTransitionResult{Serial: strings.TrimSpace(serial)}
	orgID, err := validateIdent(cfg.OrgID)
	if err != nil {
		return res, errors.New("invalid_org_id")
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return res, errors.New("missing_token")
	}
	ref, err := validateIdent(serial)
	if err != nil {
		res.Skipped = true
		res.Reason = "invalid_serial"
		return res, nil
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if apiBase == "" {
		apiBase = DefaultYunxiaoAPIBase
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := newYunxiaoHTTPClient(cfg.HTTPClient)

	// 1. Read workitem details (read-only) to verify category == Req and current status is pending-start.
	getURL := fmt.Sprintf("%s/oapi/v1/projex/organizations/%s/workitems/%s", apiBase, url.PathEscape(orgID), url.PathEscape(ref))
	code, raw, err := yunxiaoJSONDo(rctx, client, http.MethodGet, getURL, token, nil)
	if err != nil {
		return res, err
	}
	if code == http.StatusNotFound {
		res.Skipped = true
		res.Reason = "not_found"
		return res, nil
	}
	if code != http.StatusOK {
		return res, fmt.Errorf("yunxiao_get_workitem_http_%d", code)
	}
	var item struct {
		ID            string `json:"id"`
		SerialNumber  string `json:"serialNumber"`
		CategoryID    string `json:"categoryId"`
		Category      string `json:"category"`
		LogicalStatus string `json:"logicalStatus"`
		Status        *struct {
			Name        string `json:"name"`
			DisplayName string `json:"displayName"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &item); err != nil || strings.TrimSpace(item.ID) == "" {
		res.Skipped = true
		res.Reason = "invalid_workitem_payload"
		return res, nil
	}
	wid, err := validateIdent(item.ID)
	if err != nil {
		res.Skipped = true
		res.Reason = "invalid_workitem_id"
		return res, nil
	}
	res.WorkitemID = wid
	if strings.TrimSpace(item.SerialNumber) != "" {
		res.Serial = strings.TrimSpace(item.SerialNumber)
	}
	if item.LogicalStatus != "" && item.LogicalStatus != "NORMAL" {
		res.Skipped = true
		res.Reason = "not_normal_status"
		return res, nil
	}
	cat := item.CategoryID
	if cat == "" {
		cat = item.Category
	}
	if !isReqCategory(cat) {
		res.Skipped = true
		res.Reason = "not_req"
		return res, nil
	}
	curStatus := ""
	if item.Status != nil {
		curStatus = strings.TrimSpace(item.Status.DisplayName)
		if curStatus == "" {
			curStatus = strings.TrimSpace(item.Status.Name)
		}
	}
	res.FromStatus = curStatus
	if !isPendingStartStatusName(curStatus) {
		res.Skipped = true
		res.Reason = "already_started_or_later"
		return res, nil
	}

	// 2. Fetch real workflow statuses for this workitem and resolve target status ID (preferring 「处理中」).
	wfURL := fmt.Sprintf("%s/oapi/v1/projex/organizations/%s/workitems/%s/workflow", apiBase, url.PathEscape(orgID), url.PathEscape(wid))
	wfCode, wfRaw, err := yunxiaoJSONDo(rctx, client, http.MethodGet, wfURL, token, nil)
	if err != nil {
		return res, err
	}
	if wfCode != http.StatusOK {
		return res, fmt.Errorf("yunxiao_get_workflow_http_%d", wfCode)
	}
	var wf struct {
		Statuses []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			DisplayName   string `json:"displayName"`
			StatusStageID any    `json:"statusStageId"`
			Stage         any    `json:"stage"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(wfRaw, &wf); err != nil {
		return res, errors.New("invalid_workflow_payload")
	}
	type stEntry struct {
		id   string
		name string
	}
	byNorm := map[string]stEntry{}
	for _, st := range wf.Statuses {
		sid := strings.TrimSpace(st.ID)
		if sid == "" {
			continue
		}
		for _, nm := range []string{strings.TrimSpace(st.DisplayName), strings.TrimSpace(st.Name)} {
			if nm != "" {
				key := strings.ToLower(nm)
				if _, ok := byNorm[key]; !ok {
					byNorm[key] = stEntry{id: sid, name: nm}
				}
			}
		}
	}
	var target stEntry
	for _, pref := range inProgressPreferredOrder {
		if entry, ok := byNorm[strings.ToLower(pref)]; ok {
			target = entry
			break
		}
	}
	if target.id == "" {
		// Fallback: select first workflow status tagged as mid/in-progress stage (stage 2) excluding test/done/closed.
		for _, st := range wf.Statuses {
			sid := strings.TrimSpace(st.ID)
			if sid == "" {
				continue
			}
			stg := strings.ToLower(stageString(st.StatusStageID))
			if stg == "" {
				stg = strings.ToLower(stageString(st.Stage))
			}
			if stg != "2" && stg != "in_progress" && stg != "inprogress" && stg != "doing" {
				continue
			}
			nm := strings.TrimSpace(st.DisplayName)
			if nm == "" {
				nm = strings.TrimSpace(st.Name)
			}
			if nm != "" && !midStageExcludeRe.MatchString(nm) {
				target = stEntry{id: sid, name: nm}
				break
			}
		}
	}
	if target.id == "" {
		res.Skipped = true
		res.Reason = "target_status_not_in_workflow"
		return res, nil
	}

	// 3. Transition status via PUT (status only, never piggybacking comments).
	putURL := fmt.Sprintf("%s/oapi/v1/projex/organizations/%s/workitems/%s", apiBase, url.PathEscape(orgID), url.PathEscape(wid))
	putCode, _, err := yunxiaoJSONDo(rctx, client, http.MethodPut, putURL, token, map[string]string{"status": target.id})
	if err != nil {
		return res, err
	}
	if putCode != http.StatusOK && putCode != http.StatusNoContent {
		return res, fmt.Errorf("yunxiao_update_status_http_%d", putCode)
	}
	res.Updated = true
	res.ToStatus = target.name
	return res, nil
}
