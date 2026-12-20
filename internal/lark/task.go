package lark

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// TaskItem represents a Lark Task or unified todo entry.
type TaskItem struct {
	ID        string `json:"id"`
	Summary   string `json:"summary"`
	Due       string `json:"due,omitempty"`
	URL       string `json:"url,omitempty"`
	Completed bool   `json:"completed"`
}

// IsMissingScopeError reports whether a lark-cli error is due to missing user OAuth scopes.
func IsMissingScopeError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "missing_scope") || strings.Contains(s, "missing required scope")
}

// CreateTask creates a personal Lark Task via `lark-cli task +create --as user`.
func (c *CLIClient) CreateTask(ctx context.Context, summary, description, due, assigneeOpenID, idempotencyKey string) (TaskItem, error) {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return TaskItem{}, errors.New("待办标题不能为空")
	}
	args := []string{"task", "+create", "--as", "user", "--summary", summary, "--json"}
	if strings.TrimSpace(description) != "" {
		args = append(args, "--description", strings.TrimSpace(description))
	}
	if strings.TrimSpace(due) != "" {
		args = append(args, "--due", strings.TrimSpace(due))
	}
	if strings.HasPrefix(strings.TrimSpace(assigneeOpenID), "ou_") {
		args = append(args, "--assignee", strings.TrimSpace(assigneeOpenID))
	}
	if strings.TrimSpace(idempotencyKey) != "" {
		args = append(args, "--idempotency-key", strings.TrimSpace(idempotencyKey))
	}
	r, err := c.runJSON(ctx, "", args...)
	if err != nil {
		return TaskItem{}, err
	}
	data, _ := r["data"].(map[string]any)
	taskObj, _ := data["task"].(map[string]any)
	if taskObj == nil {
		taskObj = data
	}
	guid := firstStr(taskObj, "guid", "id", "task_id")
	if guid == "" {
		return TaskItem{}, errors.New("飞书任务创建结果未确认")
	}
	return TaskItem{
		ID:      guid,
		Summary: firstStr(taskObj, "summary", "title"),
		URL:     firstStr(taskObj, "url"),
	}, nil
}

// ListMyTasks lists incomplete personal Lark Tasks via `lark-cli task +get-my-tasks --as user`.
func (c *CLIClient) ListMyTasks(ctx context.Context, limit int) ([]TaskItem, error) {
	if limit <= 0 || limit > 40 {
		limit = 20
	}
	r, err := c.runJSON(ctx, "", "task", "+get-my-tasks", "--as", "user", "--complete=false", "--page-limit", "1", "--json")
	if err != nil {
		return nil, err
	}
	data, _ := r["data"].(map[string]any)
	rawItems := data["items"]
	if rawItems == nil {
		rawItems = data["tasks"]
	}
	b, _ := json.Marshal(rawItems)
	var rawList []map[string]any
	if json.Unmarshal(b, &rawList) != nil {
		return nil, nil
	}
	out := make([]TaskItem, 0, len(rawList))
	for _, it := range rawList {
		if len(out) >= limit {
			break
		}
		guid := firstStr(it, "guid", "id", "task_id")
		sum := firstStr(it, "summary", "title")
		if guid == "" || sum == "" {
			continue
		}
		due := ""
		if d, ok := it["due"].(map[string]any); ok {
			due = firstStr(d, "timestamp", "date", "time")
		} else if ds, ok := it["due"].(string); ok {
			due = ds
		}
		out = append(out, TaskItem{
			ID:      guid,
			Summary: sum,
			Due:     due,
			URL:     firstStr(it, "url"),
		})
	}
	return out, nil
}

// CompleteTask marks a Lark Task complete via `lark-cli task +complete --as user`.
func (c *CLIClient) CompleteTask(ctx context.Context, taskID string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return errors.New("缺少任务 ID")
	}
	_, err := c.runJSON(ctx, "", "task", "+complete", "--as", "user", "--task-id", taskID, "--json")
	return err
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
