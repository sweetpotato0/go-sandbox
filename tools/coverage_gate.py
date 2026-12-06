"""采集两个 Go 模块的原生测试覆盖率，并逐语句块检查双平台结果。"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parent.parent
MODULES = [ROOT, ROOT / "examples/service"]


def read_profile(path):
    blocks = {}
    lines = path.read_text().splitlines()
    if not lines or lines[0] not in ("mode: set", "mode: atomic", "mode: count"):
        raise ValueError(f"覆盖率文件格式错误 {path}")
    for line in lines[1:]:
        location, size, count = line.rsplit(" ", 2)
        merge(blocks, {location: (int(size), int(count) > 0)})
    if not blocks:
        raise ValueError(f"覆盖率文件为空 {path}")
    return blocks


def merge(out, blocks):
    for location, (size, covered) in blocks.items():
        old_size, old_hit = out.get(location, (size, False))
        if old_size != size:
            raise ValueError(f"代码与覆盖率记录不一致 {location}")
        out[location] = (size, covered or old_hit)


def summarize(blocks):
    return (sum(n for n, hit in blocks.values() if hit),
            sum(n for n, _ in blocks.values()))


def source_digest():
    sha = hashlib.sha256()
    for name in sorted(ROOT.rglob("*")):
        if name.suffix in (".go", ".whl") or name.name == "go.mod":
            sha.update(str(name.relative_to(ROOT)).encode() + b"\0")
            sha.update(hashlib.sha256(name.read_bytes()).digest())
    return sha.hexdigest()


def smoke(tmp, env):
    # 实际启动命令，使 main 的退出状态和标准输入输出也进入覆盖率。
    commands = [
        (MODULES[0], "./cmd/sandboxd", [(["-config", str(tmp / "missing")], "", 1)]),
        (MODULES[1], ".", [([], "", 0)]),
        (MODULES[1], "./runscript", [(["shell"], "exit 7", 7), ([], "", 2)]),
        (MODULES[1], "./report", [([], "[]", 0), ([], "{", 1)]),
        (MODULES[1], "./network", [([], "", 2), (["unknown"], "", 1), (["local-get"], "", 0)]),
    ]
    if platform.system() == "Linux":
        commands.append((MODULES[0], "./cmd/sandbox-net", [([], "", 125)]))
    for i, (module, pkg, cases) in enumerate(commands):
        exe = tmp / f"example-{i}"
        subprocess.run(["go", "build", "-cover", "-covermode=atomic", "-o", exe, pkg],
                       check=True, cwd=module, env=env)
        if module == MODULES[1] and pkg == ".":
            failed = subprocess.run([exe], capture_output=True, text=True,
                                    env=dict(env, TMPDIR=str(tmp / "missing-volume")))
            if failed.returncode != 1 or not failed.stderr:
                raise RuntimeError("演示服务应报告工作卷创建失败")
        for args, data, expected in cases:
            cp = subprocess.run([exe, *args], input=data, capture_output=True,
                                text=True, env=env, timeout=90)
            if cp.returncode != expected:
                raise RuntimeError(f"{pkg} {args} 返回 {cp.returncode}: {cp.stderr}")


def collect(out, race):
    os_name = platform.system().lower()
    if os_name not in ("linux", "darwin"):
        raise ValueError("需要原生 Linux 或 macOS")
    digest = source_digest()
    blocks = {}
    with tempfile.TemporaryDirectory() as scratch:
        tmp = Path(scratch)
        binary_data = tmp / "commands"
        binary_data.mkdir()
        children = tmp / "subprocess-profiles"
        children.mkdir()
        env = dict(os.environ, GOCOVERDIR=str(binary_data), SANDBOX_TEST_COVER_DIR=str(children))
        for module in MODULES:
            profile = tmp / "unit.out"
            flags = ["-race"] if race else []
            subprocess.run(["go", "vet", "./..."], check=True, cwd=module)
            subprocess.run(["go", "test", *flags, "-count=1", "-covermode=atomic",
                            "-coverprofile", profile, "./..."], cwd=module, env=env, check=True)
            merge(blocks, read_profile(profile))
        for child in children.glob("*.out"):
            merge(blocks, read_profile(child))
        smoke(tmp, env)
        profile = tmp / "commands.out"
        subprocess.run(["go", "tool", "covdata", "textfmt", "-i", binary_data,
                        "-o", profile], check=True)
        merge(blocks, read_profile(profile))
    if digest != source_digest():
        raise ValueError("测试期间源码发生变化，请重新采集")
    out.write_text(json.dumps(dict(os=os_name, source=digest, blocks=blocks)))
    print(os_name, *summarize(blocks), flush=True)


def check(paths):
    platforms = set()
    result = {}
    digest = source_digest()
    for path in paths:
        data = json.loads(path.read_text())
        if data["source"] != digest or not data["blocks"]:
            raise ValueError(f"源码不匹配或报告为空 {path}")
        platforms.add(data["os"])
        merge(result, data["blocks"])
    if platforms != {"darwin", "linux"}:
        raise ValueError("需要 Linux 和 macOS 两端的覆盖率记录")
    covered, total = summarize(result)
    for path, (size, hit) in sorted(result.items()):
        if size and not hit:
            print(f"未覆盖 {path} ({size})")
    print(f"双平台合计 {covered}/{total} ({100 * covered / total:.3f}%)")
    return 0 if covered == total else 1


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    c = sub.add_parser("collect")
    c.add_argument("out", type=Path)
    c.add_argument("--race", action="store_true")
    sub.add_parser("check").add_argument("profiles", nargs="+", type=Path)
    args = parser.parse_args()
    if args.command == "collect":
        collect(args.out, args.race)
    else:
        sys.exit(check(args.profiles))
