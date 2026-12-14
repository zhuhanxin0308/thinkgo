"""在只读作业中计算基准模块的依赖变化，只输出两个清单的内容。"""

import base64
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile


BUSINESS = Path("benchmarks/business/go")
MANIFESTS = {directory / name for directory in (Path("."), BUSINESS) for name in ("go.mod", "go.sum")}


def run(root, *command):
    return subprocess.check_output(command, cwd=root)


def module_settings(content):
    # 通过 Go 自身的解析器核对模块路径、工具链、替换指令等，升级只能改变 require。
    with tempfile.TemporaryDirectory() as directory:
        (Path(directory) / "go.mod").write_bytes(content)
        settings = json.loads(run(directory, "go", "mod", "edit", "-json"))
    settings.pop("Require", None)
    return settings


def prepare(root, base, head="HEAD"):
    # 工作目录来自受信分支。只读取候选提交的普通清单文件，不检出候选代码或工作流。
    changed = run(root, "git", "diff", "--raw", "--no-renames", "-z", base, head).split(b"\0")
    updates = {}
    for metadata, name in zip(changed[:-1:2], changed[1::2], strict=True):
        path = Path(name.decode("utf-8"))
        if path not in MANIFESTS or not metadata.startswith(b":100644 100644 "):
            raise ValueError("只允许修改现有模块清单")
        source = run(root, "git", "show", f"{head}:{path.as_posix()}")
        if path.name == "go.mod":
            original = run(root, "git", "show", f"{base}:{path.as_posix()}")
            if module_settings(source) != module_settings(original):
                raise ValueError("检测到 require 之外的模块设置变更")
        updates[path] = source
    if Path("go.mod") not in updates:
        return {}
    for path, source in updates.items():
        (root / path).write_bytes(source)

    directory = root / BUSINESS
    before = {key: (directory / f"go.{key}").read_bytes() for key in ("mod", "sum")}
    run(directory, "go", "mod", "tidy")
    after = {key: (directory / f"go.{key}").read_bytes() for key in before}
    if before == after:
        return {}
    if module_settings(after["mod"]) != module_settings(before["mod"]):
        raise ValueError("整理依赖需要变更其他模块设置，须人工复核")
    run(directory, "go", "list", "-mod=readonly", "./...")
    return {key: base64.b64encode(data).decode("ascii") for key, data in after.items()}


if __name__ == "__main__":
    result = prepare(Path.cwd(), "HEAD", sys.argv[1])
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        for name, data in result.items():
            print(f"{name}={data}", file=output)
