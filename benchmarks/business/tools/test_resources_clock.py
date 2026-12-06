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

    def test_child_pid_reuse_does_not_merge_cpu_counters(self):
        sampler = resources.Sampler({"application": [self.parent.pid]}, 60).start()
        self.ticks[self.child.pid] += 1
        self.child.cpu += 5
        group = sampler.stop()["groups"]["application"]
        self.assertFalse(group["cpu_complete"])
        self.assertIsNone(group["cpu_seconds"])
        self.assertIn("ProcessDisappeared", {error["error"] for error in group["errors"]})


if __name__ == "__main__":
    unittest.main()
