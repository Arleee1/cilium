import collections
import concurrent.futures
import datetime
import json
import subprocess
import time
import uuid

from lab import *


def par(fn,items):
    with concurrent.futures.ThreadPoolExecutor(len(items)) as pool:
        return list(pool.map(fn,items))
def rows(path):
    return [json.loads(l) for l in path.read_text().splitlines(keepends=True) if l.endswith("\n")]
def pods_by_slot(slot):
    return {p["spec"]["nodeName"]:p for p in podlist() if p["metadata"]["labels"]["demo-slot"]==str(slot)}
def info(p):
    m=p["metadata"];c=p["status"]["containerStatuses"][0]
    return {"uid":m["uid"],"name":m["name"],"node":p["spec"]["nodeName"],"slot":m["labels"]["demo-slot"],
            "deleting":m.get("deletionTimestamp"),"ready":c["ready"],"imageID":c["imageID"],
            "containerID":c["containerID"],"restarts":c["restartCount"]}
def name(p):return p["metadata"]["name"]
def pins(app):return f"spiffe://cluster.local/ns/{NS}/sa/{app}"
def member_state(p,app):
    r=subprocess.run([*K,"-n","kube-system","exec",p,"--","/demo/ctl","state"],capture_output=True,text=True,timeout=20)
    if r.returncode:return None
    d=json.loads(r.stdout)
    ids=[c["identity"] for c in d["certificates"] if c.get("state")=="Available" and c.get("certChain") and c.get("rootCerts")]
    ws=d.get("workloads",{})
    vals=ws.values() if isinstance(ws,dict) else ws
    if not any(w.get("name")==app and w.get("namespace")==NS for w in vals) or pins(app) not in ids:return None
    return {"localWorkload":app,"cachedIdentities":ids,"workloadCount":len(ws),"nativeInpod":d.get("workloadState",{}) if isinstance(d.get("workloadState"),list) else None}
def listen_rows(app,pods):
    table=exe(app,"cat","/proc/net/tcp","/proc/net/tcp6")
    # TCP state 0A is LISTEN. These are exact local addresses in this workload's network namespace.
    byino={l.split()[9]:l.split()[1] for l in table.splitlines() if len(l.split())>9 and l.split()[3]=="0A"}
    return {n:{i:byino[i] for i in fds.split() if i in byino} for n,fds in
            zip(pods,par(lambda p:ctl(p,"listeners"),pods))}
def health(p):
    r=subprocess.run([*K,"-n","kube-system","exec",p,"--","/demo/ctl","ready"],capture_output=True,text=True,timeout=15)
    return {"code":r.returncode,"body":r.stdout.strip()}
def start_logs(p,d):
    return subprocess.Popen([*K,"-n","kube-system","logs","-f",p,"-c","istio-proxy","--since=1s"],
        stdout=(d/f"{p}.log").open("w"),stderr=(d/f"{p}.stderr").open("w"))
def bin_versions():
    ps=[p for p in get("-n","kube-system","pods","-l","k8s-app=cilium")["items"] if not p["metadata"].get("deletionTimestamp")]
    return {p["spec"]["nodeName"]:b.strip() for p,b in zip(ps,par(lambda p:k("-n","kube-system","exec",name(p),"-c","cilium-agent","--","cilium-dbg","version"),ps))}
def success_bounds(d,apps):
    return {a:{m:sum(e["event"]=="ok" and e["mode"]==m for e in rows(d/f"{a}.jsonl")) for m in ("fresh","stream")} for a in apps}
def close_mode(run,mode,apps):
    par(lambda a:exe(a,"touch",f"/tmp/{run}-{mode}-stop"),apps)
def iso():return datetime.datetime.now(datetime.timezone.utc).isoformat()


def run_demo(hold_past_deadline=False):
    nodes=guard(); apps=["alice","bob"]; workloads={a:get("-n",NS,"pod",a) for a in apps};nodeapp={p["spec"]["nodeName"]:a for a,p in workloads.items()}
    need(set(nodeapp)==set(nodes),"workloads not placed on both workers")
    history=json.loads(run("helm","history","cilium",*H,"-o","json"))
    expected="1.20.5" if hold_past_deadline else "1.20.4"
    need(history[-1]["status"]=="deployed" and history[-1]["chart"]=="cilium-"+expected,
         "this trial requires a healthy "+expected+" starting release"); initial=podlist()
    need(len(initial)==2 and len({p["metadata"]["labels"]["demo-slot"] for p in initial})==1 and all(info(p)["ready"] for p in initial),"baseline proxies incomplete")
    slot=int(initial[0]["metadata"]["labels"]["demo-slot"]); new=1-slot
    bootstrap=any(e.get("name")=="DEMO_BOOTSTRAP" and e.get("value")=="true" for e in initial[0]["spec"]["containers"][0]["env"])
    oldpods={p["spec"]["nodeName"]:p for p in initial};opts=prepare("1.20.5",new,False);agentopts=prepare("1.20.5",slot,bootstrap)
    rid=uuid.uuid4().hex;d=LAB/"runs"/rid;d.mkdir(parents=True)
    print("RUN",rid,flush=True)
    baseline={"proxies":[info(p) for p in initial],"helm":history[-1],"agents":bin_versions(),
              "workloads":{a:{"ip":p["status"]["podIP"],"uid":p["metadata"]["uid"],"node":p["spec"]["nodeName"]} for a,p in workloads.items()}}
    need(set(baseline["agents"])==set(nodes) and all("Daemon: "+expected in v for v in baseline["agents"].values()),
         "unexpected starting daemon versions")
    save(d/"baseline.json",baseline)
    logs=[start_logs(name(p),d) for p in initial]
    clients={};phases=[];stopped=False;started=time.monotonic()
    def mark(event,**values):
        x=dict(event=event,utc=iso(),elapsed=round(time.monotonic()-started,3),samples=success_bounds(d,apps),**values)
        phases.append(x);save(d/"phases.json",phases);print(event,round(time.monotonic()-started,1),flush=True)
    try:
        for i,a in enumerate(apps):
            clients[a]=subprocess.Popen([*K,"-n",NS,"exec",a,"--","python3","/code/traffic.py","sample",rid,a,
                workloads[apps[1-i]]["status"]["podIP"]],stdout=(d/f"{a}.jsonl").open("w"),stderr=(d/f"{a}.stderr").open("w"))
        wait(lambda:all(min(counts.values())>=8 for counts in success_bounds(d,apps).values()),40)
        mark("before-upgrade")
        # Do not let an agent restart invalidate the readiness of retiring proxies during a DS update.
        if history[-1]["chart"]=="cilium-1.20.4":
            print(run("helm","upgrade",*agentopts,"--wait","--timeout","4m"),flush=True)
            now=podlist()
            need({info(x)["uid"] for x in now}=={info(x)["uid"] for x in initial} and all(info(x)["ready"] for x in now),"agent-only phase replaced proxies")
        mark("agents-ready",agents=bin_versions())
        par(lambda p:ctl(name(p),"arm"),initial)
        # Helm waits for agents separately below; waiting for the DS here would deadlock the deliberate admission gate.
        print(run("helm","upgrade",*opts,"--wait=hookOnly"),flush=True)
        k("-n","kube-system","rollout","status","ds/cilium","--timeout=240s")
        seen=set()
        for _ in nodes:
            p=wait(lambda:next((p for n,p in pods_by_slot(new).items() if n not in seen and p["status"].get("phase")=="Running"),None),180)
            node=p["spec"]["nodeName"];app=nodeapp[node];o=name(oldpods[node]);n=name(p);seen.add(node)
            newwarm=wait(lambda:member_state(n,app),100)
            h=health(n);need(h["code"]!=0 and "not ready" in h["body"],"new proxy was not demonstrably unready at its own endpoint")
            maps=listen_rows(app,[o,n]);need(bool(maps[o]) and not maps[n],f"old listeners missing or cold proxy listening: {maps}")
            oldhealth=health(o);need(oldhealth["code"]==0,"old process not ready")
            mark("withheld",node=node,old=o,new=n,warm=newwarm,oldHealth=oldhealth,newHealth=h,listeners=maps)
            cnt=success_bounds(d,apps);time.sleep(8)
            need(all(success_bounds(d,apps)[a]["fresh"]>=cnt[a]["fresh"]+20 for a in apps),"no fresh traffic during hold")
            ctl(o,"retire");ctl(n,"activate")
            wait(lambda:health(n)["code"]==0,30)
            maps=listen_rows(app,[o,n]);shared=set(maps[o].values())&set(maps[n].values())
            need(len(shared)>=2 and set(maps[o]).isdisjoint(maps[n]),f"no distinct overlapping workload listeners: {maps}")
            mark("overlap",node=node,old=o,new=n,shared=sorted(shared),listeners=maps,newHealth=health(n))
            departing=wait(lambda:next((q for q in podlist() if name(q)==o and q["metadata"].get("deletionTimestamp")),None),80)
            ctl(o,"drain-ok")
            wait(lambda:'received signal SIGTERM' in (d/f"{o}.log").read_text(),12)
            mark("old-terminating",node=node,old=info(departing),new=n)
            if not stopped:
                # The long-lived flows were established by the old processes. Keep them busy while
                # fresh connects move, then close normally before the finite termination deadline.
                cnt=success_bounds(d,apps);time.sleep(8)
                need(all(success_bounds(d,apps)[a]["stream"]>=cnt[a]["stream"]+20 for a in apps),"pre-existing stream broke in drain")
                mark("release-established-streams",node=node,heldPastDeadline="alice" if hold_past_deadline else None)
                close_mode(rid,"stream",["bob"] if hold_past_deadline else apps);stopped=True
            wait(lambda:not any(name(q)==o for q in podlist()),145)
            mark("old-exited",node=node,old=o,new=n)
        k("-n","kube-system","rollout","status","ds/ztunnel-cilium","--timeout=150s")
        time.sleep(5)
        final=[info(p) for p in podlist()];agents=bin_versions()
        need(len(final)==2 and all(x["ready"] and x["restarts"]==0 and x["slot"]==str(new) for x in final) and
             all("Daemon: 1.20.5" in v for v in agents.values()),"replacement or daemon upgrade incomplete")
        save(d/"after.json",{"proxies":final,"agents":agents,"helm":json.loads(run("helm","history","cilium",*H,"-o","json"))[-1]})
        mark("finished")
    finally:
        close_mode(rid,"stream",apps);close_mode(rid,"fresh",apps)
        for a,p in clients.items():p.wait(timeout=15)
        for a in apps:
            receipts=[json.loads(line) for line in k("-n",NS,"logs",a).splitlines() if rid in line]
            save(d/f"{a}-receipts.json",receipts)
        time.sleep(1)
        for p in pods_by_slot(new).values():
            (d/f"{name(p)}.log").write_text(k("-n","kube-system","logs",name(p),"-c","istio-proxy"))
        for proc in logs:
            if proc.poll() is None:proc.terminate()
            proc.wait(timeout=5)
    return d

if __name__=="__main__":
    print(run_demo())
