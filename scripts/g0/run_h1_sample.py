#!/usr/bin/env python3
"""
G0 H1 单样本一键盲审脚本（只读原仓库，自动导出 diff、调用异构只读 Reviewer 并运行结构与行号校验）。

用法示例：
  python3 /Users/gz/Downloads/1/g0-h1-kit/run_h1_sample.py \
    --sample S01 \
    --repo /path/to/your/repo \
    --base <base-commit> \
    --target <target-commit> \
    --reviewer claude \
    --goal "修复订单状态并发更新问题"

  # 如果想用 Codex 做只读 Reviewer：
  python3 /Users/gz/Downloads/1/g0-h1-kit/run_h1_sample.py \
    --sample S02 \
    --repo /path/to/your/repo \
    --base HEAD~1 \
    --target HEAD \
    --reviewer codex \
    --goal "新增导出 CSV 接口" \
    --handoff /path/to/brief.md
"""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import subprocess
import sys
import time
from pathlib import Path

KIT_DIR = Path(__file__).resolve().parent
VALIDATE_SCRIPT = KIT_DIR / "validate_findings.py"
RUNS_ROOT = Path.home() / ".agent-runs" / "g0-h1"


def run_cmd(cmd: list[str], cwd: Path | None = None, input_text: str | None = None) -> subprocess.CompletedProcess:
    return subprocess.run(
        cmd,
        cwd=str(cwd) if cwd else None,
        input=input_text,
        capture_output=True,
        text=True,
    )


def extract_json_block(raw: str) -> str:
    raw = raw.strip()
    fence = re.search(r"```(?:json)?\s*(\{.*\})\s*```", raw, re.DOTALL)
    if fence:
        return fence.group(1).strip()
    first = raw.find("{")
    last = raw.rfind("}")
    if first != -1 and last != -1 and last > first:
        return raw[first : last + 1]
    return raw


def build_prompt(goal: str, handoff: str, target_sha: str, diff_text: str) -> str:
    return f"""你是一名独立的高级软件工程师，正在对一次代码变更进行**盲审（Independent Code Review）**。你没有参与实现，目标是找出真正会导致故障、回归、数据损坏、边界错误或契约破坏的缺陷，而不是给风格提建议。

## 评审输入

### 1. 任务目标与有效约束
{goal}

### 2. 变更摘要（Handoff，仅供参考，不作为已验证事实）
{handoff}

### 3. 目标快照与代码变更
- **目标 Checkpoint SHA**：`{target_sha}`
```diff
{diff_text}
```

## 评审规则（必须严格遵守）

1. **证据优先**：每一条问题都必须定位到具体文件路径和行号，并给出明确的代码依据或触发路径。无法在给定代码中找到依据的猜测，不要作为 `CRITICAL` 或 `HIGH` 输出。
2. **禁止凑数**：如果没有发现真实缺陷，保留完整报告对象并将 findings 字段设为 `[]`，不要为了显得专业而编造风格建议或过度设计意见。
3. **严重度定义**：
   - `CRITICAL`：数据损坏、安全越权、崩溃、死锁、核心业务完全错误。
   - `HIGH`：边界条件错误、破坏现有接口/契约、重要回归、错误吞没导致静默失败。
   - `MEDIUM`：非主路径缺陷、状态不一致风险、明显的资源泄漏或可维护性隐患。
   - `LOW`：局部清晰度或轻微优化（不阻塞交付）。
4. **只输出合法 JSON**：不要在 JSON 之外输出任何寒暄、解释或总结文字。

## 输出格式（严格匹配 v1.2 Schema）

```json
{{
  "reviewer_model": "填写你当前实际使用的模型名称",
  "checkpoint_sha": "{target_sha}",
  "summary": "一句话概括本次变更的整体风险评估",
  "findings": [
    {{
      "id": "F-001",
      "severity": "CRITICAL | HIGH | MEDIUM | LOW",
      "location": {{
        "file": "相对仓库根目录的文件路径",
        "line": 42
      }},
      "claim": "一句话说清具体是什么缺陷、在什么条件下触发",
      "evidence": "引用的关键代码片段或明确的逻辑推导路径",
      "suggestion": "最小可行的修复建议",
      "status": "OPEN"
    }}
  ]
}}
```
"""


def main() -> int:
    parser = argparse.ArgumentParser(description="G0 H1 单样本一键只读盲审脚本")
    parser.add_argument("--sample", required=True, help="样本编号，例如 S01")
    parser.add_argument("--repo", required=True, help="原仓库路径（全程只读不改）")
    parser.add_argument("--base", required=True, help="基线 commit")
    parser.add_argument("--target", required=True, help="待评审目标 commit（注意不含后续修复提交）")
    parser.add_argument("--reviewer", required=True, choices=["codex", "claude"], help="只读 Reviewer CLI")
    parser.add_argument("--goal", required=True, help="任务目标与约束简述")
    parser.add_argument("--handoff", help="可选：handoff 说明文件路径（不填则使用默认简述）")
    parser.add_argument("--model", help="可选：显式传给 CLI 的 --model 参数")
    args = parser.parse_args()

    orig_repo = Path(args.repo).expanduser().resolve()
    if not (orig_repo / ".git").exists():
        print(f"[ERROR] 无效的 Git 仓库: {orig_repo}", file=sys.stderr)
        return 2

    # 1. 解析精确基线与目标 SHA（只读原仓）
    r_base = run_cmd(["git", "rev-parse", args.base], cwd=orig_repo)
    r_target = run_cmd(["git", "rev-parse", args.target], cwd=orig_repo)
    if r_base.returncode != 0 or r_target.returncode != 0:
        print(f"[ERROR] 无法解析 commit: base={args.base}, target={args.target}", file=sys.stderr)
        return 2
    base_sha = r_base.stdout.strip()
    target_sha = r_target.stdout.strip()

    # 2. 准备独立运行目录（严格在 ~/.agent-runs/g0-h1/<sample>，不在 /tmp 也不在原仓内）
    sample_dir = RUNS_ROOT / args.sample
    if sample_dir.exists():
        shutil.rmtree(sample_dir)
    sample_dir.mkdir(parents=True, exist_ok=True)
    iso_repo = sample_dir / "repo"

    # 建立无硬链接只读参考副本用于行号校验与只读审阅
    clone_res = run_cmd(["git", "clone", "--local", "--no-hardlinks", str(orig_repo), str(iso_repo)])
    if clone_res.returncode != 0:
        print(f"[ERROR] git clone 失败: {clone_res.stderr}", file=sys.stderr)
        return 1
    run_cmd(["git", "checkout", target_sha], cwd=iso_repo)
    run_cmd(["git", "remote", "remove", "origin"], cwd=iso_repo)

    # 记录审前快照哈希（用于事后防篡改核对）
    pre_status = run_cmd(["git", "status", "--porcelain"], cwd=iso_repo).stdout

    # 3. 导出精确 diff 并生成 Prompt
    diff_res = run_cmd(["git", "diff", "--binary", f"{base_sha}..{target_sha}"], cwd=iso_repo)
    if diff_res.returncode != 0:
        print(f"[ERROR] 导出 diff 失败: {diff_res.stderr}", file=sys.stderr)
        return 1
    diff_text = diff_res.stdout
    (sample_dir / "change.diff").write_text(diff_text, encoding="utf-8")

    handoff_text = "（无额外 Handoff，请直接结合目标与 diff 独立评审）"
    if args.handoff:
        handoff_text = Path(args.handoff).expanduser().read_text(encoding="utf-8").strip()

    prompt = build_prompt(args.goal, handoff_text, target_sha, diff_text)
    (sample_dir / "prompt.md").write_text(prompt, encoding="utf-8")

    # 4. 调用只读 Reviewer
    findings_path = sample_dir / "findings.json"
    raw_log_path = sample_dir / "reviewer-raw.log"
    t0 = time.time()
    usage_info: dict = {"billing_mode": "unknown"}

    if args.reviewer == "codex":
        cmd = ["codex", "exec", "-s", "read-only", "-o", str(findings_path)]
        if args.model:
            cmd.extend(["-m", args.model])
        cmd.append("-")
        res = run_cmd(cmd, cwd=iso_repo, input_text=prompt)
        raw_log_path.write_text(res.stdout + "\n--- STDERR ---\n" + res.stderr, encoding="utf-8")
        if findings_path.is_file():
            cleaned = extract_json_block(findings_path.read_text(encoding="utf-8"))
            findings_path.write_text(cleaned, encoding="utf-8")
        m_tok = re.search(r"tokens used\s*\n\s*([0-9,]+)", res.stdout + "\n" + res.stderr)
        if m_tok:
            usage_info = {"tokens_used": m_tok.group(1), "billing_mode": "codex_cli_reported"}
    else:
        cmd = [
            "claude",
            "-p",
            prompt,
            "--disallowedTools",
            "Edit,Write,Bash",
            "--output-format",
            "json",
        ]
        if args.model:
            cmd.extend(["--model", args.model])
        res = run_cmd(cmd, cwd=iso_repo)
        raw_log_path.write_text(res.stdout + "\n--- STDERR ---\n" + res.stderr, encoding="utf-8")
        # 从 claude --output-format json 提取 result 文本与用量
        extracted_text = res.stdout
        for line in reversed(res.stdout.splitlines()):
            line = line.strip()
            if line.startswith("{") and line.endswith("}"):
                try:
                    envelope = json.loads(line)
                    if "result" in envelope and isinstance(envelope["result"], str):
                        extracted_text = envelope["result"]
                    usage_info = {
                        "total_cost_usd": envelope.get("total_cost_usd"),
                        "usage": envelope.get("usage"),
                        "billing_mode": "claude_cli_reported",
                    }
                    break
                except json.JSONDecodeError:
                    continue
        cleaned = extract_json_block(extracted_text)
        findings_path.write_text(cleaned, encoding="utf-8")

    wall_sec = round(time.time() - t0, 2)

    # 5. Reviewer 审后防篡改核对
    post_status = run_cmd(["git", "status", "--porcelain"], cwd=iso_repo).stdout
    tampered = pre_status != post_status

    # 6. 运行 validate_findings.py 校验结构与源码行号
    val_res = run_cmd([sys.executable, str(VALIDATE_SCRIPT), str(findings_path), "--repo", str(iso_repo)])

    meta = {
        "sample": args.sample,
        "orig_repo": str(orig_repo),
        "base_sha": base_sha,
        "target_sha": target_sha,
        "reviewer_cli": args.reviewer,
        "cli_exit_code": res.returncode,
        "wall_seconds": wall_sec,
        "reviewer_tampered": tampered,
        "validation_passed": val_res.returncode == 0,
        "usage": usage_info,
    }
    (sample_dir / "meta.json").write_text(json.dumps(meta, ensure_ascii=False, indent=2), encoding="utf-8")

    print(f"=== H1 Sample {args.sample} ({args.reviewer}) ===")
    print(f"Target SHA : {target_sha}")
    print(f"Wall Time  : {wall_sec}s | CLI Exit: {res.returncode} | Tampered: {tampered}")
    print(f"Output Dir : {sample_dir}")
    print("--- Validation ---")
    print(val_res.stdout.strip())
    if val_res.stderr.strip():
        print(val_res.stderr.strip(), file=sys.stderr)

    if tampered:
        print("[FAIL] 检测到 Reviewer 修改了工作区，本轮评审无效！", file=sys.stderr)
        return 1
    return val_res.returncode


if __name__ == "__main__":
    raise SystemExit(main())
