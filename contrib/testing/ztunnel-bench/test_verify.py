# This file was not reviewed by a human before submission
# SPDX-License-Identifier: Apache-2.0
# Copyright Authors of Cilium

from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
import tempfile
import unittest

import bench
from test_bench import event, sample
import verify


def timestamp(value):
    return value.isoformat().replace("+00:00", "Z")


def fixtures(root, *, delay=0, skew=0, percentile=0.005, profile="latency/c1-50qps"):
    base = datetime(2026, 12, 15, 20, tzinfo=timezone.utc)
    invoked = base + timedelta(seconds=delay)
    native = invoked + timedelta(seconds=skew)
    for layout in ("spread", "concentrate"):
        directory = root / layout
        directory.mkdir(parents=True)
        args = bench.arguments(["--nodes", "node-a", "node-b", "--image", "fortio:test",
                                "--profiles", profile, "--topologies", "cross-node",
                                "--layout", layout, "--lanes", "2", "--allow-concurrency"])
        args.sync_role = "upstream" if root.name == "a" else "ha"
        records = []
        for path in ("direct", "mtls"):
            trial = directory / path
            trial.mkdir()
            namespace = f"ztbench-{root.name}-{layout}-{path}"
            warmup = []
            for lane in (0, 1):
                source = {"name": f"client-{lane}", "node": "node-a",
                          "uid": f"{namespace}-client-{lane}", "ip": f"10.0.0.{lane * 2 + 1}"}
                target = {"name": f"server-{lane}", "node": "node-b",
                          "uid": f"{namespace}-server-{lane}", "ip": f"10.0.0.{lane * 2 + 2}"}

                def access(direction):
                    return event(direction, namespace) | {
                        "src.addr": source["ip"] + ":31000",
                        "dst.hbone_addr": target["ip"] + ":8080",
                        "src.identity": bench.identity("spiffe.cilium", namespace, source["name"]),
                        "dst.identity": bench.identity("spiffe.cilium", namespace, target["name"]),
                    }

                raw = sample() | {"ActualDuration": 10_000_000_000,
                                  "StartTime": timestamp(native), "RetCodes": {"200": 10},
                                  "WarmupCalls": 8}
                raw["DurationHistogram"]["Percentiles"][1]["Value"] = percentile + lane * 0.001
                text = json.dumps(raw)
                (trial / f"lane-{lane}.json").write_text(text)
                evidence = {
                    direction: [access(direction) | {
                        "observed_at": timestamp(native + timedelta(seconds=1))}]
                    for direction in ("inbound", "outbound")
                }
                warmup.append({
                    direction: [access(direction) | {
                        "observed_at": timestamp(native - timedelta(seconds=1))}]
                    for direction in ("inbound", "outbound")
                })
                records.append({
                    "layout": layout, "profile": profile.split("/")[0], "case": profile.split("/")[1],
                    "topology": "cross-node", "path": path, "rep": 1, "lane": lane,
                    "namespace": namespace, "metrics": bench.parse_fortio(text),
                    "raw": f"{path}/lane-{lane}.json", "scheduled": timestamp(base),
                    "load_started": timestamp(invoked),
                    "load_finished": timestamp(invoked + timedelta(seconds=12)),
                    "started": timestamp(invoked),
                    "source": source, "target": target,
                    "evidence_boundaries": {node: timestamp(native)
                                            for node in ("node-a", "node-b")},
                    "evidence": evidence if path == "mtls" else {"kind": "unenrolled-namespace"},
                    "warmup_calls": 8,
                    "evidence_completed_connections": {"inbound": 9, "outbound": 9},
                })
            bench.write_json(trial / "warmup-evidence.json", warmup)
        bench.write_json(directory / "results.json", {
            "run_id": f"{root.name}-{layout}", "status": "completed",
            "configuration": vars(args), "records": records})


class VerificationTests(unittest.TestCase):
    def test_uniform_cannot_be_compared_as_the_original_rate_profile(self):
        with tempfile.TemporaryDirectory() as root:
            a, b = Path(root) / "a", Path(root) / "b"
            fixtures(a, profile="rate/q1000")
            fixtures(b, profile="rate-uniform/q1000")
            with self.assertRaisesRegex(bench.Failure, "different measured load configurations"):
                verify.compare(a, b)

    def test_churn_counts_must_exceed_raw_startup_calls(self):
        with tempfile.TemporaryDirectory() as root:
            a, b = Path(root) / "a", Path(root) / "b"
            fixtures(a, profile="churn/new-conn-200qps")
            fixtures(b, profile="churn/new-conn-200qps")
            self.assertEqual(verify.compare(a, b)["lane_comparisons"], 8)
            path = b / "spread" / "results.json"
            data = json.loads(path.read_text())
            record = next(row for row in data["records"] if row["path"] == "mtls")
            record["evidence_completed_connections"]["inbound"] = 8
            bench.write_json(path, data)
            with self.assertRaisesRegex(bench.Failure, "startup calls alone"):
                verify.compare(a, b)
            record["evidence_completed_connections"]["inbound"] = 9
            record["warmup_calls"] = 7
            bench.write_json(path, data)
            with self.assertRaisesRegex(bench.Failure, "warmup-call count mismatch"):
                verify.compare(a, b)

    def test_skewed_native_clocks_do_not_change_guaranteed_overlap_or_pool_percentiles(self):
        with tempfile.TemporaryDirectory() as root:
            a, b = Path(root) / "a", Path(root) / "b"
            fixtures(a, skew=-3600)
            fixtures(b, skew=3600, percentile=0.010)
            result = verify.compare(a, b)
            self.assertEqual(result["minimum_guaranteed_all_client_overlap_seconds"], 8)
            self.assertEqual(result["lane_comparisons"], 8)
            mtls = [row for row in result["comparisons"] if row["path"] == "mtls"]
            self.assertEqual([row["candidate"]["metrics"]["p99_ms"] for row in mtls],
                             [10, 11, 10, 11])

    def test_one_delayed_lane_cannot_claim_all_client_overlap(self):
        with tempfile.TemporaryDirectory() as root:
            a, b = Path(root) / "a", Path(root) / "b"
            fixtures(a)
            fixtures(b, delay=9)
            with self.assertRaisesRegex(bench.Failure, "no guaranteed all-client overlap"):
                verify.compare(a, b)

    def test_missing_lane_is_not_a_complete_matrix(self):
        with tempfile.TemporaryDirectory() as root:
            a, b = Path(root) / "a", Path(root) / "b"
            fixtures(a)
            fixtures(b)
            path = b / "spread" / "results.json"
            data = json.loads(path.read_text())
            data["records"].pop()
            bench.write_json(path, data)
            with self.assertRaisesRegex(bench.Failure, "matrix is incomplete"):
                verify.compare(a, b)

    def test_replayed_warmup_stays_invalid_even_with_future_timestamp(self):
        with tempfile.TemporaryDirectory() as root:
            a, b = Path(root) / "a", Path(root) / "b"
            fixtures(a)
            fixtures(b, skew=3600)
            path = b / "spread" / "mtls" / "warmup-evidence.json"
            results = json.loads((b / "spread" / "results.json").read_text())
            bench.write_json(path, [row["evidence"] for row in results["records"]
                                   if row["path"] == "mtls"])
            with self.assertRaisesRegex(bench.Failure, "stale or warmup evidence"):
                verify.compare(a, b)

    def test_invocation_shorter_than_actual_duration_is_rejected(self):
        raw = {"ActualDuration": 10_000_000_000}
        record = {"load_started": "2026-12-15T20:00:00Z",
                  "load_finished": "2026-12-15T20:00:09Z"}
        with self.assertRaisesRegex(bench.Failure, "cannot contain measured duration"):
            verify.guaranteed_window(record, raw)

    def test_mirrored_run_and_reused_raw_lane_are_rejected(self):
        with tempfile.TemporaryDirectory() as root:
            a, b = Path(root) / "a", Path(root) / "b"
            fixtures(a)
            fixtures(b)
            with self.assertRaisesRegex(bench.Failure, "independent runs"):
                verify.compare(a, a)
            path = b / "spread" / "results.json"
            data = json.loads(path.read_text())
            original = data["run_id"]
            data["run_id"] = "a-spread"
            bench.write_json(path, data)
            with self.assertRaisesRegex(bench.Failure, "share a run ID"):
                verify.compare(a, b)
            data["run_id"] = original
            data["records"][1]["raw"] = data["records"][0]["raw"]
            bench.write_json(path, data)
            with self.assertRaisesRegex(bench.Failure, "raw file reused"):
                verify.compare(a, b)


if __name__ == "__main__":
    unittest.main()
