# go-sandbox

在 Go 服务中运行受文件和网络策略限制的子进程。进程内复用一个 `Runner` 即可共享并发和排队额度。库使用 Go 标准库，支持 Linux 和 macOS。这里的独立示例使用本地 module 路径 `example.com/go-sandbox`。

## 从另一个服务导入

需要 Go 1.25 或更新版本。在业务服务的 `go.mod` 中添加以下内容，将相对目录改为本地的库目录：

```go
require example.com/go-sandbox v0.0.0
replace example.com/go-sandbox => ../go-sandbox
```

[完整的独立服务示例](examples/service/main.go) 自带 go.mod。执行以下命令可以验证当前宿主的后端：

```sh
cd examples/service
go run .
```

示例创建私有会话，上传输入文件，连续执行两个命令，从工作区读回结果，然后销毁会话。如果服务已经有自己的工作目录，可以直接调用 `Runner.Run`：

```go
runner, err := sandbox.New(sandbox.Config{
    Profiles: map[string]sandbox.Profile{
        "read": {Program: "/bin/cat", Args: []string{"input.txt"}},
    },
})
if err != nil {
    return err
}
defer runner.Close()

result, err := runner.Run(ctx,
    sandbox.Request{Profile: "read", Workspace: workspace},
    sandbox.Streams{Stdout: stdout, Stderr: stderr},
)
```

`Workspace` 是服务已经授权的绝对目录。子进程在此处工作，写入直接保留。分配独立的工作目录可隔离不同任务的文件。宿主应控制这些目录的父目录、工具链和配置。程序从固定 profile 中选择。若 profile 设置 `AllowArgs: true`，调用方可以通过 `Request.Args` 追加逐项传递的参数。对 shell、解释器和编译工具开放参数也会允许执行它们支持的代码。工具链依赖可在 `Profile.ReadOnly` 中显式授权。

## 托管一个完整的沙箱会话

服务启动时创建一个 `Runner` 和一个 `Manager`。同一服务内的会话共用执行队列和并发预算。用 `Manager.Create` 为每项业务创建一个空的私有工作区。命令之间保留文件，每次执行都启动新进程。下面假设 `runner` 配置了名为 `read` 的 profile，执行 `/bin/cat input.txt`。

```go
manager, err := sandbox.NewManager(runner, sandbox.ManagerOptions{})
if err != nil {
    return err
}
defer manager.Close()

session, err := manager.Create(ctx)
if err != nil {
    return err
}
defer session.Close()
_, err = session.WriteFile(ctx, "input.txt", strings.NewReader("hello\n"))
if err != nil {
    return err
}
result, err := session.Run(ctx, "read", nil, sandbox.Streams{Stdout: stdout})
if err != nil {
    return err
}
if result.ExitCode != 0 {
    return fmt.Errorf("read exited with code %d", result.ExitCode)
}
```

- **文件**：用 `WriteFile`、`ReadFile` 传输工作区中的相对路径。上传使用同目录临时文件和原子替换，中途失败会保留原文件。传输只接受普通文件，拒绝符号链接、多硬链接和 FIFO。自定义流需要让阻塞的读写能够响应取消。
- **容量**：默认最多 8 个会话，绝对生命周期 15 分钟，单次文件传输上限 8 MiB。同一会话的命令和文件操作串行，重叠调用返回 `ErrBusy`。空闲会话占一个会话名额，只有执行命令才占 runner 的执行名额。总磁盘用量由文件系统或卷的配额限制。
- **关闭**：可通过 `Lookup(id)` 找到本 manager 的活跃会话。到期或 `Close()` 会取消正在执行的操作、等待收尾并删除其工作区。正式服务应检查关闭错误，并先关闭 manager，再关闭 runner。
- **重启**：需要自动清理异常退出遗留的工作区时，配置 `ManagerOptions.BaseDir`，指定服务账号拥有、其他账号不可写的现有目录，使用支持 flock 的本地文件系统。启动时检查目录标记和实例锁，只回收已退出实例的工作区。会话 ID 随进程结束失效。若使用默认系统临时目录，正常退出会清理；进程被强制结束后的残留由宿主临时目录清理策略处理。
- **隔离范围**：给 base 目录分配独立位置，放在所有外部任务的可写工作区和额外读授权之外。每个 HTTP bearer 的持有者都能访问服务的全部会话；对多个用户开放时，由上层服务绑定用户与会话 ID 并授权。

## 在小容器内执行 Go 测试

服务端确定受信的工具链路径，例如用 `runtime.GOROOT()` 取得当前服务的工具链目录，或在部署配置中指定它。以下 profile 对包的构建并行度和测试并行度都设为 1：

```go
goTest := sandbox.Profile{
    Program: "/usr/bin/env",
    Args: []string{
        "GOMAXPROCS=1", "GOPROXY=off", "GOSUMDB=off",
        "GOTOOLCHAIN=local", "CGO_ENABLED=0", "GOROOT=" + goRoot,
        filepath.Join(goRoot, "bin", "go"), "test", "-p=1", "-parallel=1", "./...",
    },
    ReadOnly: []string{goRoot},
}
```

新任务的默认缓存随私有临时目录一起回收。带有外部依赖的项目需要提前 vendor 依赖，或配置一个显式授权的只读依赖缓存。

## 资源和错误

| 配置 | 默认值 | 行为 |
|---|---|---|
| MaxConcurrent | 1 | 每个 runner 同时执行的任务数 |
| MaxQueued | 4 | 队满返回 ErrBusy，设为 -1 可关闭等待 |
| MaxDuration | 2 分钟 | 取得执行名额后开始计时，调用者的 context 同时覆盖等待和执行 |
| MaxOutputBytes | 1 MiB | 两路输出共享额度，超限时继续排空并设置 Result.Truncated |
| Limits | 未设置 | 可在 Linux 请求 MemoryBytes、CPUPercent 和 PIDs 硬上限 |

用 `errors.Is` 区分 `ErrBusy`、`ErrClosed`、`context.Canceled` 和 `context.DeadlineExceeded`。进程退出后读取 `Result.ExitCode`，启动或后端故障通过 `error` 返回。两个输出 writer 的写入会串行执行，调用方应使用能及时返回的 writer。

同一 runner 的并发额度覆盖所有使用它的 goroutine。容器里有多个业务进程时，应在部署层计算总额度。Linux 上 100 个 CPU 百分点表示一核；从单并发开始，再根据代表性任务的 CPU 和峰值内存调整。工作区及临时文件使用宿主磁盘，磁盘容量由部署侧的卷配额控制。

## 平台后端

- **macOS** 使用系统的 `/usr/bin/sandbox-exec` 和默认拒绝的 Seatbelt profile。系统运行库、授权工作区、私有临时目录和显式读路径按策略可见，默认禁止网络连接。取消会终止任务所在进程组；自行离开该组的进程不在这项回收保证内。配置硬资源上限会返回 `ErrUnsupportedLimit`。Apple 已将此启动器标记为弃用。
- **Linux** 需要在受信 PATH 中安装 `nsjail`，宿主允许建立用户、PID、网络和挂载命名空间。工作目录挂载在 `/workspace`，私有临时目录在 `/tmp`；跨平台命令应使用工作目录相对路径。受限容器可能在启动第一个任务时拒绝创建命名空间。每任务硬配额需要宿主委派相应的 cgroup v2 控制器，可用服务环境变量 `SANDBOX_CGROUP_ROOT` 指向已经启用这些控制器的可写委派目录。当前 Linux 后端支持 amd64 和 arm64。
- 两端都使用独立的子进程环境。主服务持有的环境变量不会整份传入。通过固定 profile 授权的程序、工具链和工作区属于部署方选择的信任范围。

需要远程提交时，可启动使用同一个 Runner 的 [HTTP 服务](cmd/sandboxd/README.md)。直接导入库时只需根包。

## 验证

```sh
go test -race ./...
go vet ./...
```

Linux 平台测试在找到 nsjail 时运行实际命令。用于发布的 Linux 执行机应安装它并运行完整测试，在真实部署配置下验证命名空间和所需的 cgroup 配额。
