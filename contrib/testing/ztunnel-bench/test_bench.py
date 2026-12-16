# This file was not reviewed by a human before submission
# SPDX-License-Identifier: Apache-2.0
# Copyright Authors of Cilium

import contextlib
import copy
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import bench


def sample():
    return {
        "ActualQPS": 49.5,
        "RetCodes": {"200": 9, "503": 1},
        "DurationHistogram": {
            "Count": 10, "Percentiles": [
                {"Percentile": 50, "Value": 0.008},
                {"Percentile": 99, "Value": 0.025},
            ],
        },
    }


def event(direction, namespace="ztbench-test"):
    return {
        "scope": "access", "direction": direction, "message": "connection complete",
        "src.addr": "10.0.0.1:31000", "dst.hbone_addr": "10.0.0.2:8080",
        "src.identity": bench.identity("spiffe.cilium", namespace, "client-0"),
        "dst.identity": bench.identity("spiffe.cilium", namespace, "server-0"),
        "bytes_sent": "1024", "bytes_recv": 2048,
    }


class ParsingTests(unittest.TestCase):
    def test_fortio_metrics_and_error_accounting(self):
        self.assertEqual(bench.parse_fortio(json.dumps(sample())),
                         {"qps": 49.5, "p50_ms": 8, "p99_ms": 25,
                          "errors": 1, "error_pct": 10})

    def test_invalid_or_incomplete_trials_fail(self):
        variants = []
        for key, value in (("ActualQPS", float("nan")), ("RetCodes", {"200": 11})):
            data = sample()
            data[key] = value
            variants.append(data)
        for value in (0, -1, True, 10.5):
            data = sample()
            data["DurationHistogram"]["Count"] = value
            variants.append(data)
        data = sample()
        data["DurationHistogram"]["Percentiles"].pop()
        variants.append(data)
        for data in variants:
            with self.subTest(data=data), self.assertRaises(bench.Failure):
                bench.parse_fortio(json.dumps(data))

    def test_malformed_output_does_not_become_success(self):
        with self.assertRaises(json.JSONDecodeError):
            bench.parse_fortio("Fortio failed to connect")


class EvidenceTests(unittest.TestCase):
    def setUp(self):
        self.source = {"name": "client-0", "node": "a", "ip": "10.0.0.1"}
        self.target = {"name": "server-0", "node": "b", "ip": "10.0.0.2"}
        self.events = {"a": [event("outbound")], "b": [event("inbound")]}

    def proof(self):
        return bench.evidence(self.events, self.source, self.target,
                              "spiffe.cilium", "ztbench-test")

    def test_requires_both_authenticated_directions(self):
        self.assertTrue(self.proof())
        self.events["b"] = []
        self.assertIsNone(self.proof())

    def test_unrelated_traffic_is_not_proof(self):
        for key, value in (("src.addr", "10.0.0.10:31000"),
                           ("dst.hbone_addr", "10.0.0.2:8081"),
                           ("bytes_recv", 0), ("message", "connection open")):
            with self.subTest(key=key):
                self.events["b"] = [event("inbound") | {key: value}]
                self.assertIsNone(self.proof())

    def test_identity_mismatch_or_transport_error_fails_closed(self):
        for key, value in (("src.identity", "spiffe://wrong"),
                           ("dst.identity", "spiffe://wrong"),
                           ("error", "TLS peer validation failed")):
            with self.subTest(key=key):
                self.events["b"] = [event("inbound") | {key: value}]
                with self.assertRaises(bench.Failure):
                    self.proof()

    def test_same_node_and_ipv6_pair(self):
        self.target["node"] = "a"
        self.events = {"a": [event("outbound"), event("inbound")]}
        self.assertTrue(self.proof())
        self.source["ip"], self.target["ip"] = "fd00::1", "fd00::2"
        for item in self.events["a"]:
            item["src.addr"] = "[fd00::1]:31000"
            item["dst.hbone_addr"] = "[fd00::2]:8080"
        self.assertTrue(self.proof())

    def test_json_access_logs_are_filtered_but_malformed_json_fails(self):
        text = "plaintext startup\n" + json.dumps({"scope": "other"}) + "\n" + json.dumps(event("inbound"))
        self.assertEqual(bench.traffic_events(text), [event("inbound")])
        with self.assertRaises(json.JSONDecodeError):
            bench.traffic_events("{broken")

    def test_churn_proof_is_bounded_and_later_errors_still_fail(self):
        self.events = {"a": [event("outbound")] * 3200,
                       "b": [event("inbound")] * 3200}
        self.assertEqual({k: len(v) for k, v in self.proof().items()},
                         {"inbound": 1, "outbound": 1})
        self.events["b"].append(event("inbound") | {"error": "certificate expired"})
        with self.assertRaises(bench.Failure):
            self.proof()

    def test_churn_startup_calls_alone_cannot_prove_measured_traffic(self):
        self.events = {
            node: [event(direction) | {"observed_at": f"2026-12-15T20:00:00.{index:06d}Z"}
                   for index in range(8)]
            for node, direction in (("a", "outbound"), ("b", "inbound"))
        }
        counts = {}
        self.assertIsNone(bench.evidence(self.events, self.source, self.target,
                                        "spiffe.cilium", "ztbench-test", 9, counts))
        self.assertEqual(counts, {"outbound": 8, "inbound": 8})
        for node, direction in (("a", "outbound"), ("b", "inbound")):
            self.events[node].append(event(direction) | {
                "observed_at": "2026-12-15T20:00:10.000000Z"})
        proof = bench.evidence(self.events, self.source, self.target,
                               "spiffe.cilium", "ztbench-test", 9, counts)
        self.assertEqual(counts, {"outbound": 9, "inbound": 9})
        self.assertEqual(proof["outbound"], [self.events["a"][-1]])
        self.assertEqual(proof["inbound"], [self.events["b"][-1]])
        self.events["a"] = self.events["a"][:8] * 2
        self.assertIsNone(bench.evidence(self.events, self.source, self.target,
                                        "spiffe.cilium", "ztbench-test", 9, counts))
        self.events["b"].append(event("inbound") | {"error": "certificate expired"})
        with self.assertRaises(bench.Failure):
            bench.evidence(self.events, self.source, self.target,
                           "spiffe.cilium", "ztbench-test", 9, counts)

    def test_invalid_telemetry_counters_fail(self):
        for value in (True, 1.5, "1.5", "-1"):
            with self.subTest(value=value):
                self.events["b"] = [event("inbound") | {"bytes_sent": value}]
                with self.assertRaises(bench.Failure):
                    self.proof()

    def test_precise_runtime_timestamps_exclude_same_second_warmup(self):
        old = "2026-12-15T20:00:00.100000123Z"
        start = "2026-12-15T20:00:00.200000Z"
        fresh = "2026-12-15T20:00:00.300000123Z"
        text = "\n".join(f"{t} {json.dumps(event('inbound'))}" for t in (old, fresh))
        parsed = bench.traffic_events(text, since=start)
        self.assertEqual(len(parsed), 1)
        self.assertEqual(parsed[0]["observed_at"], fresh)
        with self.assertRaisesRegex(bench.Failure, "missing kubectl runtime timestamp"):
            bench.traffic_events(json.dumps(event("inbound")), since=start)


class PlanTests(unittest.TestCase):
    def args(self, *extra):
        return bench.arguments(["--nodes", "node-a", "node-b", "--image", "fortio:test", *extra])

    def test_offline_plan_never_calls_subprocess(self):
        with patch.object(bench.subprocess, "run", side_effect=AssertionError("live access")), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            bench.main(["--nodes", "node-a", "node-b", "--image", "fortio:test",
                        "--lanes", "4", "--allow-concurrency"])
        plan = json.loads(output.getvalue())
        self.assertTrue(plan["offline"])
        self.assertEqual(plan["peak_fixture_pods"], 8)
        self.assertEqual(plan["peak_connections"], 128)
        self.assertEqual(plan["load_seconds"], 120)

    def test_uniform_profile_is_opt_in_and_changes_only_pacing(self):
        args = self.args("--duration", "10")
        self.assertEqual(args.profiles,
                         ["latency/c1-50qps", "rate/q1000", "churn/new-conn-200qps"])
        self.assertEqual(bench.PROFILES["rate/q1000"], ["-qps", "1000", "-c", "32"])
        original = bench.fortio_command(args, "rate/q1000", "10.0.0.2")
        uniform = bench.fortio_command(args, "rate-uniform/q1000", "10.0.0.2")
        self.assertNotIn("-uniform", original)
        self.assertEqual(uniform.count("-uniform"), 1)
        self.assertEqual([flag for flag in uniform if flag != "-uniform"], original)
        with patch.object(bench.subprocess, "run", side_effect=AssertionError("live access")), \
                contextlib.redirect_stdout(io.StringIO()) as output:
            bench.main(["--nodes", "node-a", "node-b", "--image", "fortio:test",
                        "--profiles", "rate-uniform/q1000", "--duration", "10",
                        "--lanes", "2", "--allow-concurrency"])
        plan = json.loads(output.getvalue())
        self.assertEqual(plan["configuration"]["profiles"], ["rate-uniform/q1000"])
        self.assertEqual(plan["peak_connections"], 64)

    def test_explicit_live_gate_and_bounds(self):
        for extra in (["--execute"], ["--lanes", "2"], ["--duration", "61"],
                      ["--repetitions", "6"], ["--lanes", "17", "--allow-concurrency"]):
            with self.subTest(extra=extra), contextlib.redirect_stderr(io.StringIO()), \
                    self.assertRaises(SystemExit):
                self.args(*extra)

    def test_spread_and_concentrated_topologies(self):
        self.assertEqual(bench.placements(["a", "b", "c"], "cross-node", "spread", 3),
                         [("b", "a"), ("c", "b"), ("a", "c")])
        self.assertEqual(bench.placements(["a", "b"], "cross-node", "concentrate", 3),
                         [("b", "a")] * 3)
        self.assertEqual(bench.placements(["a", "b"], "same-node", "spread", 2),
                         [("a", "a"), ("b", "b")])

    def test_matched_fixtures_and_churn(self):
        args = self.args()
        direct = bench.fixtures(args, "direct", "cross-node")
        mtls = bench.fixtures(args, "mtls", "cross-node")
        for doc in (direct, mtls):
            for item in doc["items"]:
                item["metadata"]["namespace"] = "normalized"
        self.assertEqual(direct, mtls)
        command = bench.fortio_command(args, "churn/new-conn-200qps", "10.0.0.2")
        self.assertIn("-keepalive=false", command)
        self.assertEqual(command[-1], "http://10.0.0.2:8080/echo?size=1024")


class FakeKube:
    def __init__(self, *, no_evidence=False, conflict=False, error=False):
        self.calls = []
        self.namespace = None
        self.pods = []
        self.no_evidence, self.conflict, self.error = no_evidence, conflict, error

    def call(self, *arguments, data=None, timeout=60):
        self.calls.append(arguments)
        if arguments[:2] == ("create", "-f") and data["kind"] == "Namespace":
            self.namespace = copy.deepcopy(data)
            self.namespace["metadata"]["uid"] = "owned-uid"
            return json.dumps(self.namespace)
        if arguments[:2] == ("create", "-f"):
            for item in data["items"]:
                if item["kind"] == "Pod":
                    pod = copy.deepcopy(item)
                    pod["metadata"]["uid"] = pod["metadata"]["name"] + "-uid"
                    pod["status"] = {"podIP": "10.0.0.1" if "client" in pod["metadata"]["name"] else "10.0.0.2",
                                     "conditions": [{"type": "Ready", "status": "True"}]}
                    self.pods.append(pod)
            return ""
        if arguments[0] == "exec":
            data = sample()
            if not self.error:
                data["RetCodes"] = {"200": 10}
            return json.dumps(data)
        if arguments[0] == "logs":
            if "--tail=1" in arguments:
                completed = sum(c[0] == "exec" for c in self.calls)
                timestamp = "2026-12-15T20:00:00.200000Z" if completed else \
                            "2026-12-15T20:00:00.100000Z"
                return timestamp + ' {"scope":"startup"}'
            if self.no_evidence:
                return ""
            namespace = self.namespace["metadata"]["name"]
            port = 31001 if sum(c[0] == "exec" and c[2] == namespace for c in self.calls) > 1 else 31000
            timestamp = (bench.log_time(arguments[-1]) + timedelta(milliseconds=1)).isoformat() \
                .replace("+00:00", "Z")
            return "\n".join(timestamp + " " + json.dumps(
                event(direction, self.namespace["metadata"]["name"]) | {"src.addr": f"10.0.0.1:{port}"})
                             for direction in ("inbound", "outbound"))
        return ""

    def get(self, resource, *arguments):
        if resource == "namespace":
            result = copy.deepcopy(self.namespace)
            if self.conflict and len([c for c in self.calls if c[0] == "exec"]):
                result["metadata"]["uid"] = "somebody-elses-uid"
            return result
        if resource == "pods" and "kube-system" not in arguments:
            return {"items": self.pods}
        if resource == "ciliumendpoints":
            return {"items": [
                {"metadata": {"name": p["metadata"]["name"]},
                 "status": {"identity": {"id": 1234}, "networking": {
                     "addressing": [{"ipv4": p["status"]["podIP"]}]}}}
                for p in self.pods]}
        if resource == "pods":
            return {"items": [{"metadata": {"name": "proxy", "uid": "proxy-uid",
                                           "ownerReferences": [{"kind": "DaemonSet", "name": "ztunnel-cilium",
                                                                "controller": True}]},
                               "status": {"conditions": [{"type": "Ready", "status": "True"}],
                                          "containerStatuses": [{"name": "istio-proxy",
                                                                 "restartCount": 0}]},
                               "spec": {"containers": [{"name": "istio-proxy",
                                                       "env": [{"name": "LOG_FORMAT", "value": "json"}]}]}}]}
        if resource == "pod":
            return {"metadata": {"uid": "proxy-uid"}, "status": {
                "containerStatuses": [{"name": "istio-proxy", "restartCount": 0}]}}
        if resource == "node":
            return {"metadata": {"labels": {"kubernetes.io/os": "linux"}}, "spec": {},
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]}}
        raise AssertionError((resource, arguments))


class LifecycleTests(unittest.TestCase):
    def args(self):
        return bench.arguments(["--nodes", "node-a", "node-b", "--image", "fortio:test",
                                "--profiles", "latency/c1-50qps"])

    def execute(self, kube, output, path="mtls"):
        return bench.trial(kube, self.args(), "test", 1, "latency/c1-50qps",
                           "cross-node", path, 1, Path(output))

    def test_trial_retains_raw_proof_and_cleans_only_owned_namespace(self):
        kube = FakeKube()
        with tempfile.TemporaryDirectory() as output:
            records = self.execute(kube, output)
            self.assertEqual(records[0]["metrics"]["errors"], 0)
            self.assertEqual((records[0]["profile"], records[0]["case"], records[0]["topology"]),
                             ("latency", "c1-50qps", "cross-node"))
            self.assertTrue(records[0]["evidence"]["inbound"])
            self.assertTrue((Path(output) / records[0]["raw"]).is_file())
            self.assertTrue((Path(output) / "001-mtls" / "warmup-evidence.json").is_file())
        deletes = [c for c in kube.calls if c[0] == "delete"]
        self.assertEqual(deletes[0][:3], ("delete", "namespace", "ztbench-test-1-mtls"))

    def test_http_success_without_evidence_fails_and_cleans_up(self):
        kube = FakeKube(no_evidence=True)
        with tempfile.TemporaryDirectory() as output, \
                patch.object(bench.time, "monotonic", side_effect=[0, 0, 16]), \
                self.assertRaisesRegex(bench.Failure, "missing authenticated HBONE"):
            self.execute(kube, output)
        self.assertTrue(any(c[0] == "delete" for c in kube.calls))

    def test_error_records_are_retained(self):
        kube = FakeKube(error=True)
        original = kube.call

        def measured_error(*arguments, **kwargs):
            if arguments[0] == "exec" and "-n" in arguments[arguments.index("--") + 1:]:
                kube.error = False
                result = original(*arguments, **kwargs)
                kube.error = True
                return result
            return original(*arguments, **kwargs)

        kube.call = measured_error
        with tempfile.TemporaryDirectory() as output:
            with self.assertRaisesRegex(bench.Failure, "Fortio request errors"):
                self.execute(kube, output)
            records = json.loads((Path(output) / "001-mtls" / "records.json").read_text())
            self.assertEqual(records[0]["metrics"]["errors"], 1)

    def test_cleanup_refuses_replaced_namespace(self):
        kube = FakeKube(conflict=True)
        with tempfile.TemporaryDirectory() as output, \
                self.assertRaisesRegex(bench.Failure, "refusing cleanup"):
            self.execute(kube, output)
        self.assertFalse(any(c[0] == "delete" for c in kube.calls))

    def test_direct_does_not_claim_mtls(self):
        with tempfile.TemporaryDirectory() as output:
            records = self.execute(FakeKube(no_evidence=True), output, "direct")
        self.assertEqual(records[0]["evidence"], {"kind": "unenrolled-namespace"})

    def test_failed_run_persists_failure(self):
        args = self.args()
        args.execute, args.allow_live, args.context = True, True, "explicit-context"
        with tempfile.TemporaryDirectory() as root:
            args.output = str(Path(root) / "new-output")
            with patch.object(bench, "preflight", side_effect=bench.Failure("not ready")), \
                    self.assertRaisesRegex(bench.Failure, "not ready"):
                bench.run(args)
            summary = json.loads((Path(args.output) / "results.json").read_text())
            self.assertEqual(summary["status"], "failed")
            self.assertEqual(summary["error"], "not ready")

    def test_complete_matched_run_persists_comparable_records(self):
        args = self.args()
        args.execute, args.allow_live, args.context = True, True, "explicit-context"
        args.topologies = ["cross-node"]
        kube = FakeKube()
        with tempfile.TemporaryDirectory() as root:
            args.output = str(Path(root) / "new-output")
            with patch.object(bench, "Kube", return_value=kube), \
                    contextlib.redirect_stdout(io.StringIO()):
                bench.run(args)
            summary = json.loads((Path(args.output) / "results.json").read_text())
            self.assertEqual(summary["status"], "completed")
            self.assertEqual([r["path"] for r in summary["records"]], ["direct", "mtls"])
            self.assertNotEqual(*[r["namespace"] for r in summary["records"]])
            self.assertEqual(len([c for c in kube.calls if c[0] == "delete"]), 2)

    def test_warmup_cannot_satisfy_measured_evidence(self):
        kube = FakeKube()
        original = kube.call
        warmup_logs = None

        def warmup_only(*arguments, **kwargs):
            nonlocal warmup_logs
            if arguments[0] == "logs" and sum(c[0] == "exec" for c in kube.calls) > 1:
                kube.calls.append(arguments)
                return warmup_logs
            result = original(*arguments, **kwargs)
            if arguments[0] == "logs":
                warmup_logs = result
            return result

        kube.call = warmup_only
        with tempfile.TemporaryDirectory() as output, \
                patch.object(bench.time, "monotonic", side_effect=[0, 0, 0, 16]):
            with self.assertRaisesRegex(bench.Failure, "missing authenticated HBONE"):
                self.execute(kube, output)
            self.assertTrue((Path(output) / "001-mtls" / "warmup-evidence.json").is_file())
            self.assertTrue((Path(output) / "001-mtls" / "lane-0.json").is_file())
            self.assertFalse((Path(output) / "001-mtls" / "records.json").exists())
        windows = {c[-1] for c in kube.calls if c[0] == "logs" and "--since-time" in c}
        self.assertEqual(len(windows), 2)

    def test_stable_past_restart_is_valid_but_new_restart_fails(self):
        kube = FakeKube()
        original_get = kube.get

        def restarted(resource, *arguments):
            data = original_get(resource, *arguments)
            if resource == "pods" and "kube-system" in arguments:
                data["items"][0]["status"]["containerStatuses"][0]["restartCount"] = 3
            if resource == "pod":
                data["status"]["containerStatuses"][0]["restartCount"] = 3
            return data

        kube.get = restarted
        with tempfile.TemporaryDirectory() as output:
            self.assertTrue(self.execute(kube, output))
        proxies = bench.proxy_names(kube, ["node-a", "node-b"])
        with patch.object(bench, "proxy_restarts", return_value=4), \
                self.assertRaisesRegex(bench.Failure, "changed or restarted"):
            bench.collect_evidence(kube, proxies, "now", [], self.args(), "test")

    def test_exact_warmup_event_is_excluded_even_with_future_timestamp(self):
        kube = FakeKube()
        kube.namespace = bench.namespace_object("ztbench-test", "test", "mtls")
        original_call = kube.call

        def future_warmup(*arguments, **kwargs):
            if arguments[0] == "logs":
                return "\n".join("2026-12-15T20:00:00.900000Z " + json.dumps(event(d))
                                 for d in ("inbound", "outbound"))
            return original_call(*arguments, **kwargs)

        kube.call = future_warmup
        proxies = bench.proxy_names(kube, ["node-a", "node-b"])
        pairs = [({"name": "client-0", "node": "node-a", "ip": "10.0.0.1"},
                  {"name": "server-0", "node": "node-b", "ip": "10.0.0.2"})]
        excluded = {bench.event_key(event(d) | {"observed_at": "2026-12-15T20:00:00.900000Z"})
                    for d in ("inbound", "outbound")}
        with patch.object(bench.time, "monotonic", side_effect=[0, 16]), \
                self.assertRaisesRegex(bench.Failure, "missing authenticated HBONE"):
            bench.collect_evidence(kube, proxies, "2026-12-15T20:00:00.200000Z",
                                   pairs, self.args(), "ztbench-test", excluded)

    def test_fresh_completion_on_pooled_warmup_tuple_is_valid(self):
        kube = FakeKube()
        original_call = kube.call

        def pooled(*arguments, **kwargs):
            result = original_call(*arguments, **kwargs)
            return result.replace("10.0.0.1:31001", "10.0.0.1:31000") if arguments[0] == "logs" else result

        kube.call = pooled
        with tempfile.TemporaryDirectory() as output:
            record = self.execute(kube, output)[0]
            warmup = json.loads((Path(output) / "001-mtls" / "warmup-evidence.json").read_text())[0]
            for direction in ("inbound", "outbound"):
                self.assertEqual(record["evidence"][direction][0]["src.addr"],
                                 warmup[direction][0]["src.addr"])
                self.assertNotEqual(record["evidence"][direction][0]["observed_at"],
                                    warmup[direction][0]["observed_at"])

    def test_native_clock_behind_coordinator_does_not_reject_fresh_traffic(self):
        class LaterClock(datetime):
            @classmethod
            def now(cls, tz=None):
                return datetime(2026, 12, 15, 20, 0, 1, tzinfo=timezone.utc)

        with tempfile.TemporaryDirectory() as output, patch.object(bench, "datetime", LaterClock):
            record = self.execute(FakeKube(), output)[0]
            self.assertEqual(len(record["evidence_boundaries"]), 2)
            for direction in ("inbound", "outbound"):
                self.assertLess(bench.log_time(record["evidence"][direction][0]["observed_at"]),
                                bench.log_time(record["started"]))
            warmup = json.loads((Path(output) / "001-mtls" / "warmup-evidence.json").read_text())
            self.assertTrue(warmup[0]["inbound"])

    def test_delayed_proxy_preparation_precedes_paired_release(self):
        current = datetime(2026, 12, 15, 20, tzinfo=timezone.utc)
        original = bench.log_boundaries

        class Clock(datetime):
            @classmethod
            def now(cls, tz=None):
                return current

        def delayed(*arguments):
            nonlocal current
            result = original(*arguments)
            current += timedelta(seconds=31)
            return result

        def release(args, index):
            nonlocal current
            current += timedelta(seconds=5)
            return current.isoformat().replace("+00:00", "Z")

        with tempfile.TemporaryDirectory() as output, \
                patch.object(bench, "datetime", Clock), \
                patch.object(bench, "log_boundaries", delayed), \
                patch.object(bench, "paired_gate", release):
            record = self.execute(FakeKube(), output)[0]
            self.assertEqual(bench.log_time(record["load_started"]),
                             bench.log_time(record["scheduled"]))

    def test_missing_native_log_boundary_fails_before_warmup(self):
        kube = FakeKube()
        original = kube.call

        def missing(*arguments, **kwargs):
            return "" if arguments[0] == "logs" else original(*arguments, **kwargs)

        kube.call = missing
        with tempfile.TemporaryDirectory() as output, \
                self.assertRaisesRegex(bench.Failure, "native proxy log boundary missing"):
            self.execute(kube, output)
        self.assertFalse(any(c[0] == "exec" for c in kube.calls))
        self.assertTrue(any(c[0] == "delete" for c in kube.calls))

    def test_proxy_specific_boundaries_exclude_stale_same_second_events(self):
        kube = FakeKube()
        kube.namespace = bench.namespace_object("ztbench-test", "test", "mtls")
        proxies = bench.proxy_names(kube, ["node-a", "node-b"])
        pairs = [({"name": "client-0", "node": "node-a", "ip": "10.0.0.1"},
                  {"name": "server-0", "node": "node-b", "ip": "10.0.0.2"})]
        boundaries = {"node-a": "2026-12-15T20:00:00.800000Z",
                      "node-b": "2026-12-15T19:59:59.800000Z"}

        def stale(*arguments, **kwargs):
            timestamp = arguments[-1]
            return "\n".join(timestamp + " " + json.dumps(event(direction))
                             for direction in ("inbound", "outbound"))

        kube.call = stale
        with tempfile.TemporaryDirectory() as output, \
                patch.object(bench.time, "monotonic", side_effect=[0, 16]), \
                self.assertRaisesRegex(bench.Failure, "missing authenticated HBONE"):
            bench.collect_evidence(kube, proxies, boundaries, pairs, self.args(), "ztbench-test",
                                   diagnostic=Path(output) / "failed.json")
        with patch.object(kube, "call", wraps=FakeKube.call.__get__(kube)):
            proof = bench.collect_evidence(kube, proxies, boundaries, pairs, self.args(), "ztbench-test")
        self.assertTrue(proof[0]["inbound"])

    def test_unmanaged_endpoint_fails_before_requests(self):
        kube = FakeKube()
        original_get = kube.get

        def unmanaged(resource, *arguments):
            return {"items": []} if resource == "ciliumendpoints" else original_get(resource, *arguments)

        kube.get = unmanaged
        with tempfile.TemporaryDirectory() as output, \
                patch.object(bench.time, "monotonic", side_effect=[0, 31]), \
                self.assertRaisesRegex(bench.Failure, "missing Cilium-managed endpoint"):
            self.execute(kube, output)
        self.assertFalse(any(c[0] == "exec" for c in kube.calls))
        self.assertTrue(any(c[0] == "delete" for c in kube.calls))

    def test_json_logging_prerequisite_fails_before_requests(self):
        kube = FakeKube()
        original_get = kube.get

        def plain_logs(resource, *arguments):
            data = original_get(resource, *arguments)
            if resource == "pods" and "kube-system" in arguments:
                data["items"][0]["spec"]["containers"][0]["env"] = []
            return data

        kube.get = plain_logs
        with tempfile.TemporaryDirectory() as output, \
                self.assertRaisesRegex(bench.Failure, "LOG_FORMAT=json"):
            self.execute(kube, output)
        self.assertFalse(any(c[0] == "exec" for c in kube.calls))

    def test_kubectl_timeout_tracks_long_operation(self):
        with patch.object(bench.subprocess, "run") as run:
            run.return_value.returncode, run.return_value.stdout = 0, ""
            bench.Kube("explicit").call("wait", timeout=130)
            self.assertIn("--request-timeout=130s", run.call_args.args[0])
            self.assertEqual(run.call_args.kwargs["timeout"], 130)

    def test_extra_or_non_native_proxy_fails_before_requests(self):
        for extra in (True, False):
            with self.subTest(extra=extra):
                kube = FakeKube()
                original_get = kube.get

                def non_native(resource, *arguments):
                    data = original_get(resource, *arguments)
                    if resource == "pods" and "kube-system" in arguments:
                        if extra:
                            other = copy.deepcopy(data["items"][0])
                            other["status"]["conditions"] = []
                            data["items"].append(other)
                        else:
                            data["items"][0]["metadata"]["ownerReferences"] = []
                    return data

                kube.get = non_native
                with tempfile.TemporaryDirectory() as output, self.assertRaises(bench.Failure):
                    self.execute(kube, output)
                self.assertFalse(any(c[0] == "exec" for c in kube.calls))

    def test_proxy_change_during_load_invalidates_trial(self):
        kube = FakeKube()
        original_get = kube.get

        def changed(resource, *arguments):
            data = original_get(resource, *arguments)
            namespace = kube.namespace["metadata"]["name"] if kube.namespace else None
            measured = sum(c[0] == "exec" and c[2] == namespace for c in kube.calls) > 1
            if resource == "pods" and "kube-system" in arguments and measured:
                data["items"][0]["metadata"]["uid"] = "replacement"
            return data

        kube.get = changed
        with tempfile.TemporaryDirectory() as output, \
                self.assertRaisesRegex(bench.Failure, "native ztunnel changed or restarted"):
            self.execute(kube, output)
        self.assertTrue(any(c[0] == "delete" for c in kube.calls))


class PairingTests(unittest.TestCase):
    def args(self, root, role):
        return bench.arguments(["--nodes", "node-a", "node-b", "--image", "fortio:test",
                                "--sync-dir", str(root), "--sync-role", role])

    def test_parallel_peers_share_trial_schedule(self):
        with tempfile.TemporaryDirectory() as root, patch.object(bench, "SYNC_LEAD_SECONDS", 0), \
                ThreadPoolExecutor(max_workers=2) as pool:
            upstream, ha = self.args(root, "upstream"), self.args(root, "ha")
            ha.trust_domain = "cluster.local"
            futures = [pool.submit(bench.paired_gate, args, 1) for args in (upstream, ha)]
            times = [future.result(timeout=5) for future in futures]
            self.assertEqual(times[0], times[1])
            peer = json.loads((Path(root) / "spread-001" / "ha.json").read_text())
            self.assertEqual(peer["trust_domain"], "cluster.local")
            with self.assertRaisesRegex(bench.Failure, "marker already exists"):
                bench.paired_gate(self.args(root, "upstream"), 1)

    def test_mismatched_matrix_fails_before_load(self):
        with tempfile.TemporaryDirectory() as root:
            args = self.args(root, "upstream")
            directory = Path(root) / "spread-001"
            directory.mkdir()
            peer = {"role": "ha", "ready": "2026-12-15T20:00:00Z",
                    "configuration": bench.sync_configuration(args) | {"duration": 30}}
            bench.write_json(directory / "ha.json", peer)
            with self.assertRaisesRegex(bench.Failure, "configurations differ"):
                bench.paired_gate(args, 1)

    def test_peer_failure_or_timeout_is_explicit(self):
        with tempfile.TemporaryDirectory() as root:
            args = self.args(root, "upstream")
            bench.write_json(Path(root) / "ha.failed.json", {"error": "cluster unavailable"})
            with self.assertRaisesRegex(bench.Failure, "peer ha failed"):
                bench.paired_gate(args, 1)
        with tempfile.TemporaryDirectory() as root, \
                patch.object(bench.time, "monotonic", side_effect=[0, 301]):
            with self.assertRaisesRegex(bench.Failure, "did not reach trial"):
                bench.paired_gate(self.args(root, "upstream"), 1)

    def test_partial_pair_options_are_rejected(self):
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            bench.arguments(["--nodes", "node-a", "node-b", "--image", "fortio:test",
                             "--sync-role", "ha"])


class ResourceMetricsTests(unittest.TestCase):
    def test_native_metrics_are_filtered_and_keep_sampling_window(self):
        kube = FakeKube()
        pod = {"metadata": {"name": "native-proxy"}, "timestamp": "2026-12-15T20:00:00Z",
               "window": "30s", "containers": [
                   {"name": "istio-proxy", "usage": {"cpu": "123456789n", "memory": "128Mi"}}]}
        unrelated = copy.deepcopy(pod)
        unrelated["metadata"]["name"] = "unrelated-pod"
        with patch.object(kube, "call", return_value=json.dumps({"items": [pod, unrelated]})):
            data = bench.resource_sample(kube, {"node-a": {"name": "native-proxy"}})
        self.assertEqual(data["status"], "available")
        self.assertEqual(len(data["samples"]), 1)
        self.assertEqual(data["samples"][0]["window"], "30s")
        self.assertEqual(data["samples"][0]["working_set"], "128Mi")

    def test_unavailable_metrics_do_not_block_authenticated_trial(self):
        args = bench.arguments(["--nodes", "node-a", "node-b", "--image", "fortio:test",
                                "--profiles", "latency/c1-50qps", "--resource-metrics"])
        with tempfile.TemporaryDirectory() as root:
            records = bench.trial(FakeKube(), args, "test", 1, "latency/c1-50qps",
                                  "cross-node", "mtls", 1, Path(root))
            samples = json.loads((Path(root) / records[0]["resource_samples"]).read_text())
            self.assertEqual(samples[0]["status"], "unavailable")
            self.assertTrue(samples[0]["reason"])
            self.assertTrue(records[0]["evidence"]["inbound"])


if __name__ == "__main__":
    unittest.main()
