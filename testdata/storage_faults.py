"""让 Linux 的卷事务在实际系统调用上失败，仅追踪本测试启动的线程。"""
import os
import re
import signal
import shutil
import subprocess
import sys
import tempfile
import uuid
from collections import Counter
from pathlib import Path

binary, temp = sys.argv[1:]
trace_dir = Path(temp)
calls = "%file,flock,getdents64,fstat"
# 只选择需要向调用方报告失败的操作。basename 匹配每次重新生成的目录。
cases = {
    "upload": [
        ("openat", r"\.sandbox-upload-"),
        ("rename", r"\.sandbox-upload-"),
    ],
    "download": [
        ("openat", r'"artifact", O_RDONLY'),
        ("fstat", r"/artifact>"),
    ],
    "script": [("openat", r"\.sandbox-upload-")],
    "runner": [("stat", r"/sessions/[A-Z2-7]+\""), ("mkdir", r"/sandbox-run-")],
    "manager-close": [("unlink",r"/sessions/[A-Z2-7]+\"")],
    "unlock": [
        ("openat",r'"(?:inner|readonly)", O_RDONLY'),
        ("getdents64",r"/outer/inner>"),
        ("fchmodat",r'"readonly'),
    ],
    "create": [
        ("flock", r"LOCK_EX"),
        ("openat", r"/\.go-sandbox-init-[^/>,\"]+\", O_RDONLY"),
        ("openat", r"/\.go-sandbox-init-[^/]+/\.owner\", O_WRONLY"),
        ("rename", r"/\.go-sandbox-init-"),
        ("getdents64", r"/\.go-sandbox-sessions-v1>"),
        ("mkdir", r"/instance-[0-9]+\","),
        ("openat", r"/instance-[0-9]+\", O_RDONLY"),
        ("openat", r"/instance-[0-9]+/\.owner\", O_WRONLY"),
        ("mkdir", r"/sessions\","),
        ("stat", r"\.go-sandbox-sessions-v1/\.owner\","),
        ("openat", r"\.go-sandbox-sessions-v1/\.owner\", O_RDONLY"),
    ],
    "recover": [
        ("stat", r"/instance-[0-9]+\","),
        ("openat", r"/instance-[0-9]+\", O_RDONLY"),
        ("flock", r"LOCK_EX\|LOCK_NB"),
        ("stat", r"/instance-[0-9]+/\.owner\","),
        ("openat", r"/instance-[0-9]+/\.owner\", O_RDONLY"),
    ],
    "remove": [
        ("stat", r"/instance-[0-9]+\","),
        ("openat", r"/instance-[0-9]+\", O_RDONLY"),
        ("getdents64", r"/instance-[0-9]+>"),
        ("unlink", r"/instance-[0-9]+/\.owner\","),
    ],
}
aliases = {"stat": {"newfstatat","fstatat64","stat","lstat","statx"},
           "rename": {"renameat","renameat2","rename"}, "unlink":{"unlink","unlinkat"},
           "mkdir": {"mkdirat","mkdir"}}

def execute(scenario, injection=None, errno="EIO"):
    with tempfile.TemporaryDirectory(dir=temp) as path:
        env = dict(os.environ, GO_SANDBOX_STORAGE_TEST_SCENARIO=scenario,
                   GO_SANDBOX_STORAGE_TEST_BASE=path, GORACE="atexit_sleep_ms=0")
        args = [binary, "-test.run=^TestStorageKernelFailureChild$"]
        if dest := env.get("SANDBOX_TEST_COVER_DIR"):
            args.append("-test.coverprofile="+str(Path(dest) / ("storage-"+uuid.uuid4().hex+".out")))
        with subprocess.Popen(args,env=env,stdin=subprocess.PIPE,stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT,text=True) as worker:
            line = worker.stdout.readline().strip()
            if not line.startswith("READY "):
                raise RuntimeError("启动测试进程失败 "+line)
            log = trace_dir / "trace.log"
            cmd = ["strace", "-yy", "-s", "4096", "-e", "trace="+calls, "-o", str(log)]
            if injection:
                name, index = injection
                cmd.extend(["-e", f"inject={name}:error={errno}:when={index}"+("+" if scenario=="manager-close" else "")])
            cmd.extend(["-p", line.split()[1]])
            with subprocess.Popen(cmd,stderr=subprocess.PIPE,text=True) as tracer:
                attached=tracer.stderr.readline()
                if "attached" not in attached:
                    worker.kill()
                    raise RuntimeError("无法附加存储测试进程 "+attached)
                worker.stdin.write("1"); worker.stdin.flush()
                result=worker.stdout.readline().strip()
                tracer.send_signal(signal.SIGINT)
                tracer.wait(timeout=5)
            worker.stdin.write("2"); worker.stdin.flush()
            if worker.wait(timeout=8) != 0:
                raise RuntimeError(result+" "+worker.stdout.read())
        trace=log.read_text()
        if injection and "(INJECTED)" not in trace:
            raise RuntimeError(f"未触发 {scenario} {injection}")
        if not injection and os.getenv("GO_SANDBOX_TEST_TRACE_LOGS"):
            shutil.copyfile(log,Path(os.environ["GO_SANDBOX_TEST_TRACE_LOGS"])/f"{scenario}.log")
        return result,trace

for scenario, selections in cases.items():
    result, log = execute(scenario)
    if result != "RESULT ok":
        raise RuntimeError(result)
    counts = Counter()
    targets = set()
    for line in log.splitlines():
        match=re.match(r"(\w+)\(",line)
        if not match:
            continue
        name=match[1]
        counts[name]+=1
        if " = -1 " in line:
            continue
        for category, pattern in selections:
            if name in aliases.get(category,{category}) and re.search(pattern,line):
                targets.add((name,counts[name]))
    if len(targets)<len(selections)//2:
        raise RuntimeError(f"没有识别出 {scenario} 的文件操作\n"+log)
    for target in sorted(targets):
        result,trace=execute(scenario,target)
        if scenario=="recover" and target[0]=="openat" and target[1]==1:
            gone,_=execute(scenario,target,"ENOENT")
            if gone!="RESULT ok":
                raise RuntimeError(f"已消失的实例无法回收 {gone}")
        if result!="RESULT EIO":
            raise RuntimeError(f"{scenario} {target}: {result}\n"+trace)
