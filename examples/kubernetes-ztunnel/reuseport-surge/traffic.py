# This file was not reviewed by a human before submission
import concurrent.futures
import json
import os
from pathlib import Path
import socket
import socketserver
import subprocess
import sys
import threading
import time
import uuid

lock=threading.Lock()
def emit(**e):
    with lock: print(json.dumps(dict(e,t=time.time())),flush=True)

class Echo(socketserver.StreamRequestHandler):
    def handle(self):
        cid=uuid.uuid4().hex
        for line in self.rfile:
            token=line.decode().strip()
            emit(event="receipt",token=token,cid=cid,port=self.server.server_address[1])
            self.wfile.write(f"{token} {cid}\n".encode())

def samples(run,name,ip,mode):
    s=f=cid=None
    seq=0
    due=time.monotonic()
    while not os.path.exists(f"/tmp/{run}-{mode}-stop"):
        seq+=1
        if seq>3600: raise RuntimeError("12-minute sample budget exhausted")
        token=f"{run}:{name}:{mode}:{seq}"
        start=time.monotonic()
        try:
            if s is None:
                s=socket.socket();s.settimeout(2)
                s.connect((ip,18080 if mode=="fresh" else 18081));f=s.makefile("rb")
            source="%s:%d"%s.getsockname()
            s.sendall((token+"\n").encode())
            frame=f.readline()
            if not frame: raise EOFError("peer EOF")
            reply,c=frame.decode().strip().split()
            if reply!=token or (mode=="stream" and cid and cid!=c): raise ValueError("receipt mismatch")
            cid=c;emit(event="ok",token=token,mode=mode,seq=seq,cid=cid,source=source,ms=round(1000*(time.monotonic()-start),3))
        except (EOFError,ValueError,OSError) as exc:
            emit(event="failure",mode=mode,token=token,seq=seq,error=str(exc))
            if mode=="stream":return
        finally:
            if mode=="fresh":
                if f: f.close()
                if s: s.close()
                s=f=None
        due+=.25;time.sleep(max(0,due-time.monotonic()))
    if f:f.close()
    if s:s.close()
    emit(event="finish",mode=mode,seq=seq,cid=cid)

def run_dir(run):
    return Path("/tmp")/("reuse-"+uuid.UUID(run).hex)

def supervise():
    # The sampler belongs to the fixture, not a long-lived kubectl exec connection.
    while True:
        for request in Path("/tmp").glob("reuse-*/start"):
            args=json.loads(request.read_text()); request.unlink()
            d=request.parent
            with (d/"samples").open("w") as out,(d/"errors").open("w") as err:
                proc=subprocess.run([sys.executable,__file__,"sample",*args],stdout=out,stderr=err)
            (d/"exit").write_text(str(proc.returncode))
        time.sleep(.25)

if __name__=="__main__":
    if sys.argv[1]=="serve":
        threading.Thread(target=supervise,daemon=True).start()
        servers=[socketserver.ThreadingTCPServer(("",p),Echo) for p in (18080,18081)]
        threading.Thread(target=servers[0].serve_forever,daemon=True).start();servers[1].serve_forever()
    elif sys.argv[1]=="launch":
        d=run_dir(sys.argv[2]);d.mkdir()
        (d/"samples").touch()
        (d/"request").write_text(json.dumps(sys.argv[2:]))
        (d/"request").rename(d/"start")
    elif sys.argv[1]=="counts":
        counts={"fresh":0,"stream":0}
        with (run_dir(sys.argv[2])/"samples").open() as f:
            for line in f:
                if line.endswith("\n"):
                    e=json.loads(line)
                    if e["event"]=="ok": counts[e["mode"]]+=1
        print(json.dumps(counts))
    else:
        with concurrent.futures.ThreadPoolExecutor(2) as pool:
            jobs=[pool.submit(samples,*sys.argv[2:],m) for m in ("fresh","stream")]
            for job in jobs:job.result()
