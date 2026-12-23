package lark

import (
	"strings"
	"testing"
)

func TestParseMediaRefsCoversAllTypes(t *testing.T) {
	txt, refs := ParseMediaRefs("image", `{"image_key":"img_v3_02abc_12345"}`)
	if txt != "[图片]" || len(refs) != 1 || refs[0].Kind != "image" || refs[0].Key != "img_v3_02abc_12345" {
		t.Fatalf("unexpected image parse: txt=%q refs=%+v", txt, refs)
	}

	txt, refs = ParseMediaRefs("file", `{"file_key":"file_v3_xyz98765","file_name":"../../etc/report?.xlsx"}`)
	if len(refs) != 1 || refs[0].Kind != "file" || strings.Contains(refs[0].Name, "..") || strings.Contains(refs[0].Name, "/") {
		t.Fatalf("file filename must be sanitized: txt=%q refs=%+v", txt, refs)
	}

	postJSON := `{"zh_cn":{"title":"线上报错","content":[[{"tag":"text","text":"接口 500 截图如下："}],[{"tag":"img","image_key":"img_v3_post_999999"}]]}}`
	txt, refs = ParseMediaRefs("post", postJSON)
	if !strings.Contains(txt, "线上报错") || !strings.Contains(txt, "接口 500") || len(refs) != 1 || refs[0].Key != "img_v3_post_999999" {
		t.Fatalf("unexpected post parse: txt=%q refs=%+v", txt, refs)
	}

	txt, refs = ParseMediaRefs("merge_forward", `{}`)
	if txt != "[合并转发消息]" || len(refs) != 1 || refs[0].Kind != "merge_forward" {
		t.Fatalf("unexpected merge_forward parse: txt=%q refs=%+v", txt, refs)
	}

	// Non-JSON formatted fallback (e.g., lark-cli formatted string)
	_, refs = ParseMediaRefs("image", "image_key=img_v3_fallback_888888")
	if len(refs) != 1 || refs[0].Key != "img_v3_fallback_888888" {
		t.Fatalf("unexpected fallback parse: %+v", refs)
	}
}

func TestStripSimpleHTMLParagraphs(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"single paragraph", "<p>国强发消息来了</p>", "国强发消息来了"},
		{"multi paragraph", "<p>第一行</p><p>第二行</p>", "第一行\n第二行"},
		{"paragraph with br and entities", "<p>A &amp; B<br/>C &lt; D&nbsp;ok</p>", "A & B\nC < D ok"},
		{"inline html in prose untouched", "把模板里的 <p>hello</p> 改成 div", "把模板里的 <p>hello</p> 改成 div"},
		{"xml marker untouched", "<forwarded_messages>\n内容\n</forwarded_messages>", "<forwarded_messages>\n内容\n</forwarded_messages>"},
		{"plain text untouched", "普通文本 a < b && c > d", "普通文本 a < b && c > d"},
	}
	for _, tc := range cases {
		if got := StripSimpleHTMLParagraphs(tc.in); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	// Verify ParseMediaRefs applies paragraph stripping to both raw and JSON text payloads.
	if txt, _ := ParseMediaRefs("text", `{"text":"<p>国强发消息来了</p>"}`); txt != "国强发消息来了" {
		t.Fatalf("JSON text parse did not strip <p>: got %q", txt)
	}
	if txt, _ := ParseMediaRefs("text", `<p>孝梦发消息来了，你跟一下</p>`); txt != "孝梦发消息来了，你跟一下" {
		t.Fatalf("raw text parse did not strip <p>: got %q", txt)
	}
}

func TestFormatExpandedMgetRedactsAndFlattens(t *testing.T) {
	payload := map[string]any{
		"data": map[string]any{
			"messages": []any{
				map[string]any{
					"msg_type": "merge_forward",
					"content":  "{}",
					"sub_messages": []any{
						map[string]any{
							"sender":   map[string]any{"name": "Alice"},
							"msg_type": "text",
							"content":  `{"text":"支付回调超时，日志里带了 ghp_123456789012345678901234567890123456"}`,
						},
						map[string]any{
							"sender":   map[string]any{"name": "Bob"},
							"msg_type": "text",
							"content":  `{"text":"已确认是下游网关限流"}`,
						},
					},
				},
			},
		},
	}
	got := FormatExpandedMget(payload)
	if !strings.Contains(got, "Alice:") || !strings.Contains(got, "Bob: 已确认是下游网关限流") {
		t.Fatalf("expected flattened sub_messages, got: %q", got)
	}
	if strings.Contains(got, "ghp_123456") {
		t.Fatalf("secret leaked in FormatExpandedMget: %q", got)
	}
}
