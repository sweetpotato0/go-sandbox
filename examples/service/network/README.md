# 从嵌入沙箱的 Go 服务发起网络请求

在 `examples/service` 目录中单独运行下表中的任一示例。每个示例都创建一个私有会话，使用管理员配置的 profile 执行 curl，并在退出时清理工作区。请安装 `/usr/bin/curl` 以及仓库 README 中列出的平台运行依赖。在 Linux 上，从仓库根目录执行 `CGO_ENABLED=0 go install ./cmd/sandbox-net` 构建并安装受信任的辅助程序，然后将其安装目录加入服务进程受信任的 `PATH`。

| 命令 | 可观察的结果 |
| --- | --- |
| `go run ./network local-get` | 本地 HTTP 测试服务器收到一次 GET 请求。命令通过标准输出返回响应内容。 |
| `go run ./network local-post` | 本地测试服务器读取 POST 请求体，并将收到的内容原样返回。 |
| `go run ./network denied` | 命令请求另一个未获授权的目标。代理返回 HTTP 403，目标服务器收到的请求数为零。 |
| `go run ./network https-get` | curl 验证 `example.com` 的证书，并通过标准输出返回 HTML。 |
| `go run ./network https-download` | curl 将 HTML 保存在会话工作区。服务通过 `Session.ReadFile` 读回下载完成的文件。 |

前三个示例可离线运行。两个 HTTPS 示例需要互联网连接和系统提供的 PEM 格式 CA 证书包。代码将 curl 超时设为 12 秒，执行时限设为 15 秒，输出上限设为 64 KiB。服务为每个 profile 固定命令参数，并精确指定目标主机和端口。使用 curl 访问回环地址进行测试时，可传入 `--noproxy ''`，使请求按 profile 的代理设置发送。
