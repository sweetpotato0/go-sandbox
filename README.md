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

示例将输入写到任务目录，执行 `/bin/cat`，并把子进程的输出直接传回调用方。业务服务在启动时创建并保存 runner，在关闭服务时调用 `Close()`。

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
