package kb

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"strings"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
)

// ValidRoles enumerates supported role authorization tags.
var ValidRoles = []string{"main", "worker", "digest", "observer"}

// Normalize sanitizes, deduplicates, and sorts knowledge sources by Order.
func Normalize(sources []config.KnowledgeSource) []config.KnowledgeSource {
	seen := map[string]bool{}
	out := make([]config.KnowledgeSource, 0, len(sources))
	for i, s := range sources {
		s.Title = strings.TrimSpace(s.Title)
		s.Token = strings.TrimSpace(s.Token)
		s.Type = normalizeType(s.Type)
		if s.Title == "" && s.URL != "" {
			parsed := lark.ParseLink(s.URL)
			s.Title = parsed.Title
			if s.Token == "" {
				s.Token = parsed.Token
			}
			if s.Type == "unknown" || s.Type == "" {
				s.Type = parsed.Type
			}
		}
		if s.ID == "" {
			s.ID = "kb_" + shortHex(4)
		}
		if seen[s.ID] {
			continue
		}
		seen[s.ID] = true
		s.Roles = filterRoles(s.Roles)
		if s.Order <= 0 {
			s.Order = i + 1
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Order < out[j].Order
	})
	for i := range out {
		out[i].Order = i + 1
	}
	return out
}

// AddFromURL parses a pasted Lark/Feishu URL or Wiki space ID and creates a normalized KnowledgeSource.
func AddFromURL(rawURL, customTitle string, roles []string) (config.KnowledgeSource, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return config.KnowledgeSource{}, errors.New("链接或 Wiki 空间 ID 不能为空")
	}
	var parsed lark.InspectedLink
	if isNumericSpaceID(trimmed) || trimmed == "my_library" {
		parsed = lark.InspectedLink{
			Type:  "wiki_space",
			Token: trimmed,
			Title: "Wiki 空间 " + trimmed,
		}
	} else {
		parsed = lark.ParseLink(trimmed)
	}
	title := strings.TrimSpace(customTitle)
	if title == "" {
		title = parsed.Title
	}
	if title == "" {
		title = "未命名知识源"
	}
	if len(roles) == 0 {
		roles = []string{"main", "worker"}
	}
	return config.KnowledgeSource{
		ID:      "kb_" + shortHex(4),
		Title:   title,
		Type:    normalizeType(parsed.Type),
		Token:   parsed.Token,
		URL:     parsed.URL,
		Roles:   filterRoles(roles),
		Enabled: true,
	}, nil
}

func isNumericSpaceID(s string) bool {
	if len(s) < 10 || len(s) > 25 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ToggleRole flips a role authorization tag on the specified knowledge source.
func ToggleRole(sources []config.KnowledgeSource, id, role string) ([]config.KnowledgeSource, error) {
	if !isValidRole(role) {
		return sources, errors.New("不支持的角色标签：" + role)
	}
	found := false
	for i := range sources {
		if sources[i].ID != id {
			continue
		}
		found = true
		has := false
		next := make([]string, 0, len(sources[i].Roles)+1)
		for _, r := range sources[i].Roles {
			if r == role {
				has = true
				continue
			}
			next = append(next, r)
		}
		if !has {
			next = append(next, role)
		}
		sources[i].Roles = filterRoles(next)
		break
	}
	if !found {
		return sources, errors.New("未找到对应知识源")
	}
	return Normalize(sources), nil
}

// FilterForRole returns only enabled knowledge sources authorized for the given agent role.
func FilterForRole(sources []config.KnowledgeSource, role string) []config.KnowledgeSource {
	role = strings.TrimSpace(role)
	out := make([]config.KnowledgeSource, 0)
	for _, s := range Normalize(sources) {
		if !s.Enabled {
			continue
		}
		for _, r := range s.Roles {
			if r == role {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

func normalizeType(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "wiki_space", "wiki", "lark_wiki":
		return "wiki_space"
	case "docx", "doc", "lark_doc":
		return "docx"
	case "drive_folder", "folder", "lark_folder":
		return "drive_folder"
	case "base", "bitable", "lark_base":
		return "base"
	case "sheets", "sheet":
		return "sheets"
	case "local_md", "markdown", "local":
		return "local_md"
	default:
		return "docx"
	}
}

func isValidRole(r string) bool {
	for _, v := range ValidRoles {
		if v == r {
			return true
		}
	}
	return false
}

func filterRoles(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, r := range in {
		r = strings.ToLower(strings.TrimSpace(r))
		if isValidRole(r) && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

func shortHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
