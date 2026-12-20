#!/usr/bin/env bash
# Example read-only External Evidence Hook for Persona Lark Studio Inbox
# Install to: ~/.persona-lark-studio/hooks/evidence (chmod 0700)
# Or set:     STUDIO_INBOX_EVIDENCE_HOOK=/path/to/your/evidence-hook
#
# Contract:
#   stdin  -> {"history": [{"message_id":"...", "content":"...", "sender":{...}}, ...]}
#   stdout -> {"reply": "optional rule-based fact summary", "evidence": "owner-only verification note", "verified": true, "direct": false}
#
# Security rules:
#   - Strictly READ-ONLY (never trigger deployments, DB writes, or outbound messages).
#   - Never echo secrets, tokens, or raw private credentials to stdout.

set -euo pipefail
payload="$(cat)"

python3 -c '
import json, re, sys

data = json.loads(sys.argv[1]) if sys.argv[1].strip() else {}
history = data.get("history") or []
if not history:
    print(json.dumps({}))
    sys.exit(0)

latest = (history[0].get("content") or "").strip()

# Example: match a generic issue key like PROJ-123 and return read-only evidence.
m = re.search(r"\b([A-Z]{2,8}-\d{1,6})\b", latest)
if m:
    issue_id = m.group(1)
    print(json.dumps({
        "reply": f"{issue_id} 当前正在跟踪中，具体提测与发布时间需核对最新看板状态。",
        "evidence": f"外置只读取证示例 · 识别到单号 {issue_id}（请替换为你自己的 Jira / GitHub / 内部工单只读查询）",
        "verified": True,
        "direct": False
    }, ensure_ascii=False))
else:
    print(json.dumps({}))
' "$payload"
