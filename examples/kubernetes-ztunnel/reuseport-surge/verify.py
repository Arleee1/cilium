import collections
import json
import sys
from pathlib import Path
from datetime import datetime

def need(a,b):
    if not a:raise RuntimeError(b)
def iso(s):return datetime.fromisoformat(s.replace("Z","+00:00")).timestamp()
def proof(d):
    read=lambda n:json.loads((d/n).read_text()); b=read("baseline.json");a=read("after.json");ph=read("phases.json")
    old={x["node"]:x for x in b["proxies"]}; new={x["node"]:x for x in a["proxies"]}; ws=b["workloads"]
    need(b["helm"]["chart"]=="cilium-1.20.4" and a["helm"]["chart"]=="cilium-1.20.5" and
         set(b["agents"])==set(old) and all("Daemon: 1.20.4" in v for v in b["agents"].values()),"not a .4 to .5 upgrade")
    need(len(ws)==2 and len({w["node"] for w in ws.values()})==2,"workloads not distinct cross-node")
    need(old.keys()==new.keys() and all(old[node]["uid"]!=p["uid"] and old[node]["containerID"]!=p["containerID"] and
         p["restarts"]==0 and p["ready"] and p["imageID"]==old[node]["imageID"] for node,p in new.items()), "bad actual replacements")
    need(a["helm"]["status"]=="deployed" and len(a["agents"])==2 and all("Daemon: 1.20.5" in v for v in a["agents"].values()),"not healthy .5")
    logs={}
    for p in list(old.values())+list(new.values()):
        lines=(d/(p["name"]+".log")).read_text().splitlines()
        logs[p["name"]]=[json.loads(s) for s in lines if s.startswith("{") and '"access"' in s]
    result={"run":d.name,"startChart":b["helm"]["chart"],"endChart":a["helm"]["chart"],"revision":a["helm"]["revision"],"workers":[],
            "directions":{},"failures":0,"applicationRetries":0,"streamReconnects":0}
    for node in old:
        held=next(x for x in ph if x["event"]=="withheld" and x["node"]==node)
        multi=next(x for x in ph if x["event"]=="overlap" and x["node"]==node)
        drain=next(x for x in ph if x["event"]=="old-terminating" and x["node"]==node)
        gone=next(x for x in ph if x["event"]=="old-exited" and x["node"]==node)
        need(held["newHealth"]["code"]!=0 and held["oldHealth"]["code"]==0 and not held["listeners"][new[node]["name"]]
             and multi["newHealth"]["code"]==0 and len(multi["shared"])>=2,"gate/overlap evidence invalid")
        result["workers"].append({"node":node,"oldUID":old[node]["uid"],"newUID":new[node]["uid"],"imageID":new[node]["imageID"],
            "restartCount":new[node]["restarts"],"sharedListenAddresses":multi["shared"],"holdToOverlapSec":round(multi["elapsed"]-held["elapsed"],2),
            "observedTerminatingToAbsentSec":round(gone["elapsed"]-drain["elapsed"],2)})
    for source in ws:
        dest=next(k for k in ws if k!=source); node=ws[source]["node"]
        rows=[json.loads(l) for l in (d/f"{source}.jsonl").read_text().splitlines()]
        need(not any(e["event"]=="failure" for e in rows),source+" application failure")
        got=[e for e in rows if e["event"]=="ok"]; rec=read(dest+"-receipts.json")
        need(collections.Counter((e["token"],e["cid"]) for e in got)==collections.Counter((e["token"],e["cid"]) for e in rec),source+" server receipt mismatch")
        sums={}
        for mode,port in (("fresh",18080),("stream",18081)):
            s=[e for e in got if e["mode"]==mode]
            need([e["seq"] for e in s]==list(range(1,len(s)+1)), mode+" sequence gap")
            need(len({e["cid"] for e in s})==(len(s) if mode=="fresh" else 1),mode+" wrong server accept count")
            need(any(e["event"]=="finish" and e["mode"]==mode and e["seq"]==len(s) for e in rows),mode+" no clean client finish")
            if mode=="stream":need(len({e["source"] for e in s})==1,"stream changed socket")
            groups=[[v] for v in s] if mode=="fresh" else [s]
            counts={}; byproxy={}; inbound_peers=set()
            for direction,at in (("outbound",node),("inbound",ws[dest]["node"])):
                pairs=[(p,ev) for p in (old[at]["name"],new[at]["name"]) for ev in logs[p] if ev.get("direction")==direction and
                       ev.get("dst.hbone_addr")==f"{ws[dest]['ip']}:{port}" and s[0]["t"]-1<iso(ev["time"])<s[-1]["t"]+4]
                need(len(pairs)==len(groups),f"{source} {mode} {direction}: {len(pairs)} access records for {len(groups)} connections")
                for p,e in pairs:
                    need(not e.get("error") and e.get("message")=="connection complete" and
                         e.get("src.identity")==f"spiffe://cluster.local/ns/reuse-demo/sa/{source}" and
                         e.get("dst.identity")==f"spiffe://cluster.local/ns/reuse-demo/sa/{dest}",f"{p}: unauthenticated/failed")
                def size(g):return tuple(sorted([sum(len(e["token"])+1 for e in g),sum(len(e["token"])+len(e["cid"])+2 for e in g)]))
                need(collections.Counter(size(g) for g in groups)==collections.Counter(tuple(sorted((int(e["bytes_sent"]),int(e["bytes_recv"])))) for _,e in pairs),
                     "HBONE byte counts differ from application frames")
                if direction=="outbound":
                    need(collections.Counter(g[0]["source"] for g in groups)==collections.Counter(e["src.addr"] for _,e in pairs),"wrong outbound sockets")
                    byproxy={p:{e["src.addr"] for n,e in pairs if n==p} for p in (old[at]["name"],new[at]["name"])}
                counts[direction]=dict(collections.Counter(p for p,_ in pairs))
                if direction=="inbound":inbound_peers={e["src.addr"] for _,e in pairs}
            summary={"receipts":len(s),"maxRoundTripMs":max(e["ms"] for e in s),"maxDeliveryGapMs":round(max(y["t"]-x["t"] for x,y in zip(s,s[1:]))*1000,3),
                     "connections":len(groups),"hboneCompletionsByProxy":counts,"distinctInboundPeerTuples":len(inbound_peers)}
            if mode=="stream":
                summary.update(clientSocket=s[0]["source"],serverConnectionID=s[0]["cid"])
                need(list(counts["outbound"])==[old[node]["name"]] and list(counts["inbound"])==[old[ws[dest]["node"]]["name"]],"persistent stream did not finish through its original proxies")
            else:
                held=next(e for e in ph if e["event"]=="withheld" and e["node"]==node)
                drain=next(e for e in ph if e["event"]=="old-terminating" and e["node"]==node)
                end=next((e for e in ph if e["event"]=="release-established-streams" and e["node"]==node),None)
                # The first rollout node has a guaranteed bounded hold while both processes are alive.
                during=s[held["samples"][source]["fresh"]+1:held["samples"][source]["fresh"]+19]
                need(len(during)==18 and all(e["source"] in byproxy[old[node]["name"]] for e in during),"traffic during cold hold not attributed to old")
                if end:
                    during=s[drain["samples"][source]["fresh"]+2:end["samples"][source]["fresh"]-1]
                    need(len(during)>=8 and all(e["source"] in byproxy[new[node]["name"]] and e["source"] not in byproxy[old[node]["name"]] for e in during),
                         "not all sampled fresh connections reached the new process during old drain")
                    summary["freshAttributedToNewWhileOldDraining"]=len(during)
            sums[mode]=summary
        result["directions"][source+"->"+dest]=sums
    result["verdict"]="PASS"
    print(json.dumps(result,indent=2));(d/"verified.json").write_text(json.dumps(result,indent=2)+"\n")
if __name__=="__main__":proof(Path(sys.argv[1]))
