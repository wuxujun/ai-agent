#!/usr/bin/env bash
# 为 github.com/wuxujun/ai-agent 的 main 分支创建保护规则（GitHub Rulesets）
# 依赖：GitHub CLI（gh），已执行 gh auth login，且账号对仓库有 admin 权限
# 用法：bash protect-main.sh [owner/repo]
# 可重复执行：同名规则已存在时会更新，而不是重复创建。

set -euo pipefail

REPO="${1:-wuxujun/ai-agent}"
NAME="protect-main"

command -v gh >/dev/null 2>&1 || { echo "未找到 gh，请先安装 GitHub CLI" >&2; exit 1; }
gh auth status >/dev/null 2>&1 || { echo "gh 尚未登录，请先运行：gh auth login" >&2; exit 1; }

# 必须通过的检查：名称要和 CI 里每个 job 的 name 完全一致。
# nightly-race-all 只在定时/手动运行，不能设为必选，否则 PR 永远无法合并。
read -r -d '' PAYLOAD <<'JSON' || true
{
  "name": "protect-main",
  "target": "branch",
  "enforcement": "active",
  "conditions": {
    "ref_name": { "include": ["~DEFAULT_BRANCH"], "exclude": [] }
  },
  "bypass_actors": [
    { "actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "pull_request" }
  ],
  "rules": [
    { "type": "deletion" },
    { "type": "non_fast_forward" },
    {
      "type": "pull_request",
      "parameters": {
        "required_approving_review_count": 0,
        "dismiss_stale_reviews_on_push": true,
        "require_code_owner_review": false,
        "require_last_push_approval": false,
        "required_review_thread_resolution": true,
        "allowed_merge_methods": ["squash", "merge"]
      }
    },
    {
      "type": "required_status_checks",
      "parameters": {
        "strict_required_status_checks_policy": true,
        "do_not_enforce_on_create": false,
        "required_status_checks": [
          { "context": "Format and static analysis" },
          { "context": "Unit tests" },
          { "context": "Race tests" },
          { "context": "Compose validation and secret scan" },
          { "context": "Console browser regressions (chromium)" },
          { "context": "Console browser regressions (firefox)" },
          { "context": "Console browser regressions (webkit)" },
          { "context": "Go vulnerability reachability scan" },
          { "context": "PostgreSQL, pgvector, and Redis integration" }
        ]
      }
    }
  ]
}
JSON

existing_id="$(gh api "repos/$REPO/rulesets" --jq ".[] | select(.name == \"$NAME\") | .id" || true)"

if [ -n "$existing_id" ]; then
  echo "更新已有规则 #$existing_id ..."
  echo "$PAYLOAD" | gh api -X PUT "repos/$REPO/rulesets/$existing_id" --input - >/dev/null
else
  echo "创建新规则 ..."
  echo "$PAYLOAD" | gh api -X POST "repos/$REPO/rulesets" --input - >/dev/null
fi

echo "完成。在 GitHub 上查看：https://github.com/$REPO/settings/rules"
