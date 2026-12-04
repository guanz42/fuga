#!/usr/bin/env python3
"""
G0 H1 最小校验脚本（对齐 PRD v1.2 冻结 Schema）：
校验 Reviewer 产出的 findings.json 结构、目标版本、必填证据字段与文件行号引用。

用法：
  python3 validate_findings.py findings.json
  python3 validate_findings.py findings.json --repo /path/to/isolated-repo
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

VALID_SEVERITIES = {"CRITICAL", "HIGH", "MEDIUM", "LOW"}
VALID_STATUSES = {"OPEN", "FIXED", "REJECTED", "IGNORED"}
REASON_REQUIRED_STATUSES = {"REJECTED", "IGNORED"}
BLOCKING_SEVERITIES = {"CRITICAL", "HIGH"}
REQUIRED_FIELDS = ("id", "severity", "location", "claim", "evidence", "suggestion", "status")


def extract_json_text(raw: str) -> str:
    raw = raw.strip()
    fence = re.search(r"```(?:json)?\s*(\{.*\}|\[.*\])\s*```", raw, re.DOTALL)
    if fence:
        return fence.group(1).strip()
    return raw


def check_file_citation(repo_root: Path, rel_path: str, line_no: int) -> str | None:
    target = (repo_root / rel_path).resolve()
    try:
        target.relative_to(repo_root.resolve())
    except ValueError:
        return f"文件路径越出仓库根目录: {rel_path}"
    if not target.is_file():
        return f"文件不存在: {rel_path}"
    try:
        total_lines = len(target.read_text(encoding="utf-8", errors="replace").splitlines())
    except OSError as exc:
        return f"无法读取文件 {rel_path}: {exc}"
    if line_no < 1 or line_no > max(total_lines, 1):
        return f"行号越界: {rel_path}:{line_no}（文件共 {total_lines} 行）"
    return None


def validate(data: object, repo_root: Path | None) -> tuple[list[str], dict]:
    errors: list[str] = []
    if not isinstance(data, dict):
        return ["顶层必须是 JSON 对象（包含 reviewer_model, checkpoint_sha/design_hash, findings）"], {}

    reviewer_model = data.get("reviewer_model")
    if not isinstance(reviewer_model, str) or not reviewer_model.strip():
        errors.append("缺少有效的 reviewer_model 字段（无法核对异构模型身份）")

    target_ref = data.get("checkpoint_sha") or data.get("design_hash")
    if not isinstance(target_ref, str) or not target_ref.strip():
        errors.append("缺少有效的目标版本标识（checkpoint_sha 或 design_hash）")

    findings = data.get("findings")
    if not isinstance(findings, list):
        return errors + ["findings 字段必须是数组"], {}

    counts = {s: 0 for s in ("CRITICAL", "HIGH", "MEDIUM", "LOW")}
    blocking_open = 0
    seen_ids: set[str] = set()

    for idx, item in enumerate(findings, start=1):
        prefix = f"findings[{idx}]"
        if not isinstance(item, dict):
            errors.append(f"{prefix}: 必须是对象")
            continue

        for field in REQUIRED_FIELDS:
            if field not in item:
                errors.append(f"{prefix}: 缺少必填字段 '{field}'")

        fid = item.get("id")
        if isinstance(fid, str) and fid.strip():
            if fid in seen_ids:
                errors.append(f"{prefix}: 重复的 id '{fid}'")
            seen_ids.add(fid)
        else:
            errors.append(f"{prefix}: id 必须为非空字符串")

        sev = item.get("severity")
        if sev not in VALID_SEVERITIES:
            errors.append(f"{prefix}: severity '{sev}' 非法，允许值: {sorted(VALID_SEVERITIES)}")
        else:
            counts[sev] += 1

        status = item.get("status")
        if status not in VALID_STATUSES:
            errors.append(f"{prefix}: status '{status}' 非法，允许值: {sorted(VALID_STATUSES)}")
        elif status in REASON_REQUIRED_STATUSES:
            reason = item.get("reason")
            if not isinstance(reason, str) or not reason.strip():
                errors.append(f"{prefix}: status 为 {status} 时必须填写非空 'reason'")

        if sev in BLOCKING_SEVERITIES and status == "OPEN":
            blocking_open += 1

        for text_field in ("claim", "evidence", "suggestion"):
            val = item.get(text_field)
            if not isinstance(val, str) or not val.strip():
                errors.append(f"{prefix}: '{text_field}' 必须为非空字符串")

        loc = item.get("location")
        if not isinstance(loc, dict):
            errors.append(f"{prefix}: 'location' 必须是对象（包含 file 与 line/section）")
        else:
            rel_file = loc.get("file")
            line_no = loc.get("line")
            if not isinstance(rel_file, str) or not rel_file.strip():
                errors.append(f"{prefix}: 'location.file' 必须为非空字符串")
            if "checkpoint_sha" in data:
                if not isinstance(line_no, int) or isinstance(line_no, bool) or line_no < 1:
                    errors.append(f"{prefix}: 代码评审中 'location.line' 必须是 >= 1 的整数")
                elif repo_root is not None and isinstance(rel_file, str) and rel_file.strip():
                    cite_err = check_file_citation(repo_root, rel_file.strip(), line_no)
                    if cite_err:
                        errors.append(f"{prefix} ({fid}): {cite_err}")

    stats = {
        "reviewer_model": reviewer_model,
        "target_ref": target_ref,
        "total": len(findings),
        "counts": counts,
        "blocking_open": blocking_open,
    }
    return errors, stats


def main() -> int:
    parser = argparse.ArgumentParser(description="校验 findings.json / design-review.json 结构与证据")
    parser.add_argument("findings_file", help="评审报告 JSON 文件路径")
    parser.add_argument("--repo", help="可选：目标仓库根目录，用于校验 location.file 与 location.line")
    args = parser.parse_args()

    path = Path(args.findings_file)
    if not path.is_file():
        print(f"[ERROR] 找不到文件: {path}", file=sys.stderr)
        return 2

    raw = path.read_text(encoding="utf-8")
    try:
        data = json.loads(extract_json_text(raw))
    except json.JSONDecodeError as exc:
        print(f"[ERROR] JSON 解析失败: {exc}", file=sys.stderr)
        return 1

    repo_root = Path(args.repo) if args.repo else None
    if repo_root is not None and not repo_root.is_dir():
        print(f"[ERROR] 指定的仓库目录不存在: {repo_root}", file=sys.stderr)
        return 2

    errors, stats = validate(data, repo_root)

    if stats:
        c = stats["counts"]
        print(
            f"Reviewer: {stats['reviewer_model']} | Target: {stats['target_ref']} | "
            f"Total: {stats['total']} "
            f"(CRITICAL={c['CRITICAL']}, HIGH={c['HIGH']}, MEDIUM={c['MEDIUM']}, LOW={c['LOW']}) | "
            f"Open Blocking: {stats['blocking_open']}"
        )

    if errors:
        print(f"\n[FAIL] 发现 {len(errors)} 项校验错误：")
        for err in errors:
            print(f"  - {err}")
        return 1

    print("[PASS] 评审报告格式与证据字段校验通过。")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
