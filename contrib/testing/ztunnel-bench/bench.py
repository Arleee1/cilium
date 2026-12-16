#!/usr/bin/env python3
# This file was not reviewed by a human before submission
# SPDX-License-Identifier: Apache-2.0
# Copyright Authors of Cilium

"""Bounded Fortio benchmarks through Cilium-managed ztunnel, offline by default."""

import argparse
from concurrent.futures import ThreadPoolExecutor, wait
from datetime import datetime, timezone
import ipaddress
import json
import math
from pathlib import Path
import re
import subprocess
import sys
import time
import uuid


PROFILES = {
    "latency/c1-50qps": ["-qps", "50", "-c", "1", "-uniform", "-nocatchup"],
    "rate/q1000": ["-qps", "1000", "-c", "32"],
    "churn/new-conn-200qps": ["-keepalive=false", "-c", "8", "-qps", "200"],
    "rate-uniform/q1000": ["-qps", "1000", "-c", "32", "-uniform"],
}
OWNER = "io.cilium.ztunnel-bench/run"
ENROLLMENT = "io.cilium/mtls-enabled"
SYNC_LEAD_SECONDS = 5


class Failure(RuntimeError):
    pass


def require(condition, message):
    if not condition:
        raise Failure(message)


def number(value, label):
    require(isinstance(value, (int, float)) and not isinstance(value, bool)
            and math.isfinite(value) and value >= 0, f"invalid {label}: {value!r}")
    return value


def count(value, label):
    number(value, label)
    require(isinstance(value, int), f"non-integer {label}: {value!r}")
    return value


def log_count(value, label):
    if isinstance(value, str):
        require(value.isdecimal(), f"invalid {label}: {value!r}")
        value = int(value)
    return count(value, label)


def parse_fortio(text):
    data = json.loads(text)
    histogram = data["DurationHistogram"]
    requests = count(histogram["Count"], "request count")
    require(requests > 0, "Fortio completed no requests")
    codes = data["RetCodes"]
    require(isinstance(codes, dict) and codes, "missing Fortio return codes")
    counts = {code: count(value, "return-code count") for code, value in codes.items()}
    require(sum(counts.values()) == requests, "Fortio return codes do not match request count")
    percentiles = {}
    for entry in histogram["Percentiles"]:
        percentile = number(entry["Percentile"], "percentile")
        require(percentile not in percentiles, "duplicate Fortio percentile")
        percentiles[percentile] = number(entry["Value"], "latency") * 1000
    require(50 in percentiles and 99 in percentiles, "Fortio omitted p50 or p99")
    errors = requests - counts.get("200", 0)
    return {
        "qps": number(data["ActualQPS"], "actual QPS"),
        "p50_ms": percentiles[50], "p99_ms": percentiles[99],
        "errors": errors, "error_pct": 100 * errors / requests,
    }


def address(ip, port):
    value = ipaddress.ip_address(ip)
    return f"[{value}]:{port}" if value.version == 6 else f"{value}:{port}"


def source_matches(value, ip):
    if not isinstance(value, str):
        return False
    prefix = address(ip, 0).rsplit(":", 1)[0] + ":"
    if not value.startswith(prefix):
        return False
    port = value[len(prefix):]
    return port.isdecimal() and 0 < int(port) < 65536


def identity(domain, namespace, service_account):
    return f"spiffe://{domain}/ns/{namespace}/sa/{service_account}"


def log_time(value):
    require(isinstance(value, str) and re.fullmatch(
        r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z", value),
        f"invalid UTC log timestamp: {value!r}")
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def traffic_events(text, since=None, exclusive=False):
    events = []
    cutoff = log_time(since) if since is not None else None
    for line in text.splitlines():
        timestamp = None
        if not line.startswith("{") and " " in line:
            prefix, remainder = line.split(" ", 1)
            if remainder.startswith("{"):
                timestamp = log_time(prefix)
                line = remainder
        if line.startswith("{"):
            event = json.loads(line)
            if event.get("scope") == "access":
                if cutoff is not None:
                    require(timestamp is not None, "access event missing kubectl runtime timestamp")
                    if timestamp < cutoff or (exclusive and timestamp == cutoff):
                        continue
                    event = event | {"observed_at": prefix}
                events.append(event)
    return events


def evidence(events_by_node, source, target, domain, namespace, minimum_completions=1, counts=None):
    """Require both authenticated peer directions for this exact workload pair."""
    result = {}
    for direction, pod in (("outbound", source), ("inbound", target)):
        matched = []
        completed = set()
        for event in events_by_node[pod["node"]]:
            if (event.get("direction") != direction
                    or event.get("dst.hbone_addr") != address(target["ip"], 8080)
                    or not source_matches(event.get("src.addr"), source["ip"])):
                continue
            require(not event.get("error"), f"{direction} HBONE error: {event.get('error')}")
            require(event.get("src.identity") == identity(domain, namespace, source["name"])
                    and event.get("dst.identity") == identity(domain, namespace, target["name"]),
                    f"{direction} HBONE workload identity mismatch")
            if event.get("message") == "connection complete":
                sent = log_count(event.get("bytes_sent", 0), "HBONE bytes sent")
                received = log_count(event.get("bytes_recv", 0), "HBONE bytes received")
                if sent > 0 and received > 0:
                    completed.add(event_key(event))
                    matched = [event]
        if counts is not None:
            counts[direction] = len(completed)
        if len(completed) < minimum_completions:
            matched = []
        result[direction] = matched
    return result if all(result.values()) else None


def placements(nodes, topology, layout, lanes):
    pairs = []
    for lane in range(lanes):
        target = nodes[lane % len(nodes)] if layout == "spread" else nodes[0]
        source = target
        if topology == "cross-node":
            source = nodes[(nodes.index(target) + 1) % len(nodes)]
        pairs.append((source, target))
    return pairs


def namespace_object(namespace, run_id, path):
    labels = {OWNER: run_id}
    if path == "mtls":
        labels[ENROLLMENT] = "true"
    return {"apiVersion": "v1", "kind": "Namespace",
            "metadata": {"name": namespace, "labels": labels}}


def fixtures(args, namespace, topology):
    items = []
    for lane, (source, target) in enumerate(
            placements(args.nodes, topology, args.layout, args.lanes)):
        for role, node in (("client", source), ("server", target)):
            name = f"{role}-{lane}"
            metadata = {"name": name, "namespace": namespace}
            items.append({"apiVersion": "v1", "kind": "ServiceAccount", "metadata": metadata,
                          "automountServiceAccountToken": False})
            items.append({
                "apiVersion": "v1", "kind": "Pod", "metadata": metadata,
                "spec": {
                    "nodeName": node, "serviceAccountName": name,
                    "automountServiceAccountToken": False, "restartPolicy": "Never",
                    "containers": [{
                        "name": "fortio", "image": args.image,
                        "command": ["fortio"],
                        "args": ["server", "-http-port", "8080", "-grpc-port", "disabled"],
                        "readinessProbe": {"httpGet": {"path": "/debug", "port": 8080},
                                           "periodSeconds": 2},
                        "resources": {"requests": {"cpu": "250m", "memory": "128Mi"},
                                      "limits": {"cpu": "2", "memory": "256Mi"}},
                    }],
                },
            })
    return {"apiVersion": "v1", "kind": "List", "items": items}


def fortio_command(args, profile, ip):
    return ["fortio", "load", *PROFILES[profile], "-t", f"{args.duration}s",
            "-json", "-", "-p", "50,90,99,99.9", "-r", "0.0001", "-timeout", "10s",
            f"http://{address(ip, 8080)}/echo?size=1024"]


class Kube:
    def __init__(self, context):
        self.context = context

    def call(self, *arguments, data=None, timeout=60):
        command = ["kubectl", "--context", self.context, f"--request-timeout={timeout}s", *arguments]
        completed = subprocess.run(command, input=json.dumps(data) if data is not None else None,
                                   capture_output=True, text=True, timeout=timeout, check=False)
        require(completed.returncode == 0,
                f"kubectl {' '.join(arguments)} failed: {completed.stderr.strip()}")
        return completed.stdout

    def get(self, *arguments):
        return json.loads(self.call("get", *arguments, "-o", "json"))


def pod_info(pod, expected_node):
    require(pod["spec"]["nodeName"] == expected_node, "benchmark pod placement changed")
    require(not pod["spec"].get("hostNetwork", False), "host-network pods cannot be benchmarked")
    require([c["name"] for c in pod["spec"]["containers"]] == ["fortio"],
            "benchmark pod has unexpected containers or injected sidecars")
    require(pod["spec"]["serviceAccountName"] == pod["metadata"]["name"],
            "benchmark ServiceAccount changed")
    require(any(c.get("type") == "Ready" and c.get("status") == "True"
                for c in pod["status"].get("conditions", [])), "benchmark pod is not ready")
    ip = str(ipaddress.ip_address(pod["status"]["podIP"]))
    return {"name": pod["metadata"]["name"], "uid": pod["metadata"]["uid"],
            "ip": ip, "node": expected_node}


def proxy_restarts(pod):
    statuses = [c for c in pod.get("status", {}).get("containerStatuses", [])
                if c["name"] == "istio-proxy"]
    require(len(statuses) == 1, "missing istio-proxy container status")
    return count(statuses[0]["restartCount"], "proxy restart count")


def proxy_names(kube, nodes):
    result = {}
    for node in nodes:
        pods = kube.get("pods", "-n", "kube-system", "-l", "app=ztunnel-cilium",
                        "--field-selector", f"spec.nodeName={node}")["items"]
        ready = [p for p in pods if not p["metadata"].get("deletionTimestamp")
                 and any(c.get("type") == "Ready" and c.get("status") == "True"
                         for c in p.get("status", {}).get("conditions", []))]
        require(len(pods) == 1 and len(ready) == 1,
                f"expected exactly one native ready Cilium ztunnel on {node}; extra pods are forbidden")
        proxy = ready[0]
        require(any(o.get("kind") == "DaemonSet" and o.get("name") == "ztunnel-cilium"
                    and o.get("controller") is True
                    for o in proxy["metadata"].get("ownerReferences", [])),
                f"{node}: ztunnel must belong to the native ztunnel-cilium DaemonSet")
        containers = [c for c in proxy["spec"]["containers"] if c["name"] == "istio-proxy"]
        require(len(containers) == 1, f"missing istio-proxy on {node}")
        env = {e["name"]: e.get("value") for e in containers[0].get("env", [])}
        require(env.get("LOG_FORMAT") == "json",
                f"{node}: require preconfigured ztunnel LOG_FORMAT=json; no settings were changed")
        result[node] = {"name": proxy["metadata"]["name"], "uid": proxy["metadata"]["uid"],
                        "restarts": proxy_restarts(proxy)}
    return result


def verify_proxies(kube, expected):
    current = proxy_names(kube, list(expected))
    require(current == expected, "native ztunnel changed or restarted; run is invalid")


def log_boundaries(kube, proxies):
    boundaries = {}
    for node, proxy in proxies.items():
        text = kube.call("logs", "-n", "kube-system", proxy["name"],
                         "-c", "istio-proxy", "--timestamps=true", "--tail=1")
        lines = text.splitlines()
        require(len(lines) == 1 and " " in lines[0],
                f"{node}: native proxy log boundary missing; refusing local-clock fallback")
        timestamp = lines[0].split(" ", 1)[0]
        log_time(timestamp)
        boundaries[node] = timestamp
    verify_proxies(kube, proxies)
    return boundaries


def sync_configuration(args):
    return {key: getattr(args, key) for key in (
        "image", "profiles", "topologies", "layout", "lanes", "duration", "repetitions",
        "resource_metrics")} | {
            "node_count": len(args.nodes)}


def paired_gate(args, index):
    if not args.sync_dir:
        return None
    root = Path(args.sync_dir)
    require(root.is_dir(), "paired --sync-dir must be a new coordinator-owned directory")
    directory = root / f"{args.layout}-{index:03d}"
    directory.mkdir(exist_ok=True)
    marker = directory / f"{args.sync_role}.json"
    pending = directory / f"{args.sync_role}.pending"
    require(not marker.exists(), f"paired marker already exists: {marker}; do not reuse a sync directory")
    ready = datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")
    configuration = sync_configuration(args)
    with pending.open("x", encoding="utf-8") as stream:
        json.dump({"role": args.sync_role, "ready": ready, "configuration": configuration,
                   "trust_domain": args.trust_domain}, stream)
    pending.rename(marker)
    peer_role = "ha" if args.sync_role == "upstream" else "upstream"
    peer = directory / f"{peer_role}.json"
    deadline = time.monotonic() + 300
    while not peer.exists():
        require(not (root / f"{peer_role}.failed.json").exists(), f"paired peer {peer_role} failed")
        require(time.monotonic() < deadline, f"paired peer {peer_role} did not reach trial {index}")
        time.sleep(0.25)
    data = json.loads(peer.read_text(encoding="utf-8"))
    require(data["role"] == peer_role and data["configuration"] == configuration,
            "paired benchmark configurations differ")
    target = max(log_time(ready).timestamp(), log_time(data["ready"]).timestamp()) + SYNC_LEAD_SECONDS
    while (remaining := target - time.time()) > 0:
        require(not (root / f"{peer_role}.failed.json").exists(), f"paired peer {peer_role} failed")
        time.sleep(min(remaining, 0.25))
    return datetime.fromtimestamp(target, timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")


def event_key(event):
    return (event.get("direction"), event.get("src.addr"),
            event.get("dst.hbone_addr"), event.get("observed_at"))


def collect_evidence(kube, proxies, started, pairs, args, namespace, excluded=(),
                     diagnostic=None, minimum_completions=None, completion_counts=None):
    deadline = time.monotonic() + 15
    while True:
        events = {}
        for node, proxy in proxies.items():
            current = kube.get("pod", proxy["name"], "-n", "kube-system")
            require(current["metadata"]["uid"] == proxy["uid"]
                    and proxy_restarts(current) == proxy["restarts"],
                    f"ztunnel changed or restarted on {node}; trial is invalid")
            cutoff = started[node] if isinstance(started, dict) else started
            events[node] = traffic_events(kube.call(
                "logs", "-n", "kube-system", proxy["name"], "-c", "istio-proxy",
                "--timestamps=true", "--since-time", cutoff), since=cutoff,
                exclusive=isinstance(started, dict))
            events[node] = [e for e in events[node] if event_key(e) not in excluded]
        counts = [{} for _ in pairs]
        proofs = [evidence(events, source, target, args.trust_domain, namespace,
                           minimum_completions[lane] if minimum_completions is not None else 1,
                           counts[lane])
                  for lane, (source, target) in enumerate(pairs)]
        if completion_counts is not None:
            completion_counts[:] = counts
        if all(proofs):
            return proofs
        if time.monotonic() >= deadline:
            if diagnostic is not None:
                write_json(diagnostic, {
                    "namespace": namespace, "boundaries": started, "pairs": pairs,
                    "excluded_warmup_record_count": len(excluded), "matched": proofs,
                    "completed_connections": counts,
                    "events": {
                        node: [event for event in records if namespace in (
                            event.get("src.namespace"), event.get("dst.namespace"))][-32:]
                        for node, records in events.items()
                    },
                })
            raise Failure(
                "missing authenticated HBONE evidence for measured workload(s); "
                "HTTP success is not mTLS proof (check JSON access logging and enrollment)")
        time.sleep(1)


def wait_for_cilium(kube, pairs, namespace):
    deadline = time.monotonic() + 30
    while True:
        endpoints = {e["metadata"]["name"]: e for e in kube.get(
            "ciliumendpoints", "-n", namespace)["items"]}
        missing = []
        for pod in (p for pair in pairs for p in pair):
            status = endpoints.get(pod["name"], {}).get("status", {})
            ips = {ip for pair in status.get("networking", {}).get("addressing", [])
                   for key in ("ipv4", "ipv6") if (ip := pair.get(key))}
            if not status.get("identity", {}).get("id") or pod["ip"] not in ips:
                missing.append(pod["name"])
        if not missing:
            return
        require(time.monotonic() < deadline,
                f"missing Cilium-managed endpoint identity/address: {missing}")
        time.sleep(1)


def write_json(path, value):
    path.write_text(json.dumps(value, indent=2, allow_nan=False) + "\n", encoding="utf-8")


def resource_sample(kube, proxies):
    collected = datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")
    try:
        data = json.loads(kube.call(
            "get", "--raw", "/apis/metrics.k8s.io/v1beta1/namespaces/kube-system/pods", timeout=10))
        samples = []
        for node, proxy in proxies.items():
            pod = next((p for p in data["items"] if p["metadata"]["name"] == proxy["name"]), None)
            if pod is None:
                continue
            container = next((c for c in pod["containers"] if c["name"] == "istio-proxy"), None)
            if container is not None:
                samples.append({"node": node, "pod": proxy["name"], "timestamp": pod["timestamp"],
                                "window": pod["window"], "cpu": container["usage"]["cpu"],
                                "working_set": container["usage"]["memory"]})
        require(samples, "native ztunnel resource metrics missing")
        return {"status": "available" if len(samples) == len(proxies) else "partial",
                "collected_at": collected, "samples": samples}
    except (Failure, OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        return {"status": "unavailable", "collected_at": collected, "reason": str(error)}


def trial(kube, args, run_id, index, profile, topology, path, rep, output, expected_proxies=None):
    namespace = f"ztbench-{run_id}-{index}-{path}"
    namespace_doc = namespace_object(namespace, run_id, path)
    directory = output / f"{index:03d}-{path}"
    directory.mkdir()
    write_json(directory / "namespace.json", namespace_doc)
    fixture_doc = fixtures(args, namespace, topology)
    write_json(directory / "fixtures.json", fixture_doc)
    created = json.loads(kube.call("create", "-f", "-", "-o", "json", data=namespace_doc))
    uid = created["metadata"]["uid"]
    try:
        kube.call("create", "-f", "-", data=fixture_doc)
        kube.call("wait", "-n", namespace, "--for=condition=Ready", "pod", "--all",
                  "--timeout=120s", timeout=130)
        current_ns = kube.get("namespace", namespace)
        labels = current_ns["metadata"].get("labels", {})
        require(current_ns["metadata"]["uid"] == uid and labels.get(OWNER) == run_id,
                "benchmark namespace ownership changed")
        require((labels.get(ENROLLMENT) == "true") if path == "mtls"
                else ENROLLMENT not in labels, "benchmark namespace enrollment changed")
        pods = {p["metadata"]["name"]: p for p in kube.get("pods", "-n", namespace)["items"]}
        pairs = [
            (pod_info(pods[f"client-{lane}"], source), pod_info(pods[f"server-{lane}"], target))
            for lane, (source, target) in enumerate(
                placements(args.nodes, topology, args.layout, args.lanes))
        ]
        wait_for_cilium(kube, pairs, namespace)
        proxies = proxy_names(kube, args.nodes)
        require(expected_proxies is None or proxies == expected_proxies,
                "native ztunnel changed between trials")
        warmup_started = datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")
        warmup_boundaries = log_boundaries(kube, proxies) if path == "mtls" else None
        write_json(directory / "workloads.json", {
            "pairs": pairs, "proxies": proxies, "warmup_started": warmup_started,
            "warmup_boundaries": warmup_boundaries,
        })
        for lane, (source, target) in enumerate(pairs):
            command = ["fortio", "load", "-n", "1", "-c", "1", "-qps", "1",
                       "-keepalive=false", "-json", "-", "-p", "50,90,99,99.9",
                       "-timeout", "10s", f"http://{address(target['ip'], 8080)}/echo?size=1024"]
            text = kube.call("exec", "-n", namespace, source["name"], "-c", "fortio", "--",
                             *command, timeout=30)
            (directory / f"warmup-{lane}.json").write_text(text, encoding="utf-8")
            require(parse_fortio(text)["errors"] == 0, "warmup request failed before measurement")
        warmup_events = set()
        if path == "mtls":
            warmup_proofs = collect_evidence(
                kube, proxies, warmup_boundaries, pairs, args, namespace,
                diagnostic=directory / "warmup-failure.json")
            write_json(directory / "warmup-evidence.json", warmup_proofs)
            warmup_events = {event_key(e) for proof in warmup_proofs
                             for events in proof.values() for e in events}
        # Completed warmup evidence must precede the measured log window.
        resource_samples = [resource_sample(kube, proxies)] if args.resource_metrics else []
        if resource_samples:
            write_json(directory / "resource-samples.json", resource_samples)
        verify_proxies(kube, proxies)
        measured_boundaries = log_boundaries(kube, proxies) if path == "mtls" else None
        scheduled = paired_gate(args, index)
        started = datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")

        def load(lane):
            source, target = pairs[lane]
            command = fortio_command(args, profile, target["ip"])
            load_started = datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")
            text = kube.call("exec", "-n", namespace, source["name"], "-c", "fortio", "--",
                             *command, timeout=args.duration + 45)
            load_finished = datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")
            raw = directory / f"lane-{lane}.json"
            raw.write_text(text, encoding="utf-8")
            return {
                "path": path, "profile": profile.split("/", 1)[0],
                "case": profile.split("/", 1)[1], "topology": topology, "rep": rep,
                "lane": lane, "layout": args.layout, "metrics": parse_fortio(text),
                "source": source, "target": target, "namespace": namespace,
                "started": started, "command": command, "raw": str(raw.relative_to(output)),
                "load_started": load_started, "load_finished": load_finished, "scheduled": scheduled,
                "warmup_calls": count(json.loads(text)["WarmupCalls"], "Fortio warmup calls")
                                if profile == "churn/new-conn-200qps" else None,
                "evidence_boundaries": measured_boundaries,
                "resource_samples": str((directory / "resource-samples.json").relative_to(output))
                                    if args.resource_metrics else None,
            }

        with ThreadPoolExecutor(max_workers=args.lanes) as pool:
            futures = [pool.submit(load, lane) for lane in range(args.lanes)]
            pending_loads = set(futures)
            while pending_loads:
                _, pending_loads = wait(pending_loads, timeout=5)
                verify_proxies(kube, proxies)
                if resource_samples and resource_samples[0]["status"] != "unavailable":
                    resource_samples.append(resource_sample(kube, proxies))
                    write_json(directory / "resource-samples.json", resource_samples)
            records = [future.result() for future in futures]
        completion_counts = []
        minimum_completions = [
            record["warmup_calls"] + 1 if record["warmup_calls"] is not None else 1
            for record in records]
        proofs = collect_evidence(
            kube, proxies, measured_boundaries, pairs, args, namespace,
            excluded=warmup_events, diagnostic=directory / "measured-failure.json",
            minimum_completions=minimum_completions, completion_counts=completion_counts,
        ) if path == "mtls" else None
        for lane, record in enumerate(records):
            record["evidence"] = proofs[lane] if proofs else {"kind": "unenrolled-namespace"}
            if proofs:
                record["evidence_completed_connections"] = completion_counts[lane]
        write_json(directory / "records.json", records)
        require(all(r["metrics"]["errors"] == 0 for r in records),
                f"{namespace}: Fortio request errors; raw outputs and records retained")
        return records
    finally:
        current = kube.get("namespace", namespace)
        require(current["metadata"]["uid"] == uid
                and current["metadata"].get("labels", {}).get(OWNER) == run_id,
                f"refusing cleanup: ownership changed for {namespace}")
        kube.call("delete", "namespace", namespace, "--wait=true", "--timeout=120s", timeout=130)


def preflight(kube, args):
    for node in args.nodes:
        obj = kube.get("node", node)
        require(obj["metadata"].get("labels", {}).get("kubernetes.io/os") == "linux"
                and not obj["spec"].get("unschedulable", False)
                and not obj["spec"].get("taints")
                and any(c.get("type") == "Ready" and c.get("status") == "True"
                        for c in obj.get("status", {}).get("conditions", [])),
                f"{node}: require a ready, untainted, schedulable Linux node")
    return proxy_names(kube, args.nodes)


def run(args):
    require(args.execute and args.allow_live and args.context and args.output,
            "live execution requires --execute --allow-live --context and a new --output directory")
    output = Path(args.output)
    output.mkdir(parents=True, exist_ok=False)
    run_id = uuid.uuid4().hex[:10]
    summary = {"schema_version": 1, "run_id": run_id, "status": "running",
               "configuration": vars(args), "records": []}
    write_json(output / "results.json", summary)
    kube = Kube(args.context)
    try:
        proxies = preflight(kube, args)
        index = 0
        for rep in range(1, args.repetitions + 1):
            for profile in args.profiles:
                for topology in args.topologies:
                    for path in ("direct", "mtls"):
                        index += 1
                        summary["records"].extend(trial(
                            kube, args, run_id, index, profile, topology, path, rep, output, proxies))
                        write_json(output / "results.json", summary)
        summary["status"] = "completed"
    except (Failure, OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        summary["status"] = "failed"
        summary["error"] = str(error)
        if args.sync_dir:
            write_json(Path(args.sync_dir) / f"{args.sync_role}.failed.json",
                       {"role": args.sync_role, "error": str(error)})
        raise
    finally:
        write_json(output / "results.json", summary)
    print(f"Completed benchmark: {output / 'results.json'}")


def arguments(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--nodes", nargs="+", required=True, help="explicit existing Linux node names")
    parser.add_argument("--image", required=True, help="Fortio image, preferably pinned by digest")
    parser.add_argument("--profiles", nargs="+", choices=list(PROFILES),
                        default=["latency/c1-50qps", "rate/q1000", "churn/new-conn-200qps"])
    parser.add_argument("--topologies", nargs="+", choices=["same-node", "cross-node"],
                        default=["same-node", "cross-node"])
    parser.add_argument("--layout", choices=["spread", "concentrate"], default="spread")
    parser.add_argument("--lanes", type=int, default=1)
    parser.add_argument("--allow-concurrency", action="store_true")
    parser.add_argument("--duration", type=int, default=10)
    parser.add_argument("--repetitions", type=int, default=1)
    parser.add_argument("--trust-domain", default="spiffe.cilium")
    parser.add_argument("--execute", action="store_true", help="otherwise print an offline plan")
    parser.add_argument("--allow-live", action="store_true")
    parser.add_argument("--context")
    parser.add_argument("--output", help="new local output directory, required for live execution")
    parser.add_argument("--sync-dir", help="optional shared, new directory for paired cluster trial gates")
    parser.add_argument("--sync-role", choices=["upstream", "ha"])
    parser.add_argument("--resource-metrics", action="store_true",
                        help="optionally read existing native metrics; never install monitoring")
    args = parser.parse_args(argv)
    if not 1 <= len(args.nodes) <= 16 or len(set(args.nodes)) != len(args.nodes):
        parser.error("use 1..16 distinct node names")
    if not all(re.fullmatch(r"[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?", n) for n in args.nodes):
        parser.error("invalid Kubernetes node name")
    if "cross-node" in args.topologies and len(args.nodes) < 2:
        parser.error("cross-node requires at least two nodes")
    if not 1 <= args.lanes <= 16 or args.lanes > 1 and not args.allow_concurrency:
        parser.error("use 1..16 lanes; more than one requires --allow-concurrency")
    if not 1 <= args.duration <= 60 or not 1 <= args.repetitions <= 5:
        parser.error("duration must be 1..60 seconds and repetitions 1..5")
    if not re.fullmatch(r"[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?", args.trust_domain):
        parser.error("invalid trust domain")
    if len(set(args.profiles)) != len(args.profiles) or len(set(args.topologies)) != len(args.topologies):
        parser.error("duplicate profile or topology")
    if args.execute and not (args.allow_live and args.context and args.output):
        parser.error("--execute requires --allow-live --context and --output")
    if bool(args.sync_dir) != bool(args.sync_role):
        parser.error("--sync-dir and --sync-role must be supplied together")
    return args


def main(argv=None):
    args = arguments(argv)
    if args.execute:
        run(args)
    else:
        plan = {
            "offline": True, "configuration": vars(args),
            "peak_fixture_pods": args.lanes * 2,
            "peak_connections": args.lanes * max(
                int(PROFILES[p][PROFILES[p].index("-c") + 1])
                for p in args.profiles),
            "load_seconds": args.duration * args.repetitions * len(args.profiles)
                            * len(args.topologies) * 2,
            "cases": [{
                "case": topology, "placements": placements(
                    args.nodes, topology, args.layout, args.lanes),
                "namespace_examples": [
                    namespace_object(f"ztbench-offline-{path}", "offline", path)
                    for path in ("direct", "mtls")],
                "fixtures_example": fixtures(args, "ztbench-offline-mtls", topology),
                "commands": {p: fortio_command(args, p, "192.0.2.1") for p in args.profiles},
            } for topology in args.topologies],
        }
        print(json.dumps(plan, indent=2))


if __name__ == "__main__":
    try:
        main()
    except (Failure, OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        sys.exit(f"benchmark failed: {error}")
