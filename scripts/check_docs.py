#!/usr/bin/env python3
"""Check relative documentation links within the current repository checkout."""
from __future__ import annotations

from dataclasses import dataclass, field
from pathlib import Path
import re
import sys
from urllib.parse import unquote


LINK = re.compile(r"\[[^\]]+\]\(([^\n)]+)\)")
URI_SCHEME = re.compile(r"^[a-zA-Z][a-zA-Z0-9+.-]*:")
WINDOWS_DRIVE = re.compile(r"^[a-zA-Z]:[/\\]")
IGNORED_PARTS = {"vendor", ".git"}


@dataclass
class CheckResult:
    checked: int = 0
    unavailable: dict[str, int] = field(default_factory=dict)
    failures: list[str] = field(default_factory=list)


def _is_forbidden_absolute_ref(target: str) -> bool:
    return (
        target == "~"
        or target.startswith(("~/", "/", "\\"))
        or target.lower().startswith("file:")
        or bool(WINDOWS_DRIVE.match(target))
    )


def _iter_link_targets(document: Path):
    lines = []
    fence_char = None
    fence_len = 0
    for line in document.read_text(encoding="utf-8").splitlines():
        match = re.match(r"^\s*(`{3,}|~{3,})(.*)$", line)
        if match:
            token, rest = match.group(1), match.group(2)
            if fence_char is None:
                fence_char, fence_len = token[0], len(token)
                continue
            if token[0] == fence_char and len(token) >= fence_len and not rest.strip():
                fence_char, fence_len = None, 0
                continue
        if fence_char is None:
            lines.append(re.sub(r"`[^`]*`", "", line))
    for raw in LINK.findall("\n".join(lines)):
        wrapped = raw.startswith("<") and raw.endswith(">")
        value = raw[1:-1] if wrapped else raw
        if not wrapped and any(character.isspace() for character in value):
            continue
        yield value


def check_documents(root: Path, home: Path | None = None) -> CheckResult:
    del home
    root_resolved = root.resolve()
    result = CheckResult()
    for document in sorted(root.rglob("*.md")):
        relative = document.relative_to(root)
        if IGNORED_PARTS.intersection(relative.parts):
            continue
        for target in _iter_link_targets(document):
            if WINDOWS_DRIVE.match(target) or target.lower().startswith("file:"):
                result.failures.append(
                    f"{relative}: absolute or home-rooted file reference is not allowed: {target}"
                )
                continue
            if target.startswith("#") or URI_SCHEME.match(target):
                continue
            path_str = re.sub(r":\d+(?::\d+)?$", "", unquote(target.split("#", 1)[0]))
            if not path_str:
                continue
            if _is_forbidden_absolute_ref(target) or _is_forbidden_absolute_ref(path_str):
                result.failures.append(
                    f"{relative}: absolute or home-rooted file reference is not allowed: {target}"
                )
                continue
            resolved = (document.parent / path_str).resolve()
            if not resolved.is_relative_to(root_resolved):
                result.failures.append(
                    f"{relative}: parent traversal outside repository is not allowed: {target}"
                )
                continue
            result.checked += 1
            if not resolved.exists():
                result.failures.append(f"{relative}: missing file: {target}")
    return result


def main() -> int:
    root = Path(__file__).resolve().parents[1]
    result = check_documents(root)
    if result.failures:
        print("\n".join(result.failures))
        return 1
    print(f"Validated {result.checked} relative file links")
    return 0


if __name__ == "__main__":
    sys.exit(main())
