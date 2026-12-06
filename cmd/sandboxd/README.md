# sandboxd

其他进程可以通过 HTTP 提交任务，或在隔离会话中执行命令、传输文件。Go 服务也可以直接导入仓库的根包。守护进程共用一个 `Runner`。持有服务令牌的客户端可以访问全部命令配置（profile）、工作区、任务和会话。

在宿主机上创建配置文件，并将示例路径替换为已有工作区的绝对路径。配置文件、可选的状态文件及其父目录均应由管理员控制，并放在授权工作区之外。

```json
{
  "listen": "127.0.0.1:8090",
  "workspaces": {"demo": "/absolute/path/to/workspace"},
  "profiles": {"list": {"Program": "/bin/ls", "Args": ["-1"]}},
  "max_concurrent": 1,
  "max_queued": 4,
  "max_duration": "2m",
  "max_output_bytes": 65536,
  "retain": 16
}
```

在 shell 中将 `SANDBOXD_TOKEN` 设为保密的随机令牌，然后从仓库根目录启动服务。

```sh
go run ./cmd/sandboxd -config ./sandboxd.json
```

服务默认通过回环地址提供 HTTP。需要接入远程客户端时，可由反向代理终止 TLS，再转发到回环监听地址。

```sh
curl -i -H "Authorization: Bearer ${SANDBOXD_TOKEN}" \
  -H 'Content-Type: application/json' \
  -d '{"workspace":"demo","profile":"list"}' \
  http://127.0.0.1:8090/v1/jobs
```

- `POST /v1/jobs` 接受已配置的工作区别名和 profile 名称。设有 `"AllowArgs": true` 的 profile 也接受 `"args": ["literal", "values"]`，这些参数依次追加在固定参数之后。提交成功返回 `202`、任务 ID 和 `Location` 响应头。队列已满时返回 `429`。客户端可发送最长 256 字节的 `Idempotency-Key` 请求头。在任务记录保留期间，用同一个键重试相同请求会返回 `200` 和原任务。使用相同键提交不同请求会返回 `409`。省略该键时，每次提交都会创建新任务。
- `GET /v1/jobs/{id}` 在任务排队或执行期间返回 `accepted`。终态为 `exited`、`timed_out`、`canceled`、`interrupted` 或 `failed`。状态为 `exited` 的任务返回整数退出码，包括非零退出码。任务结束后可读取输出。`stdout` 与 `stderr` 采用 Base64 编码，共用配置的字节上限。输出被截断时，`truncated` 为 `true`。
- `DELETE /v1/jobs/{id}` 请求取消任务并返回 `204`。轮询任务即可查看最终结果。已结束的任务保留原结果。对于已清理或未知的 ID，服务返回 `404`。

除排队中和执行中的任务外，守护进程最多保留 `retain` 条已完成记录。默认将记录放在内存中。要在重启后查看结果，可将 `state_file` 指向已存在的私有目录中的文件。守护进程以原子方式替换快照，并通过锁防止多个进程同时写入。启动时读到的 `accepted` 任务会标记为 `interrupted`，服务跳过重放。执行时限从 Runner 准许任务开始执行时计起。将 `max_queued` 设为零后，执行名额全部占用时服务会拒绝新任务。

<a id="sessions"></a>

## 会话

每个会话从新的空工作区开始，同一会话的命令可以读写前一次命令留下的文件。服务默认启用会话，仅配置 `profiles` 即可使用。任务使用管理员指定的具名工作区。所有端点使用同一个 Bearer 令牌认证。

| 方法 | 路径 | 请求与结果 |
| --- | --- | --- |
| POST | `/v1/sessions` | 发送空请求体或 `{}`。服务返回 `201`、供后续调用使用的不透明 ID、到期时间戳 `expires_at` 和 `Location` 响应头。 |
| GET | `/v1/sessions/{id}` | 读取会话 ID 和到期时间。 |
| PUT | `/v1/sessions/{id}/files?path=inputs/data.txt` | 上传原始字节。完整文件替换目标文件后返回 `204`。 |
| POST | `/v1/sessions/{id}/exec` | 发送 `{"profile":"list"}`，可附上该 profile 允许的 `args`。同步返回退出码、Base64 编码的输出以及截断标志。 |
| GET | `/v1/sessions/{id}/files?path=inputs/data.txt` | 以原始字节流下载普通文件。客户端应在成功读完响应体后接受结果。 |
| DELETE | `/v1/sessions/{id}` | 取消正在进行的操作，删除工作区，然后返回 `204`。 |

在 `path` 查询参数中填写经过 URL 编码的相对文件名。同一会话每次只允许一次文件传输或命令执行。操作发生重叠或容量耗尽时返回 `429`。任务和会话共用一个 Runner，由它限制执行并发数、运行时间及标准输出与标准错误的总量。同步客户端断开连接后，本次执行会被取消。上传和下载时限分别为 15 秒和 30 秒。会话到期或被删除会提前终止传输。

要调整默认限制，可在配置中加入以下对象。可选的 `base_dir` 指定一个已有的、由管理员控制的父目录，用来创建私有工作区。默认情况下，管理器在操作系统的临时目录下创建自己的私有目录。

```json
{
  "sessions": {
    "max_sessions": 8,
    "max_lifetime": "15m",
    "max_file_bytes": 8388608
  }
}
```

`max_file_bytes` 限制每次传输的字节数。若要限制命令和上传占用的总磁盘空间，需使用宿主机文件系统配额。会话 ID 的有效期限定在创建它的守护进程内。正常关闭时，守护进程会删除其会话目录。若配置了 `sessions.base_dir`，下一个管理器会回收已停止实例留下的、带标记的工作区，并保留仍由其他管理器加锁的工作区。父目录应位于支持 `flock` 的本地文件系统，由服务账户拥有，并禁止同组用户和其他用户写入。若省略 `sessions.base_dir`，强制退出后留下的文件由宿主机的临时目录清理机制处理。会话父目录应放在任务工作区授权范围和额外配置的只读路径之外。

<a id="network-profiles"></a>

## 按 profile 配置网络访问

管理员在 profile 的 `Network.Allow` 中指定允许访问的主机和端口，每项均精确匹配。允许列表为空时，命令离线运行。任务和会话可以使用同一个 profile。以下配置使用系统 curl 和只读的 PEM 证书包下载公开网页。将两处 `/etc/ssl/cert.pem` 替换为宿主机上证书包的规范路径，例如 Debian 的 `/etc/ssl/certs/ca-certificates.crt`。

```json
{
  "workspaces": {"demo": "/absolute/path/to/workspace"},
  "profiles": {
    "download": {
      "Program": "/usr/bin/curl",
      "Args": [
        "-q", "--fail", "--silent", "--show-error", "--noproxy", "",
        "--connect-timeout", "5", "--max-time", "12", "--max-filesize", "65536",
        "--cacert", "/etc/ssl/cert.pem", "--output", "page.html", "https://example.com/"
      ],
      "ReadOnly": ["/etc/ssl/cert.pem"],
      "Network": {"Allow": ["example.com:443"]}
    }
  },
  "max_duration": "15s",
  "max_output_bytes": 65536,
  "sessions": {"max_file_bytes": 65536}
}
```

使用此配置启动 sandboxd。在客户端安装 curl 和 jq 后，可用以下命令通过会话下载网页。

```sh
base=http://127.0.0.1:8090
auth="Authorization: Bearer ${SANDBOXD_TOKEN}"
session=$(curl -fsS -H "$auth" -X POST "$base/v1/sessions" | jq -er .id)
curl -fsS -H "$auth" -H 'Content-Type: application/json' \
  -d '{"profile":"download"}' "$base/v1/sessions/$session/exec" \
  | jq -e '.exit_code == 0 and (.truncated | not)' &&
  curl -fsS -H "$auth" "$base/v1/sessions/$session/files?path=page.html"
curl -fsS -H "$auth" -X DELETE "$base/v1/sessions/$session"
```

若要将网页保存到管理员指定的 `demo` 工作区，可提交异步任务。返回 `202` 表示服务已接受任务。按返回的任务 ID 轮询，直到 `state` 进入终态，再检查 `exit_code` 是否为零。

```sh
job=$(curl -fsS -H "$auth" -H 'Content-Type: application/json' \
  -d '{"workspace":"demo","profile":"download"}' "$base/v1/jobs" | jq -er .id)
curl -fsS -H "$auth" "$base/v1/jobs/$job" | jq
```

客户端通过 API 指定 profile 名称。请求中包含网络策略时，守护进程会拒绝该请求。若要使用本地测试服务器复现 POST 和拒绝访问的场景，可运行[嵌入式 Go 示例](../../examples/service/network/README.md)。

## 持久化和返回结果

设置 `state_file` 后，服务将接受记录写入磁盘再返回 202。每次同步写入一个兼容旧版本的快照，查询和取消已接受的任务可以在同步期间完成。任务结束后成功写入快照，查询即返回终态。写入失败时，查询该任务或提交新任务返回 503 与 `state_unavailable`。服务每秒重试保存现有结果，只有新提交的任务才会运行程序。若在存储恢复前关停，进程报告保存错误，下次启动将磁盘上仍为 `accepted` 的任务标记为 `interrupted`。

服务分别限制等待持久化的提交数和正在写给客户端的结果数。前者的上限是 `max_concurrent + max_queued`，后者的上限是该值与 2 的较大值。超限返回 429 和 `admission_busy` 或 `response_busy`。同步会话在执行程序前预留结果名额，进程退出后单独释放执行名额。

命令进入执行队列时，结果中的 `queue_ms` 记录等待的整毫秒数。零值省略。会话返回 429 与 `code: busy` 时，可读取 `reason` 区分执行队列已满（`queue_full`）、会话个数达到上限（`session_capacity`）和同会话中已有操作（`session_busy`）。

同步执行和异步任务结果都保留平台返回的 `exit_code`。操作系统确认程序因信号终止时，结果还包含整数 `signal`，例如 SIGTERM 为 15。普通退出时省略该字段，旧快照继续可读。
