# This file was not reviewed by a human before submission
# SPDX-License-Identifier: Apache-2.0
# Copyright Authors of Cilium

"""Verify paired raw workloads and overlap without assuming synchronized node clocks."""

import argparse
from datetime import timedelta
from itertools import product
import json
from pathlib import Path

import bench


FIELDS = ("layout", "profile", "case", "topology", "path", "rep", "lane")


def guaranteed_window(record, raw):
    duration = bench.number(raw["ActualDuration"], "Fortio duration nanoseconds")
    bench.require(duration > 0, "measured duration must be positive")
    duration = timedelta(microseconds=duration / 1000)
    invoked, returned = (bench.log_time(record[field])
                         for field in ("load_started", "load_finished"))
    bench.require(returned - invoked >= duration, "invocation cannot contain measured duration")
    return returned - duration, invoked + duration


def read_arm(root):
    rows, configurations, runs, raw_paths, workloads = {}, {}, {}, set(), {}
    for layout in ("spread", "concentrate"):
        directory = (root / layout).resolve()
        summary = json.loads((directory / "results.json").read_text())
        bench.require(summary["status"] == "completed", f"{directory}: incomplete benchmark")
        args = argparse.Namespace(**summary["configuration"])
        bench.require(args.layout == layout, "layout does not match output directory")
        bench.require(args.sync_role in ("upstream", "ha") and summary["run_id"],
                      "missing paired run identity or role")
        runs[layout] = (summary["run_id"], args.sync_role)
        configurations[layout] = bench.sync_configuration(args)
        expected = {
            (layout, *profile.split("/", 1), topology, path, rep, lane)
            for profile, topology, path, rep, lane in product(
                args.profiles, args.topologies, ("direct", "mtls"),
                range(1, args.repetitions + 1), range(args.lanes))
        }
        for record in summary["records"]:
            key = tuple(record[field] for field in FIELDS)
            bench.require(key not in rows, f"duplicate record: {key}")
            raw_path = (directory / record["raw"]).resolve()
            bench.require(raw_path.is_relative_to(directory), "raw path escapes output directory")
            bench.require(raw_path not in raw_paths, "raw file reused by multiple lanes or trials")
            raw_paths.add(raw_path)
            used = workloads.setdefault(key[:-1], {"source": set(), "target": set()})
            for role in ("source", "target"):
                uid = record[role]["uid"]
                bench.require(uid and uid not in used[role], f"{role} workload reused by multiple lanes")
                used[role].add(uid)
            text = raw_path.read_text()
            metrics = bench.parse_fortio(text)
            bench.require(metrics == record["metrics"] and metrics["errors"] == 0,
                          f"raw metrics mismatch or request errors: {key}")
            if record["path"] == "mtls":
                nodes = (record["source"]["node"], record["target"]["node"])
                events = {node: [] for node in nodes}
                events[nodes[0]].extend(record["evidence"]["outbound"])
                events[nodes[1]].extend(record["evidence"]["inbound"])
                bench.require(bench.evidence(events, record["source"], record["target"],
                                             args.trust_domain, record["namespace"]),
                              f"missing authenticated evidence: {key}")
                warmup = json.loads(raw_path.with_name("warmup-evidence.json").read_text())
                excluded = {bench.event_key(event) for proof in warmup
                            for direction in proof.values() for event in direction}
                for node, records in events.items():
                    boundary = bench.log_time(record["evidence_boundaries"][node])
                    for event in records:
                        bench.require(bench.log_time(event["observed_at"]) > boundary
                                      and bench.event_key(event) not in excluded,
                                      f"stale or warmup evidence: {key}")
            else:
                bench.require(record["evidence"]["kind"] == "unenrolled-namespace",
                              "direct traffic mislabeled as authenticated")
            raw = json.loads(text)
            if record["path"] == "mtls" and record["profile"] == "churn":
                warmup = bench.count(raw["WarmupCalls"], "Fortio warmup calls")
                bench.require(record["warmup_calls"] == warmup, "raw warmup-call count mismatch")
                for direction in ("inbound", "outbound"):
                    completed = bench.count(record["evidence_completed_connections"][direction],
                                            "authenticated completed connections")
                    bench.require(completed > warmup, "startup calls alone cannot prove measured churn")
            begin, end = guaranteed_window(record, raw)
            rows[key] = {"metrics": metrics, "raw": str(raw_path), "record": record,
                         "guaranteed_start": begin, "guaranteed_end": end}
        bench.require({key for key in rows if key[0] == layout} == expected,
                      f"{directory}: measured matrix is incomplete or unexpected")
    return rows, configurations, runs


def compare(reference_root, candidate_root):
    bench.require(reference_root.resolve() != candidate_root.resolve(),
                  "reference and candidate must be independent runs")
    reference, configuration, reference_runs = read_arm(reference_root)
    candidate, candidate_configuration, candidate_runs = read_arm(candidate_root)
    bench.require(not ({run[0] for run in reference_runs.values()}
                       & {run[0] for run in candidate_runs.values()}),
                  "reference and candidate share a run ID")
    bench.require(all(reference_runs[layout][1] != candidate_runs[layout][1]
                      for layout in ("spread", "concentrate")),
                  "reference and candidate share a paired role")
    bench.require(configuration == candidate_configuration,
                  "arms use different measured load configurations")
    bench.require(reference.keys() == candidate.keys(), "arms have unmatched records")
    comparisons, windows = [], {}
    for key in sorted(reference):
        a, b = reference[key], candidate[key]
        bench.require(a["record"]["scheduled"] == b["record"]["scheduled"]
                      and a["record"]["scheduled"] is not None, "missing common schedule")
        windows.setdefault(key[:-1], []).extend((a, b))
        row = dict(zip(FIELDS, key))
        for role, data in (("reference", a), ("candidate", b)):
            row[role] = {field: data[field] for field in ("metrics", "raw")}
        comparisons.append(row)
    overlaps = []
    for key, clients in windows.items():
        start = max(client["guaranteed_start"] for client in clients)
        end = min(client["guaranteed_end"] for client in clients)
        overlap = (end - start).total_seconds()
        bench.require(overlap > 0, f"no guaranteed all-client overlap: {key}")
        overlaps.append(overlap)
    return {
        "status": "verified", "lane_comparisons": len(comparisons),
        "trials_per_arm": len(windows), "configuration": configuration,
        "minimum_guaranteed_all_client_overlap_seconds": min(overlaps),
        "comparisons": comparisons,
        "interpretation": "Per-client percentiles, not pooled. Overlap does not establish causation; "
                          "repeat controls and reverse treatments on the same physical nodes. "
                          "Disclose different issuers, images and environments.",
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reference", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    result = compare(args.reference, args.candidate)
    with args.output.open("x") as stream:
        json.dump(result, stream, indent=2, allow_nan=False)
        stream.write("\n")
    print(f"Verified {result['lane_comparisons']} per-client comparisons: {args.output}")


if __name__ == "__main__":
    main()
