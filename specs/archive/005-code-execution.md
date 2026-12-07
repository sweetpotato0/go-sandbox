# 在业务项目中执行已有源码

业务服务持有源码，直接导入 Go 的 script 子包。执行器只接收执行配置名、原始源码、上下文和输出流。提供 shell、python 和从本地 wheel 安装依赖的 python-project 配置。解释器和依赖路径由业务服务在创建执行器时传入，共用底层 Runner、Manager 和资源限制。已有 Manager.RunScript 继续可用。

外部 Go 示例从标准输入读取源码，命令行参数选择配置。移除旧示例对模型消息、JSON 字段或 SDK 的要求。以导入库的真实调用验证普通解释器、输出与退出码、依赖安装、取消、资源回收，以及 shell 在无 Python 环境下仍可使用。用户文档使用简体中文。

## 实现结果

业务服务可直接导入 `github.com/sweetpotato0/go-sandbox/script`，在启动时通过 `script.Config` 指定解释器、预装依赖、离线 wheel 仓库与资源限制，之后复用同一个执行器。三种模式均从调用方接收原始源码，将脚本的两路输出写入调用方提供的流。独立示例改为 `runscript <模式> < 源文件`。

macOS arm64 上根模块全量竞态测试通过，新 script 包语句覆盖率 93.0%。Ubuntu arm64 上实际使用 nsjail 执行 Python、Shell 和 pip，完成 12 个 script 测试，覆盖率 91.1%。两端均验证了本地 wheel 安装和哈希错误时提前退出。独立 Go 示例已通过原始标准输入、两路输出和退出码验证。
