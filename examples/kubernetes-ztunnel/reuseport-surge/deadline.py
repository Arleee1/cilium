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
    need(release["heldPastDeadline"]=="alice","not a deadline trial")
    oldp=next(p["name"] for p in b["proxies"] if p["node"]==release["node"])
    oldlog=lines(d/(oldp+".log"))
    term=next(iso(e["time"]) for e in oldlog if e.get("message","").startswith("received signal SIGTERM"))
    actual=[e for e in oldlog if 115<iso(e["time"])-term<126 and
            any(x in (e.get("message","")+" "+e.get("error","")).lower() for x in ("drain","shut","terminat","clos"))]
    need(actual,"no process-side termination-window records")
    new={p["node"]:p for p in a["proxies"]}; old={p["node"]:p for p in b["proxies"]}
    need(set(new)==set(old) and all(new[n]["ready"] and new[n]["restarts"]==0 and new[n]["uid"]!=old[n]["uid"] for n in new),"incomplete final replacement")
    summary={"run":d.name,"revision":a["helm"]["revision"],"configuredDeadlineSeconds":120,
             "retiringPod":oldp,"actualDrainLog":[{"time":e["time"],"message":e.get("message"),"error":e.get("error")} for e in actual[:8]],
             "applications":{}}
    for who,other in (("alice","bob"),("bob","alice")):
        e=lines(d/(who+".jsonl"));s=[x for x in e if x["event"]=="ok" and x["mode"]=="stream"]
        f=[x for x in e if x["event"]=="ok" and x["mode"]=="fresh"]
        need(not any(x["event"]=="failure" and x["mode"]=="fresh" for x in e),"fresh traffic failed")
        fail=[x for x in e if x["event"]=="failure" and x["mode"]=="stream"]
        need([x["seq"] for x in s]==list(range(1,len(s)+1)) and len({(x["cid"],x["source"]) for x in s})==1,"stream reconnected or sequence broken")
        need([x["seq"] for x in f]==list(range(1,len(f)+1)) and len({x["cid"] for x in f})==len(f),"wrong fresh receipts")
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
        v={"freshReceipts":len(f),"freshFailures":0,"authenticatedFreshConnections":peer,"streamEchoes":len(s),"streamReconnects":0,
           "clientSocket":s[0]["source"],"serverConnectionID":s[0]["cid"]}
        if who=="alice":
            need(len(fail)==1 and fail[0]["seq"]==len(s)+1 and 115<=fail[0]["t"]-term<=125,"missing deadline-bound loss")
            v.update(streamEnd="expected disconnect",secondsAfterSIGTERM=round(fail[0]["t"]-term,3),error=fail[0]["error"])
        else:
            need(not fail and any(x["event"]=="finish" and x["mode"]=="stream" for x in e),"control stream did not finish")
            v.update(streamEnd="voluntary finish")
        summary["applications"][who]=v
    summary["verdict"]="PASS: expected disconnect, not seamless stream migration"
    (d/"deadline-result.json").write_text(json.dumps(summary,indent=2)+"\n");print(json.dumps(summary,indent=2))

if __name__=="__main__":
    if len(sys.argv)>1: path=Path(sys.argv[1])
    else:
        from surge import run_demo
        path=run_demo(hold_past_deadline=True)
    verify_deadline(path)
