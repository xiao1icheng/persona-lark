// Author: xiaolicheng
package redact

import (
	"strings"
	"testing"
)

func TestText_RedactsAllSensitivePatterns(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		secret string
	}{
		{"yunxiao_pat", "yunxiao pat: pt-ABCDEF1234567890abcdef123456", "pt-ABCDEF1234567890abcdef123456"},
		{"persona_web_token", "url http://127.0.0.1:18660/#token=jd_SuperSecretWebToken1234567890", "jd_SuperSecretWebToken1234567890"},
		{"persona_standalone_jd", "token jd_StandaloneToken9876543210", "jd_StandaloneToken9876543210"},
		{"lark_union_id", "union_id: on_0123456789abcdef0123456789abcdef", "on_0123456789abcdef0123456789abcdef"},
		{"studio_token_header", "header x-studio-token: 9f8e7d6c5b4a32109f8e7d6c5b4a3210", "9f8e7d6c5b4a32109f8e7d6c5b4a3210"},
		{"pg_dsn", "postgres://admin:SuperPass999@127.0.0.1:5432/persona", "SuperPass999"},
		{"bearer", "Authorization: Bearer VerySecretBearer123456", "VerySecretBearer123456"},
		{"openai_sk", "key sk-proj-ABCDEFGHIJKLMNOPQRSTUVWXYZ123456", "sk-proj-ABCDEFGHIJKLMNOPQRSTUVWXYZ123456"},
		{"pem", "-----BEGIN PRIVATE KEY-----\nMIIEvAIBADANBgkqhkiG9w0BAQEF\n-----END PRIVATE KEY-----", "MIIEvAIBADANBgkqhkiG9w0BAQEF"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Text(tc.input)
			if strings.Contains(got, tc.secret) {
				t.Fatalf("secret %q leaked in redacted output: %q", tc.secret, got)
			}
		})
	}
}

func TestSanitizeExternalAndMaskTail(t *testing.T) {
	in := "Authorization: Bearer TopSecret999999 and pt-0123456789abcdef012345"
	out, n := SanitizeExternal(in)
	if n < 2 || strings.Contains(out, "TopSecret999999") || strings.Contains(out, "pt-0123456789") {
		t.Fatalf("SanitizeExternal missed secrets: count=%d out=%q", n, out)
	}
	if MaskTail("") != "" || MaskTail("short") != "******" || MaskTail("abcdef1234") != "••••1234" {
		t.Fatalf("unexpected MaskTail behavior")
	}
}
