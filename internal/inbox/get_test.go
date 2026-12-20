package inbox

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestGet(t *testing.T) {
	for _, mode := range []string{"burst", "old", "manual", "uncertain", "disabled", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("STUDIO_INBOX_GET", "")
			m, dir := fixture(t)
			now := time.Now()
			if mode != "disabled" {
				m.getSince = now.Add(-time.Second)
				m.data.GetHandled = map[string]time.Time{}
			}
			stamp := now
			if mode == "old" {
				stamp = now.Add(-2 * time.Second)
			}
			t.Setenv("TEST_STAMP", strconv.FormatInt(stamp.UnixMilli(), 10))
			t.Setenv("TEST_LIST", `{"identity":"user","data":{"items":[],"has_more":false}}`)
			if mode == "manual" {
				t.Setenv("TEST_LIST", `{"identity":"user","data":{"items":[{"operator":{"operator_id":"ou_owner"}}],"has_more":false}}`)
			}
			if mode == "uncertain" {
				t.Setenv("TEST_LIST", "{}")
			}
			if mode == "timeout" {
				if err := os.WriteFile(dir+"/fail", nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			const msg = `{"chat_id":"oc_chat","chat_type":"p2p","message_id":"om_one","sender":{"id":"ou_other","sender_type":"user"},"msg_type":"text"}`
			msgs := []string{msg, msg, strings.Replace(msg, "om_one", "om_two", 1)}
			for i, change := range [][2]string{{"ou_other", "ou_owner"}, {"p2p", "group"}, {`"user"`, `"app"`}, {`"text"`, `"system"`}, {`"msg_type"`, `"deleted":true,"msg_type"`}, {`"sender_type"`, `"is_agent":true,"sender_type"`}} {
				msgs = append(msgs, strings.Replace(strings.Replace(msg, change[0], change[1], 1), "om_one", "om_skip"+strconv.Itoa(i), 1))
			}
			page := `{"identity":"user","data":{"messages":[` + strings.Join(msgs, ",") + `]}}`
			if err := os.WriteFile(dir+"/page", []byte(page), 0600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := m.scan(t.Context(), now.Add(2*time.Minute)); err != nil {
					t.Fatal(err)
				}
			}
			writes, _ := os.ReadFile(dir + "/gets")
			if mode == "burst" || mode == "timeout" {
				if strings.Count(string(writes), "om_one") != 1 || strings.Count(string(writes), "om_two") != 1 || strings.Count(string(writes), "\n") != 2 {
					t.Fatalf("wrong reactions %s", writes)
				}
			} else if len(writes) > 0 {
				t.Fatalf("unexpected reaction %s", writes)
			}
			if _, err := os.Stat(dir + "/sent"); !os.IsNotExist(err) {
				t.Fatal("unexpected text reply")
			}
		})
	}
}
