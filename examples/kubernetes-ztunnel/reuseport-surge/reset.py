"""Unmeasured maintenance reset to .4. May interrupt traffic. Never run alongside surge.py."""
from surge import *


def reset():
    nodes=guard(); ps=podlist()
    need(len(ps)==2 and len({info(p)["slot"] for p in ps})==1 and all(info(p)["ready"] for p in ps),"expect healthy steady state")
    slot=1-int(info(ps[0])["slot"]);opts=prepare("1.20.4",slot,False)
    if not k("-n","kube-system","get","configmap",toolname(),"--ignore-not-found"):
        create({"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":toolname(),"namespace":"kube-system"},"immutable":True,
                "binaryData":{"ctl":base64.b64encode((LAB/"ctl").read_bytes()).decode()}})
    need(get("-n","kube-system","cm",toolname())["binaryData"]["ctl"]==base64.b64encode((LAB/"ctl").read_bytes()).decode(),"helper hash mismatch")
    print(run("helm","upgrade",*opts,"--server-side=false","--set","encryption.ztunnel.updateStrategy.rollingUpdate.maxSurge=0,encryption.ztunnel.updateStrategy.rollingUpdate.maxUnavailable=1","--wait=hookOnly"),flush=True)
    k("-n","kube-system","rollout","status","ds/cilium","--timeout=240s")
    apps={get("-n",NS,"pod",app)["spec"]["nodeName"]:app for app in ("alice","bob")}
    done=set()
    for _ in nodes:
        p=wait(lambda:next((p for node,p in pods_by_slot(slot).items() if node not in done and p["status"].get("phase")=="Running"),None),180)
        node=p["spec"]["nodeName"];n=name(p);app=apps[node];wait(lambda:member_state(n,app),100)
        need(not listen_rows(app,[n])[n],"unadmitted reset proxy already listening")
        ctl(n,"activate");wait(lambda:health(n)["code"]==0,30);done.add(node);print("Warm .4 baseline admitted:",n,flush=True)
    k("-n","kube-system","rollout","status","ds/ztunnel-cilium","--timeout=140s")
    print(run("helm","upgrade",*opts,"--wait","--timeout","4m"),flush=True)
    need(all("Daemon: 1.20.4" in v for v in bin_versions().values()) and len(pods_by_slot(slot))==2,"reset failed")
    print("Both .4 binaries ready; surge strategy restored",flush=True)
if __name__=="__main__":reset()
