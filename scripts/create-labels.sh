#!/usr/bin/env bash
# 为 github.com/wuxujun/ai-agent 创建 Orca Bot 工作流所需的标签
# 依赖：GitHub CLI（gh），并已执行 gh auth login
# 用法：bash create-labels.sh [owner/repo]
# 可重复执行：标签已存在时会更新颜色和描述（--force），不会报错。

set -euo pipefail

REPO="${1:-wuxujun/ai-agent}"

if ! command -v gh >/dev/null 2>&1; then
  echo "未找到 gh，请先安装 GitHub CLI：https://cli.github.com/" >&2
  exit 1
fi

if ! gh auth status >/dev/null 2>&1; then
  echo "gh 尚未登录，请先运行：gh auth login" >&2
  exit 1
fi

# 格式：名称|颜色|描述
LABELS=(
  "ready|0E8A16|需求已拆解完成，等待 dispatcher 分配"
  "high-risk|B60205|涉及 auth、审批加密、policy、租户隔离、config.yaml 或 teams.yaml，合并前需人工确认"
  "ready-to-merge|5319E7|reviewer 和 tester 均已通过，等待人工合并"
  "feature|1D76DB|新功能"
  "bug|D73A4A|缺陷修复"
  "refactor|FBCA04|重构，不改变行为"
  "test|C5DEF5|测试相关"
  "docs|0075CA|文档相关"
)

echo "目标仓库：$REPO"
for entry in "${LABELS[@]}"; do
  IFS='|' read -r name color desc <<< "$entry"
  gh label create "$name" --repo "$REPO" --color "$color" --description "$desc" --force
  echo "  ✓ $name"
done

echo "完成。当前标签："
gh label list --repo "$REPO" --limit 100
