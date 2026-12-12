"""Verify that version/version.go Number matches the release tag contract."""

from __future__ import annotations

import argparse
from pathlib import Path
import re
import subprocess
import sys


SEMVER_V3_NUMBER_RE = re.compile(r"^3\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)$")
RELEASE_TAG_RE = re.compile(r"^v3\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)$")


def read_declared_version(version_file: Path) -> str:
    """Extract and validate the single Number constant from version/version.go."""
    if not version_file.is_file() or version_file.is_symlink():
        raise ValueError(f"version source must be a regular non-symlink file: {str(version_file)!r}")
    # 只编译仓库自带的标准库解析器。待校验文件作为输入，不加载或执行其代码。
    helper = Path(__file__).resolve().parent / "releaseversion" / "main.go"
    with version_file.open("rb") as source:
        result = subprocess.run(
            ["go", "run", str(helper)], stdin=source, capture_output=True, check=False,
        )
    if result.returncode != 0:
        raise ValueError(f"{str(version_file)!r}: {result.stderr.decode(errors='replace').strip()}")
    declared = result.stdout.decode("utf-8")
    if not SEMVER_V3_NUMBER_RE.fullmatch(declared):
        raise ValueError(f"invalid v3 version Number {declared!r} in {str(version_file)!r}")
    return declared


def verify_release_version(version_file: Path, tag: str | None = None) -> str:
    """Validate version/version.go and optionally enforce exact tag parity."""
    declared = read_declared_version(version_file)
    if tag is not None:
        if not RELEASE_TAG_RE.fullmatch(tag):
            raise ValueError(f"invalid v3 release tag {tag!r}; expected v3.X.Y")
        expected_tag = f"v{declared}"
        if tag != expected_tag:
            raise ValueError(
                f"release tag {tag!r} does not match declared version Number {declared!r} (expected {expected_tag!r})"
            )
    return declared


def main(arguments: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--version-file",
        type=Path,
        default=Path("version/version.go"),
        help="Path to version/version.go",
    )
    parser.add_argument(
        "--tag",
        default=None,
        help="Target release tag (e.g. v3.0.6) to compare against version.Number",
    )
    args = parser.parse_args(arguments)
    try:
        verify_release_version(args.version_file, args.tag)
    except (OSError, UnicodeDecodeError, ValueError) as error:
        print(f"Release version verification failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
