# This file was not reviewed by a human before submission
import collections
import json
from pathlib import Path
import sys
from verify import need,iso

def verify_deadline(d):
    load=lambda n:json.loads((d/n).read_text())
    lines=lambda p:[json.loads(s) for s in p.read_text().splitlines() if s.startswith("{")]
    b=load("baseline.json");a=load("after.json");ph=load("phases.json")
    release=next(e for e in ph if e["event"]=="release-established-streams")
    held=release["heldPastDeadline"]
    need(held in b["workloads"] and b["workloads"][held]["node"]==release["node"],"not a deadline trial")
    oldp=next(p["name"] for p in b["proxies"] if p["node"]==release["node"])
    oldlog=lines(d/(oldp+".log"))
    term=next(iso(e["time"]) for e in oldlog if e.get("message","").startswith("received signal SIGTERM"))
    seconds=b["drainSeconds"]
    actual=[e for e in oldlog if e.get("message")=="drain duration expired with pending connections, forcefully shutting down"]
    need(actual and all(seconds-.1<=iso(e["time"])-term<=seconds+2 for e in actual),
         "native forced drain did not fire at its configured deadline")
    forced=iso(actual[0]["time"])
    new={p["node"]:p for p in a["proxies"]}; old={p["node"]:p for p in b["proxies"]}
    need(set(new)==set(old) and all(new[n]["ready"] and new[n]["restarts"]==0 and new[n]["uid"]!=old[n]["uid"] for n in new),"incomplete final replacement")
    summary={"run":d.name,"revision":a["helm"]["revision"],"configuredDeadlineSeconds":seconds,
             "retiringPod":oldp,"forceAfterSIGTERM":round(forced-term,3),"applications":{},"exits":[]}
    for node,p in old.items():
        n=p["name"]
        statuses={tuple(l.split()) for l in (d/(n+".exit")).read_text().splitlines() if l.strip()}
        need(len(statuses)==1,f"{n}: no unambiguous kubelet terminal container status: {statuses}")
        uid,cid,finished,code,reason=statuses.pop()
        need(uid==p["uid"] and cid==p["containerID"] and (code,reason)==("0","Completed"),
             f"{n}: old PID 1 did not exit cleanly: {cid} {code} {reason}")
        start=next(iso(e["time"]) for e in lines(d/(n+".log")) if e.get("message","").startswith("received signal SIGTERM"))
        phase=next(e for e in ph if e["event"]=="old-terminating" and e["node"]==node)
        grace_end=iso(phase["old"]["deleting"])
        need(phase["grace"]==p["graceSeconds"] and iso(finished)<grace_end and
             -1<=iso(finished)-start<=seconds+5 and (n!=oldp or iso(finished)>=forced-1),
             f"{n}: unexpected process finish time or grace")
        summary["exits"].append({"old":n,"oldUID":uid,"newUID":new[node]["uid"],"code":0,"finishedAt":finished,
            # Kubernetes Time serializes finishedAt to whole seconds. Do not report false precision.
            "exitSecondsAfterSIGTERMBounds":[round(max(iso(finished),forced if n==oldp else start)-start,3),
                                             round(iso(finished)+1-start,3)],
            "podGraceSeconds":phase["grace"],"graceRemainingAtLeastSeconds":grace_end-iso(finished)-1})
    for who,other in (("alice","bob"),("bob","alice")):
        e=lines(d/(who+".jsonl"));s=[x for x in e if x["event"]=="ok" and x["mode"]=="stream"]
        f=[x for x in e if x["event"]=="ok" and x["mode"]=="fresh"]
        need(not any(x["event"]=="failure" and x["mode"]=="fresh" for x in e),"fresh traffic failed")
        fail=[x for x in e if x["event"]=="failure" and x["mode"]=="stream"]
        need([x["seq"] for x in s]==list(range(1,len(s)+1)) and len({(x["cid"],x["source"]) for x in s})==1,"stream reconnected or sequence broken")
        need([x["seq"] for x in f]==list(range(1,len(f)+1)) and len({x["cid"] for x in f})==len(f),"wrong fresh receipts")
        need(any(x["event"]=="finish" and x["mode"]=="fresh" and x["seq"]==len(f) for x in e),
             "fresh sampler did not finish")
        gap=max(y["t"]-x["t"] for x,y in zip(f,f[1:]))
        need(gap<2,"fresh sampler went silent for an entire socket timeout")
        receipts=load(other+"-receipts.json");server=collections.Counter((x["token"],x["cid"]) for x in receipts)
        need(all(server[(x["token"],x["cid"])]==1 for x in s+f),"application nonce was not delivered exactly once")
        ws=b["workloads"];peer={}
        for direction,node in (("outbound",ws[who]["node"]),("inbound",ws[other]["node"])):
            records=[x for p in (old[node],new[node]) for x in lines(d/(p["name"]+".log")) if x.get("scope")=="access" and
                     x.get("direction")==direction and x.get("dst.hbone_addr")==ws[other]["ip"]+":18080"
                     and f[0]["t"]-1<iso(x["time"])<f[-1]["t"]+4]
            need(len(records)==len(f) and all(not x.get("error") and x.get("src.identity")==f"spiffe://cluster.local/ns/reuse-demo/sa/{who}" and
            x.get("dst.identity")==f"spiffe://cluster.local/ns/reuse-demo/sa/{other}" for x in records),"fresh HBONE identity/count")
            peer[direction]=len(records)
        if ws[who]["node"]==release["node"]:
            # Match each fresh client socket during drain to the replacement's outbound access log.
            during=[x for x in f if term+1<x["t"]<forced]
            out=[r for r in lines(d/(new[release["node"]]["name"]+".log")) if r.get("direction")=="outbound" and
                 r.get("dst.hbone_addr")==ws[other]["ip"]+":18080" and term<iso(r["time"])<forced+1]
            need(during and {x["source"] for x in during}<={r["src.addr"] for r in out},"new connects not attributed to replacement")
            summary["freshAttributedToReplacementDuringDrain"]=len(during)
        v={"freshReceipts":len(f),"freshFailures":0,"maxFreshGapMs":round(gap*1000,1),"authenticatedFreshConnections":peer,"streamEchoes":len(s),"streamReconnects":0,
           "clientSocket":s[0]["source"],"serverConnectionID":s[0]["cid"]}
        if who==held:
            need(len(fail)==1 and fail[0]["seq"]==len(s)+1 and fail[0]["error"]=="peer EOF" and
                 seconds-1<=fail[0]["t"]-term<=seconds+2 and forced-2<=s[-1]["t"]<=forced+1,
                 "held stream did not echo continuously until deadline-bound EOF")
            need(any(x.get("error")=="connection closed due to connection drain" and x.get("src.addr")==s[0]["source"] and
                     x.get("dst.hbone_addr")==ws[other]["ip"]+":18081" for x in oldlog),
                 "old proxy did not log the held application connection closing due to drain")
            v.update(streamEnd="expected EOF",secondsAfterSIGTERM=round(fail[0]["t"]-term,3),error=fail[0]["error"])
        else:
            finish=next(x["t"] for x in e if x["event"]=="finish" and x["mode"]=="stream")
            need(not fail and term<s[-1]["t"]<=finish<forced,"control stream did not finish voluntarily during drain")
            v.update(streamEnd="voluntary finish",secondsAfterSIGTERM=round(finish-term,3))
        summary["applications"][who]=v
    summary["verdict"]="PASS: expected disconnect, not seamless stream migration"
    (d/"deadline-result.json").write_text(json.dumps(summary,indent=2)+"\n");print(json.dumps(summary,indent=2))

if __name__=="__main__":
    if len(sys.argv)>1: path=Path(sys.argv[1])
    else:
        from surge import run_demo
        path=run_demo(hold_past_deadline=True)
    verify_deadline(path)
