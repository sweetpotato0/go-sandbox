# 随 Go 库分发轻量 Python 依赖

服务设置 PythonConfig.Builtins 后，python 和 python-project 脚本可直接导入 jmespath 查询 JSON，导入 tabulate 输出表格。两个库使用兼容系统 Python 的纯 Python wheel；随 Go 二进制分发并记录版本、上游地址、校验值和许可证。部署方继续通过 PackagesDir 或 Wheelhouse 扩充依赖。

内置包对任务只读。多个会话共享同一执行器准备的依赖，运行脚本无需联网、启动 pip 或向工作区复制依赖。Python 的标准库、部署方显式提供的依赖优先于内置包。默认设置保持现有 Python 导入范围。

用真实脚本验证两个包的导入与查询、表格输出、关闭开关时的行为、显式依赖优先级和执行器关闭后的回收。

## 验收结果

Go 程序内嵌 jmespath 1.1.0 与 tabulate 0.9.0 的原始 wheel，共 55,671 字节。执行器按需创建私有只读依赖，Python 通过 zipimport 加载。两种 Python 执行模式均已在 macOS arm64 和 Ubuntu arm64 通过实际导入测试。测试还覆盖关闭开关、显式依赖优先、任务无法改写内置包、执行器关闭和初始化失败时的清理。来源、校验值和许可证见 [内置库说明](../../script/builtinwheels/README.md)。
