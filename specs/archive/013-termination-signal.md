# 区分脚本退出和信号终止

Result.Signal 记录由平台确认的 Unix 信号编号。正常退出及由上下文取消的任务不报告信号。保持各平台既有 ExitCode 语义和错误处理，调用方可区分 exit 137 与 SIGKILL。runscript 在 macOS 上将受信号终止的命令映射为 shell 约定的 128 加信号编号。Linux 以 nsjail 的私有完成记录为准，macOS 读取系统等待状态。通过真实的进程退出和信号终止分别验证 Go 库及命令行。

## 验收结果

macOS Seatbelt 与 Linux nsjail 分别运行正常 exit 137 与内核终止的程序，Go 结果区分信号 0 和 9，两端 CLI 均返回 137。Linux 测试使用进程自身设置的 1 CPU 秒硬限制触发 SIGKILL，以覆盖 PID 命名空间的实际退出路径。
