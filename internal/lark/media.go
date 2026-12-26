package lark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/xiao1icheng/persona-lark/internal/redact"
)

const maxMediaBytes = 15 << 20 // 15 MiB safety cap per downloaded attachment

var (
	safeResourceKeyRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{4,160}$`)
	inlineImageKeyRe    = regexp.MustCompile(`img_v[0-9]+_[A-Za-z0-9_-]{8,}`)
	inlineFileKeyRe     = regexp.MustCompile(`file_v[0-9]+_[A-Za-z0-9_-]{8,}`)
	htmlParagraphWrapRe = regexp.MustCompile(`(?is)^\s*<p(?:\s+[^>]*)?>([\s\S]*)</p>\s*$`)
	htmlParagraphSepRe  = regexp.MustCompile(`(?is)</p>\s*<p(?:\s+[^>]*)?>`)
	htmlBreakRe         = regexp.MustCompile(`(?i)<br\s*/?>`)
)

// StripSimpleHTMLParagraphs unwraps Lark/lark-cli HTML paragraph wrappers such as
// "<p>国强发消息来了</p>" or "<p>第一行</p><p>第二行</p>" while leaving ordinary text,
// code snippets, and XML markers like <forwarded_messages> untouched.
func StripSimpleHTMLParagraphs(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	m := htmlParagraphWrapRe.FindStringSubmatch(trimmed)
	if len(m) < 2 {
		return trimmed
	}
	inner := htmlParagraphSepRe.ReplaceAllString(m[1], "\n")
	inner = htmlBreakRe.ReplaceAllString(inner, "\n")
	inner = html.UnescapeString(inner)
	inner = strings.ReplaceAll(inner, "\u00a0", " ")
	return strings.TrimSpace(inner)
}

// MediaRef describes an image, file, audio, or merge-forward payload inside a Lark message.
type MediaRef struct {
	Kind string `json:"kind"` // image | file | audio | media | merge_forward
	Key  string `json:"key,omitempty"`
	Name string `json:"name,omitempty"`
}

// ParseMediaRefs extracts plain text plus any image/file/audio/merge_forward references
// from raw Lark message JSON or lark-cli formatted content strings.
func ParseMediaRefs(msgType, rawContent string) (string, []MediaRef) {
	mt := strings.ToLower(strings.TrimSpace(msgType))
	raw := strings.TrimSpace(rawContent)
	if mt == "merge_forward" {
		refs := []MediaRef{{Kind: "merge_forward"}}
		for _, m := range inlineImageKeyRe.FindAllString(raw, 6) {
			refs = append(refs, MediaRef{Kind: "image", Key: m})
		}
		for _, m := range inlineFileKeyRe.FindAllString(raw, 6) {
			refs = append(refs, MediaRef{Kind: "file", Key: m})
		}
		if strings.Contains(raw, "<forwarded_messages>") {
			if mt == "" || mt == "text" {
		return StripSimpleHTMLParagraphs(raw), refs
	}
	return raw, refs
		}
		return "[合并转发消息]", refs
	}

	var refs []MediaRef
	seenKeys := map[string]bool{}
	addRef := func(kind, key, name string) {
		key = strings.TrimSpace(key)
		if key != "" {
			if seenKeys[kind+":"+key] {
				return
			}
			seenKeys[kind+":"+key] = true
		}
		refs = append(refs, MediaRef{Kind: kind, Key: key, Name: sanitizeFileName(name)})
	}

	var body map[string]any
	if raw != "" && strings.HasPrefix(raw, "{") && json.Unmarshal([]byte(raw), &body) == nil && body != nil {
		switch mt {
		case "", "text":
			txt, _ := body["text"].(string)
			return StripSimpleHTMLParagraphs(txt), nil
		case "image":
			if k, _ := body["image_key"].(string); k != "" {
				addRef("image", k, "")
			}
			return "[图片]", refs
		case "file":
			k, _ := body["file_key"].(string)
			n, _ := body["file_name"].(string)
			if k != "" {
				addRef("file", k, n)
			}
			if n != "" {
				return fmt.Sprintf("[文件: %s]", sanitizeFileName(n)), refs
			}
			return "[文件]", refs
		case "audio":
			if k, _ := body["file_key"].(string); k != "" {
				addRef("audio", k, "voice.opus")
			}
			return "[语音消息]", refs
		case "media":
			fk, _ := body["file_key"].(string)
			fn, _ := body["file_name"].(string)
			ik, _ := body["image_key"].(string)
			if fk != "" {
				addRef("media", fk, fn)
			}
			if ik != "" {
				addRef("image", ik, "")
			}
			if fn != "" {
				return fmt.Sprintf("[媒体文件: %s]", sanitizeFileName(fn)), refs
			}
			return "[媒体文件]", refs
		case "post":
			txt, imgKeys := parsePostBody(body)
			for _, ik := range imgKeys {
				addRef("image", ik, "")
			}
			return strings.TrimSpace(txt), refs
		default:
			if t, _ := body["text"].(string); t != "" {
				return strings.TrimSpace(t), refs
			}
		}
	}

	// Fallback for non-JSON strings (e.g., lark-cli formatted text / image tags).
	for _, m := range inlineImageKeyRe.FindAllString(raw, 6) {
		addRef("image", m, "")
	}
	for _, m := range inlineFileKeyRe.FindAllString(raw, 6) {
		kind := "file"
		if mt == "audio" {
			kind = "audio"
		}
		addRef(kind, m, "")
	}
	if len(refs) == 0 && (mt == "image" || mt == "file" || mt == "audio" || mt == "media") {
		addRef(mt, "", "")
	}
	if mt == "" || mt == "text" {
		return StripSimpleHTMLParagraphs(raw), refs
	}
	return raw, refs
}

func parsePostBody(body map[string]any) (string, []string) {
	// Lark post JSON may be wrapped by locale ("zh_cn"/"en_us") or directly contain title/content.
	var doc map[string]any
	if _, hasContent := body["content"]; hasContent {
		doc = body
	} else {
		for _, loc := range []string{"zh_cn", "en_us", "ja_jp"} {
			if sub, ok := body[loc].(map[string]any); ok {
				doc = sub
				break
			}
		}
		if doc == nil {
			for _, v := range body {
				if sub, ok := v.(map[string]any); ok {
					doc = sub
					break
				}
			}
		}
	}
	if doc == nil {
		return "", nil
	}
	var lines []string
	if title, _ := doc["title"].(string); strings.TrimSpace(title) != "" {
		lines = append(lines, strings.TrimSpace(title))
	}
	var imgs []string
	rows, _ := doc["content"].([]any)
	for _, rawRow := range rows {
		row, ok := rawRow.([]any)
		if !ok {
			continue
		}
		var sb strings.Builder
		for _, rawNode := range row {
			node, ok := rawNode.(map[string]any)
			if !ok {
				continue
			}
			tag, _ := node["tag"].(string)
			switch tag {
			case "text", "a":
				if t, _ := node["text"].(string); t != "" {
					sb.WriteString(t)
				}
			case "at":
				if n, _ := node["user_name"].(string); n != "" {
					sb.WriteString("@" + n)
				}
			case "img":
				if ik, _ := node["image_key"].(string); ik != "" {
					imgs = append(imgs, ik)
					sb.WriteString("[图片]")
				}
			}
		}
		if line := strings.TrimSpace(sb.String()); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n"), imgs
}

func sanitizeFileName(name string) string {
	name = strings.TrimSpace(filepath.Base(strings.ReplaceAll(name, "\\", "/")))
	if name == "" || name == "." || name == "/" || name == ".." {
		return ""
	}
	var sb strings.Builder
	for _, r := range name {
		if r < 32 || r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			sb.WriteByte('_')
		} else {
			sb.WriteRune(r)
		}
	}
	out := strings.Trim(sb.String(), ". ")
	if len(out) > 96 {
		out = out[:96]
	}
	return out
}

// DownloadMessageResource downloads an image or file from a Lark message into destDir
// using a /tmp staging path accepted by lark-cli, enforcing a 15 MiB size limit and 0600 permissions.
func (c *CLIClient) DownloadMessageResource(ctx context.Context, asIdentity, messageID, fileKey, resType, destDir string) (string, error) {
	if !strings.HasPrefix(messageID, "om_") {
		return "", errors.New("无效的 message_id")
	}
	if !safeResourceKeyRe.MatchString(fileKey) {
		return "", errors.New("无效的附件 resource key")
	}
	identity := strings.TrimSpace(asIdentity)
	if identity != "user" && identity != "bot" {
		identity = "bot"
	}
	cliType := "file"
	if strings.EqualFold(resType, "image") {
		cliType = "image"
	}

	// lark-cli +messages-resources-download restricts --output to (cwd, /tmp, ~/files),
	// so stage inside a temp directory first, enforce size limit, then copy atomically into destDir.
	stageDir, err := os.MkdirTemp(stageTempRoot(), "pls-media-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stageDir)
	_ = os.Chmod(stageDir, 0o700)

	stageOut := filepath.Join(stageDir, fileKey)
	res, err := c.runJSON(ctx, "",
		"im", "+messages-resources-download",
		"--as", identity,
		"--message-id", messageID,
		"--file-key", fileKey,
		"--type", cliType,
		"--output", stageOut,
		"--json",
	)
	if err != nil {
		return "", fmt.Errorf("下载飞书附件失败: %w", err)
	}

	downloadedPath := locateDownloadedFile(stageDir, stageOut, res)
	if downloadedPath == "" {
		return "", errors.New("未找到已下载的附件文件")
	}
	fi, err := os.Stat(downloadedPath)
	if err != nil || fi.IsDir() {
		return "", errors.New("下载附件状态异常")
	}
	if fi.Size() > maxMediaBytes {
		return "", fmt.Errorf("附件体积超过 %d MiB 安全上限", maxMediaBytes>>20)
	}

	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return "", err
	}
	baseName := sanitizeFileName(filepath.Base(downloadedPath))
	if baseName == "" {
		baseName = fileKey
	}
	finalPath := filepath.Join(destDir, baseName)
	if err := copyFileAtomic0600(downloadedPath, finalPath, maxMediaBytes); err != nil {
		return "", err
	}
	return finalPath, nil
}

func locateDownloadedFile(stageDir, expected string, res map[string]any) string {
	for _, k := range []string{"path", "file_path", "output", "saved_path"} {
		if s, _ := res[k].(string); s != "" && isWithinStageDir(stageDir, s) {
			if _, err := os.Stat(s); err == nil {
				return s
			}
		}
		if data, ok := res["data"].(map[string]any); ok {
			if s, _ := data[k].(string); s != "" && isWithinStageDir(stageDir, s) {
				if _, err := os.Stat(s); err == nil {
					return s
				}
			}
		}
	}
	if isWithinStageDir(stageDir, expected) {
		if _, err := os.Stat(expected); err == nil {
			return expected
		}
	}
	entries, err := os.ReadDir(stageDir)
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				return filepath.Join(stageDir, e.Name())
			}
		}
	}
	return ""
}

func copyFileAtomic0600(src, dst string, maxBytes int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".media-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, io.LimitReader(in, maxBytes+1)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, dst)
}

// ExpandMessage fetches a message (including merge_forward sub-messages) via `lark-cli im +messages-mget`
// and formats a redacted plain-text summary bounded to 4000 runes.
func (c *CLIClient) ExpandMessage(ctx context.Context, asIdentity, messageID string) (string, error) {
	txt, _, err := c.ExpandMessageWithResources(ctx, asIdentity, messageID, "")
	return txt, err
}

// ExpandMessageWithResources fetches a message via `lark-cli im +messages-mget` (optionally downloading
// embedded images/files into destDir with 15 MiB cap and 0600 permissions) and returns redacted text + local paths.
func (c *CLIClient) ExpandMessageWithResources(ctx context.Context, asIdentity, messageID, destDir string) (string, []string, error) {
	if !strings.HasPrefix(messageID, "om_") {
		return "", nil, errors.New("无效的 message_id")
	}
	identity := strings.TrimSpace(asIdentity)
	if identity != "user" && identity != "bot" {
		identity = "bot"
	}
	args := []string{
		"im", "+messages-mget",
		"--as", identity,
		"--message-ids", messageID,
		"--no-reactions",
		"--json",
	}
	var stageDir string
	if destDir != "" {
		var err error
		stageDir, err = os.MkdirTemp(stageTempRoot(), "pls-mget-*")
		if err != nil {
			return "", nil, err
		}
		defer os.RemoveAll(stageDir)
		_ = os.Chmod(stageDir, 0o700)
		args = append(args, "--download-resources")
	}
	res, err := c.runJSONInDir(ctx, stageDir, "", args...)
	if err != nil {
		return "", nil, err
	}
	txt := FormatExpandedMget(res)
	var savedFiles []string
	if destDir != "" {
		savedFiles = copyMgetResources(res, stageDir, destDir)
	}
	return txt, savedFiles, nil
}

func copyMgetResources(res map[string]any, stageDir, destDir string) []string {
	data, _ := res["data"].(map[string]any)
	if data == nil {
		return nil
	}
	msgs, _ := data["messages"].([]any)
	var saved []string
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		resources, _ := m["resources"].([]any)
		for _, rr := range resources {
			rm, ok := rr.(map[string]any)
			if !ok {
				continue
			}
			srcPath, _ := rm["local_path"].(string)
			if srcPath == "" {
				continue
			}
			if !filepath.IsAbs(srcPath) && stageDir != "" {
				srcPath = filepath.Join(stageDir, srcPath)
			}
			// Guard against path traversal outside the ephemeral stageDir.
			if !isWithinStageDir(stageDir, srcPath) {
				continue
			}
			fi, err := os.Stat(srcPath)
			if err != nil || fi.IsDir() || fi.Size() > maxMediaBytes {
				continue
			}
			if err := os.MkdirAll(destDir, 0o700); err != nil {
				continue
			}
			base := sanitizeFileName(filepath.Base(srcPath))
			if base == "" {
				continue
			}
			dst := filepath.Join(destDir, base)
			if err := copyFileAtomic0600(srcPath, dst, maxMediaBytes); err == nil {
				saved = append(saved, dst)
			}
		}
	}
	return saved
}

// FormatExpandedMget extracts a readable, redacted summary from `lark-cli im +messages-mget --json` output.
func FormatExpandedMget(res map[string]any) string {
	data, _ := res["data"].(map[string]any)
	var list []any
	if data != nil {
		if ms, ok := data["messages"].([]any); ok {
			list = ms
		} else if items, ok := data["items"].([]any); ok {
			list = items
		}
	}
	if len(list) == 0 {
		if ms, ok := res["messages"].([]any); ok {
			list = ms
		}
	}
	var lines []string
	var walk func(items []any, depth int)
	walk = func(items []any, depth int) {
		if depth > 2 {
			return
		}
		for _, raw := range items {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			sender := ""
			if sObj, ok := m["sender"].(map[string]any); ok {
				if n, _ := sObj["name"].(string); n != "" {
					sender = n
				}
			}
			mt, _ := m["msg_type"].(string)
			content, _ := m["content"].(string)
			if bodyObj, ok := m["body"].(map[string]any); ok && content == "" {
				content, _ = bodyObj["content"].(string)
			}
			txt, _ := ParseMediaRefs(mt, content)
			txt = strings.TrimSpace(redact.Text(txt))
			if txt != "" && txt != "[合并转发消息]" {
				prefix := ""
				if sender != "" {
					prefix = sender + ": "
				}
				lines = append(lines, prefix+txt)
			}
			for _, subKey := range []string{"sub_messages", "children", "thread_replies", "items"} {
				if sub, ok := m[subKey].([]any); ok && len(sub) > 0 {
					walk(sub, depth+1)
				}
			}
		}
	}
	walk(list, 0)
	out := strings.TrimSpace(strings.Join(lines, "\n"))
	if r := []rune(out); len(r) > 4000 {
		out = string(r[:4000]) + "…"
	}
	return out
}

func stageTempRoot() string {
	// On Unix/macOS prefer /tmp when writable because lark-cli allows /tmp explicitly;
	// on Windows (or containers lacking /tmp) cleanly fall back to os.TempDir().
	if fi, err := os.Stat("/tmp"); err == nil && fi.IsDir() {
		return "/tmp"
	}
	return os.TempDir()
}

func isWithinStageDir(stageDir, candidate string) bool {
	if strings.TrimSpace(stageDir) == "" || strings.TrimSpace(candidate) == "" {
		return false
	}
	absStage, err1 := filepath.Abs(stageDir)
	absCand, err2 := filepath.Abs(candidate)
	if err1 != nil || err2 != nil {
		return false
	}
	if realStage, err := filepath.EvalSymlinks(absStage); err == nil {
		absStage = realStage
	}
	if realCand, err := filepath.EvalSymlinks(absCand); err == nil {
		absCand = realCand
	}
	rel, err := filepath.Rel(absStage, absCand)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}
