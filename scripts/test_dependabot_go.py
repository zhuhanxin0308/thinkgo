"""在隔离的本地 Git 仓库和真实 Go 模块中验证依赖同步边界。"""

import base64
import subprocess
import tempfile
import unittest
from pathlib import Path

import dependabot_go as sync


class DependabotGoTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.business = self.root / "benchmarks/business/go"
        self.business.mkdir(parents=True)
        self.module = self.root / "go.mod"
        self.module.write_text("module example.com/root\n\ngo 1.24\n\n"
                               "require example.com/lib v1.0.0\n", encoding="utf-8")
        (self.root / "go.sum").touch()
        (self.root / "root.go").write_text('package root\nimport "example.com/lib"\n'
                                          'func Version() int { return lib.Major }\n', encoding="utf-8")
        lib = self.root / "lib"
        lib.mkdir()
        (lib / "go.mod").write_text("module example.com/lib\n\ngo 1.24\n", encoding="utf-8")
        (lib / "lib.go").write_text("package lib\nconst Major = 1\n", encoding="utf-8")
        (self.business / "go.mod").write_text(
            "module example.com/business\n\ngo 1.24\n\nrequire example.com/root v0.0.0\n\n"
            "require example.com/lib v1.0.0 // indirect\n\n"
            "replace example.com/root => ../../..\n\nreplace example.com/lib => ../../../lib\n", encoding="utf-8")
        (self.business / "go.sum").touch()
        (self.business / "main.go").write_text(
            'package main\nimport "example.com/root"\nfunc main() { println(root.Version()) }\n',
            encoding="utf-8")
        self.git("init", "-q")
        self.git("config", "core.autocrlf", "false")
        self.git("config", "user.email", "ci@example.com")
        self.git("config", "user.name", "CI")
        self.base = self.commit()

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.root, text=True).strip()

    def commit(self):
        self.git("add", ".")
        self.git("commit", "-qm", "验证模块同步")
        return self.git("rev-parse", "HEAD")

    def upgrade(self):
        self.module.write_bytes(self.module.read_bytes().replace(b"v1.0.0", b"v1.1.0"))

    def test_sync_transitive_version_and_noop(self):
        self.upgrade()
        head = self.commit()
        self.git("switch", "-q", "--detach", self.base)
        result = sync.prepare(self.root, "HEAD", head)
        self.assertEqual(set(result), {"mod", "sum"})
        self.assertIn(b"example.com/lib v1.1.0 // indirect", base64.b64decode(result["mod"]))
        self.assertEqual(base64.b64decode(result["sum"]), b"")
        self.assertEqual(self.git("diff", "--name-only", head), "benchmarks/business/go/go.mod")
        self.commit()
        self.assertEqual(sync.prepare(self.root, self.base), {})

    def test_unchanged_root_is_a_noop(self):
        self.assertEqual(sync.prepare(self.root, self.base), {})

    def test_reject_other_changes_before_running_go(self):
        self.upgrade()
        (self.root / "root.go").write_text("package root\n", encoding="utf-8")
        self.commit()
        with self.assertRaises(ValueError):
            sync.prepare(self.root, self.base)

    def test_reject_changed_replace(self):
        self.upgrade()
        with self.module.open("ab") as output:
            output.write(b"replace example.com/lib => ./lib\n")
        self.commit()
        with self.assertRaises(ValueError):
            sync.prepare(self.root, self.base)

    def test_reject_repurposed_business_module(self):
        self.upgrade()
        module = self.business / "go.mod"
        module.write_bytes(module.read_bytes().replace(b"root => ../../..", b"root => ../../../other"))
        self.commit()
        with self.assertRaises(ValueError):
            sync.prepare(self.root, self.base)

    def test_reject_indirect_file_entries(self):
        self.upgrade()
        self.git("update-index", "--chmod=+x", "go.mod")
        self.git("commit", "-qm", "拒绝修改清单文件模式")
        with self.assertRaises(ValueError):
            sync.prepare(self.root, self.base)


if __name__ == "__main__":
    unittest.main()
