package inbox

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSimpleAuto(t *testing.T) {
	for _, mode := range []string{"thanks", "hi", "disabled", "pending", "recent", "quoted", "edited", "old", "future", "mixed", "timeout", "cooldown", "production", "money", "commitment"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("STUDIO_INBOX_SIMPLE", "")
			m, dir := fixture(t)
			delete(m.data.Drafts, "om_in")
			if err := os.Remove(dir + "/card"); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			m.simpleSince = now.Add(-time.Minute)
			stamp := now
			body := "谢谢！"
			extra := ""
			prev := ""
			switch mode {
			case "disabled":
				m.simpleSince = time.Time{}
			case "pending":
				m.data.Drafts["om_old"] = Draft{Status: "pending", Chat: "oc_chat", Created: now, Evidence: "previous"}
			case "cooldown":
				m.data.Drafts["om_old"] = Draft{Status: "已自动回复", Chat: "oc_chat", Created: now}
			case "recent":
				prev = `,{"message_id":"om_old","chat_id":"oc_chat","create_time":"2026-12-20 17:00","msg_type":"text","sender":{"id":"ou_other","sender_type":"user"},"content":"改一下线上配置"}`
			case "quoted":
				extra = `"reply_to":"om_old",`
			case "edited":
				extra = `"updated":true,`
			case "old":
				stamp = now.Add(-3 * time.Minute)
			case "future":
				stamp = now.Add(time.Minute)
			case "hi":
				body = "Hi!"
			case "mixed":
				body = "你好，帮忙看下"
			case "production":
				body = "谢谢，直接改线上配置吧"
			case "money":
				body = "谢谢，退款了么"
			case "commitment":
				body = "好的"
			case "timeout":
				if err := os.WriteFile(dir+"/fail", nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("TEST_STAMP", strconv.FormatInt(stamp.UnixMilli(), 10))
			page := `{"identity":"user","data":{"messages":[{` + extra + `"chat_id":"oc_chat","chat_type":"p2p","message_id":"om_in","create_time":"2026-12-20 17:01","sender":{"id":"ou_other","sender_type":"user"},"msg_type":"text","content":"` + body + `"}` + prev + `]}}`
			if err := os.WriteFile(dir+"/page", []byte(page), 0600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := m.scan(t.Context(), now.Add(2*time.Minute)); err != nil {
					t.Fatal(err)
				}
			}
			got, _ := os.ReadFile(dir + "/sent")
			d := m.data.Drafts["om_in"]
			if mode == "thanks" || mode == "hi" || mode == "timeout" {
				if string(got) != courtesy(body) || d.Card != "" || mode == "timeout" && !strings.Contains(d.Status, "未知") || mode != "timeout" && d.Status != "已自动回复" {
					t.Fatal(string(got), d)
				}
			} else if len(got) > 0 || d.Card == "" || d.Status != "pending" {
				t.Fatal(string(got), d)
			}
		})
	}
}
