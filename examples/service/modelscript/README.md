# 在 Go 项目中执行模型生成的脚本

业务服务在启动时准备解释器配置，创建一个 `Runner` 和一个 `Manager`，然后把每次模型响应交给 `execute`。示例的命令行从标准输入读取一条 JSON 消息。实际接入模型 SDK 时，可直接将结构化输出解码到相同的 Go 结构体。运行策略和依赖目录来自服务启动配置。[服务入口](main.go) · [Python 解释器配置](python.go)

## 运行 Python 和 Shell

从仓库根目录进入示例模块。Linux 需要已配置的 nsjail，Python 示例需要可用的 Python 3。Shell 使用 `/bin/sh` 的 POSIX 语法。

```sh
cd examples/service
demo_bin="$(mktemp -d)/sandbox-modelscript"
go build -o "$demo_bin" ./modelscript

"$demo_bin" <<'JSON'
{"language":"python","code":"import json\nprint(json.dumps({'total': sum([2, 3, 5])}))"}
JSON

"$demo_bin" <<'JSON'
{"language":"shell","code":"printf 'hello'; printf 'diagnostic' >&2; exit 7"}
JSON
```

第一条输出的 `stdout` 是 `{"total": 10}` 和换行。第二条返回 `{"exit_code":7,"stdout":"hello","stderr":"diagnostic","truncated":false}`，命令行进程也以 7 退出。业务层用脚本退出码判断成功与否，用 Go 的 `error` 区分沙箱启动、依赖安装、取消和超时等错误。需要取回生成文件时使用 `Manager.Create → Session.WriteFile → Session.Run → Session.ReadFile → Session.Close`。[会话与文件接口](../../../README.md#托管一个完整的沙箱会话)

## 准备 Python 依赖

下列命令演示两种部署方式，均使用 `packaging==24.2` 的纯 Python wheel。先在允许联网的构建环境运行一次下载。锁文件固定了发行版本和 wheel 的 SHA-256；有传递依赖的项目需逐一锁定依赖版本和哈希，并备齐匹配目标 Python、操作系统和架构的 wheel。

```sh
export SANDBOX_WHEELHOUSE="$(mktemp -d)"
chmod 755 "$SANDBOX_WHEELHOUSE"
cat > "$SANDBOX_WHEELHOUSE/requirements.txt" <<'LOCK'
packaging==24.2 --hash=sha256:09abb1bccd265c01f4a3aa3f7a7db064b36514d2cba19a2f694fe6150451a759
LOCK
python3 -m pip download --only-binary=:all: --require-hashes \
  -r "$SANDBOX_WHEELHOUSE/requirements.txt" -d "$SANDBOX_WHEELHOUSE"
```

### 常用包在部署时安装一次

在与运行环境兼容的构建镜像中安装依赖，将产物目录随服务镜像交付。设置 `SANDBOX_PYTHON_PACKAGES` 后，Python 脚本可以直接导入此目录中的包。并发任务共用这些只读文件，适合 CPU 和内存较少的容器。

```sh
export SANDBOX_PYTHON_PACKAGES="$(mktemp -d)"
chmod 755 "$SANDBOX_PYTHON_PACKAGES"
python3 -m pip install --no-index --only-binary=:all: --require-hashes --no-compile \
  --find-links "$SANDBOX_WHEELHOUSE" -r "$SANDBOX_WHEELHOUSE/requirements.txt" \
  --target "$SANDBOX_PYTHON_PACKAGES"

"$demo_bin" <<'JSON'
{"language":"python","code":"from packaging.version import Version\nprint(Version('2.10') > Version('2.9'))"}
JSON
```

输出中的 `stdout` 为 `True\n`。正式部署时将依赖目录放在镜像或管理员维护的只读卷上，位于沙箱工作区之外。这个示例将目录加入 Python 的模块搜索路径，保留标准库优先级。依赖启动时执行 `.pth` 文件或额外系统动态库的包，需要配套运行时配置。

### 每个任务用 pip 离线安装

将上一步的 wheel 目录连同 `requirements.txt` 部署到运行容器，用 `SANDBOX_WHEELHOUSE` 指向它。该目录由管理员管理。Linux 启动 nsjail 的进程需要能够遍历父目录，并读取 wheel 和锁文件。此模式需要运行容器的解释器能够加载 pip。

```sh
"$demo_bin" <<'JSON'
{"language":"python","dependencies":"project","code":"from packaging.version import Version\nprint(Version('2.10') > Version('2.9'))"}
JSON
```

业务服务创建私有会话，在里面用 pip 和 `--no-index --only-binary=:all: --require-hashes` 读取本地包，写入会话内的 `deps/`。安装成功后再执行脚本，退出时回收工作区及依赖。包缺失或哈希不匹配时，调用返回安装错误，脚本不会启动。模型消息只允许选择预设依赖组 `project`；新增依赖由部署方更新锁文件和 wheel 目录。[安装实现](packages.go)

## 部署参数

| 服务环境变量 | 用途 |
| --- | --- |
| `SANDBOX_PYTHON` | 受信 Python 可执行文件的绝对路径。Linux 默认 `/usr/bin/python3`。macOS 自动查找 Xcode 或 Command Line Tools 的 Python framework。 |
| `SANDBOX_PYTHON_READONLY` | 解释器运行所需的额外只读路径，Linux 和 macOS 以冒号分隔。自定义 Python 时按其安装布局授权标准库和动态库。 |
| `SANDBOX_PYTHON_PACKAGES` | 服务预装依赖的绝对目录，供普通 Python 模式读取。 |
| `SANDBOX_WHEELHOUSE` | 含 wheel 和锁文件的受信目录，启用 Python 的 `project` 依赖组。 |
| `SANDBOX_PIP_LIBRARY` | 可选，含 `pip/__main__.py` 的专用绝对目录，供安装阶段使用。默认由解释器通过 `-I -m pip` 加载 pip。 |

脚本正文按源文件传给解释器，模型返回的多行代码或引号都按原样保留。约定 `code` 字段只放源码；Markdown 代码围栏会被解释器当作源码。脚本默认断网，宿主服务的环境变量和模型密钥不传入子进程。

示例允许同时执行 1 个命令、排队 2 个，每条命令最多 15 秒，脚本正文及单次命令的标准输出和错误输出合计预算各为 64 KiB。安装和执行各占用一次命令预算。生产环境运行不受信脚本时，通过 Linux cgroup v2 的 `Limits` 配置 CPU、内存和 PID 硬上限，并为工作卷配置磁盘配额。例如，委派对应控制器后可设置 `sandbox.Limits{CPUPercent: 50, MemoryBytes: 256 << 20, PIDs: 32}`。macOS 后端没有这些硬配额，离线进程的取消回收范围为任务进程组。[平台和资源限制](../../../README.md#平台后端)
