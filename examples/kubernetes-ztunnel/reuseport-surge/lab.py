# This file was not reviewed by a human before submission
# SPDX-License-Identifier: Apache-2.0
"""Build release charts and operate on an explicitly identified disposable cluster."""
import base64
import hashlib
import io
import ipaddress
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import time
import urllib.request
from urllib.parse import urlsplit

import yaml

SRC = Path(__file__).resolve().parent
ROOT = SRC.parents[2]
LAB = Path(os.environ["SURGE_STATE"]).resolve()
NS = "reuse-demo"
CONTEXT = os.environ.get("SURGE_CONTEXT", "")
CONFIG = os.environ.get("KUBECONFIG", "")
K = ["kubectl", "--kubeconfig", CONFIG, "--context", CONTEXT]
H = ["--kubeconfig", CONFIG, "--kube-context", CONTEXT, "-n", "kube-system"]
FIXTURE = "docker.io/library/python:3.14-alpine3.24@sha256:601e99e090cb08c2784a42395487709500bc39930307fe72f3f11a8f3c430762"
DIGEST = {
    "1.20.4": "505abff8385811df1a949776fc42e9f10697989a332acc86d6e8933efcb855ed",
    "1.20.5": "0c7592eb75179ecf46dd3ec22145916f0164c4401214ea15afb5b230b1d11a21",
}
TEMPLATE = "templates/ztunnel/daemonset.yaml"


def need(condition, message):
    if not condition:
        raise RuntimeError(message)


def run(*args, data=None, cwd=LAB):
    return subprocess.check_output(args, cwd=cwd, input=data, text=True, timeout=600)


def k(*args, **kwargs):
    return run(*K, *args, **kwargs)


def get(*args):
    return json.loads(k("get", *args, "-o", "json"))


def create(obj):
    return k("create", "-f", "-", data=json.dumps(obj))


def wait(test, t=120):
    deadline = time.monotonic() + t
    while time.monotonic() < deadline:
        result = test()
        if result:
            return result
        time.sleep(1)
    raise TimeoutError(f"condition not met within {t}s: {test}")


def save(path, data):
    path.write_text(json.dumps(data, indent=2) + "\n")


def guard(setup=False):
    need(CONFIG and Path(CONFIG).is_absolute() and Path(CONFIG).is_file() and CONTEXT,
         "set KUBECONFIG to a dedicated file and set SURGE_CONTEXT")
    cfg = json.loads(k("config", "view", "--minify", "-o", "json"))
    cluster = cfg["clusters"][0]["cluster"]
    need(run("kubectl", "--kubeconfig", CONFIG, "config", "current-context").strip() == CONTEXT and
         cfg["current-context"] == CONTEXT and not cluster.get("insecure-skip-tls-verify") and
         urlsplit(cluster["server"]).scheme == "https", "unexpected context or insecure API server")
    uid = get("namespace", "kube-system")["metadata"]["uid"]
    need(uid == os.environ.get("SURGE_CLUSTER_UID"), "kube-system UID does not match chosen demo cluster")
    nodes = get("nodes")["items"]
    need(len(nodes) == 2 and all(n["status"]["nodeInfo"]["architecture"] == "amd64" and
         n["status"]["nodeInfo"]["operatingSystem"] == "linux" for n in nodes), "need two Linux amd64 workers")
    target = {"uid": uid, "context": CONTEXT, "server": cluster["server"],
              "podCIDR": str(ipaddress.IPv4Network(os.environ["SURGE_POD_CIDR"]))}
    path = LAB / "target.json"
    if setup:
        need(not path.exists(), "use a fresh private state directory for setup")
        save(path, target)
    else:
        need(json.loads(path.read_text()) == target, "saved target does not match")
    return sorted(n["metadata"]["name"] for n in nodes)


def toolname():
    return "reuse-ctl-" + hashlib.sha256((LAB / "ctl").read_bytes()).hexdigest()[:12]


def stock_chart(version):
    path = LAB / f"cilium-{version}.tgz"
    if not path.exists():
        with urllib.request.urlopen(f"https://helm.cilium.io/{path.name}", timeout=60) as response:
            data = response.read()
        need(hashlib.sha256(data).hexdigest() == DIGEST[version], "release chart download checksum")
        path.write_bytes(data)
    need(hashlib.sha256(path.read_bytes()).hexdigest() == DIGEST[version], "cached chart checksum")
    return path


def chart(version):
    dest = LAB / f"demo-cilium-{version}.tgz"
    template = (ROOT / "install/kubernetes/cilium" / TEMPLATE).read_bytes()
    changed = 0
    with tarfile.open(stock_chart(version)) as src, tarfile.open(dest, "w:gz") as out:
        for entry in src:
            if entry.name == "cilium/" + TEMPLATE:
                entry.size = len(template)
                out.addfile(entry, io.BytesIO(template))
                changed += 1
            else:
                out.addfile(entry, src.extractfile(entry) if entry.isfile() else None)
    need(changed == 1, "unexpected release package layout")
    return dest


def prepare(version, slot, bootstrap, offline=False):
    cfg = yaml.safe_load((SRC / "values.yaml").read_text())
    target = ({"server": "https://example.invalid", "podCIDR": "192.0.2.0/24"} if offline else
              json.loads((LAB / "target.json").read_text()))
    api = urlsplit(target["server"])
    cfg.update(k8sServiceHost=api.hostname, k8sServicePort=api.port or 443)
    cfg["ipam"]["operator"] = {"clusterPoolIPv4PodCIDRList": [target["podCIDR"]]}
    zt = cfg["encryption"]["ztunnel"]
    zt["podLabels"] = {"demo-slot": str(slot)}
    zt["extraEnv"].extend([{"name": "DEMO_SLOT", "value": str(slot)},
                           {"name": "DEMO_BOOTSTRAP", "value": str(bootstrap).lower()}])
    zt["extraVolumes"] = [{"name": "demo-state", "emptyDir": {}},
                          {"name": "demo-tool", "configMap": {"name": toolname(), "defaultMode": 0o555}}]
    vals = LAB / f"slot-{slot}.yaml"
    vals.write_text(yaml.safe_dump(cfg))
    pkg = chart(version)
    overrides = []
    if "SURGE_DRAIN_SECONDS" in os.environ:
        overrides = ["--set", "encryption.ztunnel.drainTimeoutSeconds=" + os.environ["SURGE_DRAIN_SECONDS"]]
    seconds = int(os.environ.get("SURGE_DRAIN_SECONDS", zt.get("drainTimeoutSeconds", 60)))
    args = ["-n", "kube-system", "-f", str(vals), *overrides, "--show-only", TEMPLATE]
    ds = yaml.safe_load(run("helm", "template", "cilium", str(pkg), *args))
    p = ds["spec"]["template"]
    c = p["spec"]["containers"][0]
    need(ds["metadata"]["labels"]["helm.sh/chart"] == "cilium-" + version and
         "helm.sh/chart" not in p["metadata"]["labels"] and c["command"] == ["/demo/ctl", "start"] and
         c["readinessProbe"]["exec"]["command"] == ["/demo/ctl", "ready"] and
         c["lifecycle"]["preStop"]["exec"]["command"] == ["/demo/ctl", "prestop"] and
         [v["value"] for v in c["env"] if v["name"] == "CONNECTION_TERMINATION_DEADLINE"] == [f"{seconds}s"] and
         p["spec"]["terminationGracePeriodSeconds"] == max(110 + seconds, zt.get("terminationGracePeriodSeconds", 30)) and
         ds["spec"]["minReadySeconds"] == 35 and
         ds["spec"]["updateStrategy"]["rollingUpdate"] == {"maxSurge": 1, "maxUnavailable": 0},
         "unexpected demo rendering")
    if offline:
        off = args + ["--set", r"encryption.ztunnel.podAnnotations.demo\.cilium\.io/ztunnel-reuseport=disabled"]
        need(run("helm","template","cilium",str(pkg),*off) ==
             run("helm","template","cilium",str(stock_chart(version)),*off),
             "opt-out rendering differs from upstream")
    return ["cilium", str(pkg), *H, "-f", str(vals), *overrides]


def podlist():
    return get("-n", "kube-system", "pods", "-l", "app=ztunnel-cilium")["items"]


def ctl(pod, action):
    return k("-n", "kube-system", "exec", pod, "-c", "istio-proxy", "--", "/demo/ctl", action)


def exe(pod, *args):
    return k("-n", NS, "exec", pod, "--", *args)


def setup():
    nodes = guard(setup=True)
    need(not get("-n", "kube-system", "secrets", "-l", "owner=helm,name=cilium")["items"] and
         not k("get", "namespace", NS, "--ignore-not-found") and
         not k("-n", "kube-system", "get", "ds/cilium", "ds/ztunnel-cilium", "--ignore-not-found") and
         not k("-n", "kube-system", "get", "secret/cilium-ztunnel-secrets", "--ignore-not-found"),
         "refusing to overwrite an existing Cilium release, credentials or demo fixtures")
    get("-n", "kube-system", "ds/kube-proxy")
    opts = prepare("1.20.4", 0, True)
    create({"apiVersion":"v1", "kind":"ConfigMap", "metadata":{"name":toolname(), "namespace":"kube-system"},
            "immutable":True,"binaryData":{"ctl":base64.b64encode((LAB/"ctl").read_bytes()).decode()}})
    with tempfile.TemporaryDirectory(dir=LAB) as tmp:
        run("bash", str(SRC.parent / "generate-secrets.sh"), cwd=tmp)
    print(run("helm", "install", *opts, "--wait", "--timeout", "7m"), flush=True)
    create({"apiVersion":"v1", "kind":"Namespace","metadata":{"name":NS,"labels":{"io.cilium/mtls-enabled":"true"}}})
    k("-n", NS, "create", "configmap", "code", "--from-file=" + str(SRC/"traffic.py"))
    for node, name in zip(nodes, ("alice", "bob")):
        meta = {"name":name, "namespace":NS}
        create({"apiVersion":"v1","kind":"ServiceAccount","metadata":meta,"automountServiceAccountToken":False})
        create({"apiVersion":"v1","kind":"Pod","metadata":meta,"spec":{"serviceAccountName":name,"nodeName":node,
                "automountServiceAccountToken":False,
                "securityContext":{"runAsNonRoot":True,"runAsUser":65534,"seccompProfile":{"type":"RuntimeDefault"}},
                "containers":[{"name":"echo","image":FIXTURE,"command":["python3","/code/traffic.py","serve"],
                "securityContext":{"allowPrivilegeEscalation":False,"capabilities":{"drop":["ALL"]}},
                "volumeMounts":[{"name":"code","mountPath":"/code","readOnly":True}]}],
                "volumes":[{"name":"code","configMap":{"name":"code"}}]}})
    k("-n", NS, "wait", "pod/alice", "pod/bob", "--for=condition=Ready", "--timeout=180s")
