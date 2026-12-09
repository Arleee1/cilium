"""Re-admit a recreated steady-state demo pod, never make an overlapping rollout decision."""
from surge import *


if __name__=="__main__":
    nodes=guard();pods=podlist()
    need(len(pods)==2 and len({p["metadata"]["labels"]["demo-slot"] for p in pods})==1 and
         {p["spec"]["nodeName"] for p in pods}==set(nodes) and
         not any(p["metadata"].get("deletionTimestamp") for p in pods),
         "do not use steady-state recovery during a rollout")
    subjects={get("-n",NS,"pod",app)["spec"]["nodeName"]:app for app in ("alice","bob")}
    for p in pods:
        n=name(p);app=subjects[p["spec"]["nodeName"]]
        if health(n)["code"]==0:print(n,"already ready");continue
        wait(lambda:member_state(n,app),90)
        need(not listen_rows(app,[n])[n],"unready pod already owns workload listeners: inspect, do not re-admit")
        ctl(n,"activate");wait(lambda:health(n)["code"]==0,30)
        print(n,"admitted after verifying its local workload and certificate")
