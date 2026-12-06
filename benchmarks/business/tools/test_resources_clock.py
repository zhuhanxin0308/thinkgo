"""校时不能改变进程身份，也不能改变新进程的 CPU 计费边界。"""

import os
import unittest
from unittest import mock

import resources
from test_resources import FakeProcess, process_lookup


class ResourceClockTests(unittest.TestCase):
    def setUp(self):
        self.ticks_per_second = os.sysconf("SC_CLK_TCK")
        self.boot_seconds = 1000
        self.parent = FakeProcess(801, cpu=10)
        self.child = FakeProcess(802, cpu=3)
        self.parent.descendants = [self.child]
        self.ticks = {process.pid: (self.boot_seconds - 100) * self.ticks_per_second
                      for process in (self.parent, self.child)}
        self.enterContext(mock.patch.object(resources.psutil, "Process", side_effect=process_lookup(
            {self.parent.pid: self.parent, self.child.pid: self.child})))
        self.enterContext(mock.patch.object(resources, "_process_start_ticks", create=True,
                                            side_effect=lambda process: self.ticks[process.pid]))
        self.enterContext(mock.patch.object(resources.time, "clock_gettime", return_value=self.boot_seconds))

    def test_wall_clock_steps_keep_root_and_child_identity(self):
        for adjustment in (-2, 2):
            with self.subTest(adjustment=adjustment):
                sampler = resources.Sampler({"application": [self.parent.pid]}, 60).start()
                self.parent.created += adjustment
                self.child.created += adjustment
                self.parent.cpu += 2
                self.child.cpu += 1
                report = sampler.stop()
                group = report["groups"]["application"]
                self.assertTrue(group["cpu_complete"])
                self.assertTrue(group["pss_complete"])
                self.assertEqual(group["missing_samples"], 0)
                self.assertEqual(group["cpu_seconds"], 3)

    def test_new_child_uses_boot_clock_when_wall_clock_moves_backwards(self):
        self.parent.descendants = []
        sampler = resources.Sampler({"application": [self.parent.pid]}, 60).start()
        self.child.created = sampler._started_wall - 3600
        self.ticks[self.child.pid] = self.boot_seconds * self.ticks_per_second + 1
        self.parent.descendants = [self.child]
        self.parent.cpu += 1
        group = sampler.stop()["groups"]["application"]
        self.assertTrue(group["cpu_complete"])
        self.assertEqual(group["cpu_seconds"], 4)

    def test_root_pid_reuse_is_detected_even_when_wall_times_match(self):
        sampler = resources.Sampler({"application": [self.parent.pid]}, 60).start()
        self.ticks[self.parent.pid] += 1
        group = sampler.stop()["groups"]["application"]
        self.assertFalse(group["cpu_complete"])
        self.assertEqual(group["missing_samples"], 1)
        self.assertIn("RootPIDReused", {error["error"] for error in group["errors"]})

    def test_preexisting_child_does_not_gain_historical_cpu_after_clock_step(self):
        self.parent.descendants = []
        sampler = resources.Sampler({"application": [self.parent.pid]}, 60).start()
        self.child.created = sampler._started_wall + 3600
        self.parent.descendants = [self.child]
        self.parent.cpu += 1
        group = sampler.stop()["groups"]["application"]
        self.assertTrue(group["cpu_complete"])
        self.assertEqual(group["cpu_seconds"], 1)

    def test_child_pid_reuse_does_not_merge_cpu_counters(self):
        sampler = resources.Sampler({"application": [self.parent.pid]}, 60).start()
        self.ticks[self.child.pid] += 1
        self.child.cpu += 5
        group = sampler.stop()["groups"]["application"]
        self.assertFalse(group["cpu_complete"])
        self.assertIsNone(group["cpu_seconds"])
        self.assertIn("ProcessDisappeared", {error["error"] for error in group["errors"]})


class KernelProcessIdentityTests(unittest.TestCase):
    # 进程名允许空格、右括号和非 UTF-8 字节；启动计数仍必须正确解析。
    STAT = b"901 (worker ) name \xff) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 12345 99"

    def test_kernel_identity_handles_arbitrary_process_names(self):
        with mock.patch.object(resources.pathlib.Path, "read_bytes", return_value=self.STAT):
            self.assertEqual(resources._process_start_ticks(FakeProcess(901)), 12345)

    def test_malformed_or_mismatched_kernel_identity_is_rejected(self):
        for raw in (b"", b"901 worker S 1", b"901 (worker) S 1", self.STAT.replace(b"901", b"902", 1),
                    self.STAT.replace(b"12345", b"-1"), self.STAT.replace(b"12345", b"unknown")):
            with self.subTest(raw=raw), mock.patch.object(resources.pathlib.Path, "read_bytes", return_value=raw):
                with self.assertRaises(OSError):
                    resources._process_start_ticks(FakeProcess(901))

    def test_identity_change_during_snapshot_invalidates_resource_evidence(self):
        with mock.patch.object(resources, "_process_start_ticks", side_effect=[12345, 12346]):
            row = resources._process_snapshot(FakeProcess(901))
        self.assertIsNone(row["start_ticks"])
        self.assertIn("ProcessIdentityChanged", {error["error"] for error in row["errors"]})

    def test_failed_identity_read_leaves_metrics_unknown(self):
        process = FakeProcess(901)
        with mock.patch.object(resources.psutil, "Process", return_value=process), \
                mock.patch.object(resources, "_process_start_ticks", side_effect=PermissionError):
            group = resources.Sampler({"application": [901]}, 60).start().stop()["groups"]["application"]
        self.assertFalse(group["cpu_complete"])
        self.assertIsNone(group["peak_pss_bytes"])
        self.assertEqual(group["missing_samples"], 2)

    def test_root_replaced_after_discovery_is_not_attributed_to_old_root(self):
        process = FakeProcess(901)
        sampler = resources.Sampler({"application": [901]}, 60)
        sampler._started_monotonic = resources.time.monotonic()
        with mock.patch.object(resources.psutil, "Process", return_value=process), \
                mock.patch.object(resources, "_process_start_ticks", side_effect=[12345, 12346, 12346]):
            sample = sampler._capture()
        self.assertIn("RootPIDReused", {error["error"] for error in sample["groups"]["application"]["errors"]})


if __name__ == "__main__":
    unittest.main()
