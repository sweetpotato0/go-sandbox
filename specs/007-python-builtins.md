# 随 Go 库分发轻量 Python 依赖

服务设置 PythonConfig.Builtins 后，python 和 python-project 脚本可直接导入 jmespath 查询 JSON，导入 tabulate 输出表格。两个库使用兼容系统 Python 的纯 Python wheel；随 Go 二进制分发并记录版本、上游地址、校验值和许可证。部署方继续通过 PackagesDir 或 Wheelhouse 扩充依赖。

内置包对任务只读。多个会话共享同一执行器准备的依赖，运行脚本无需联网、启动 pip 或向工作区复制依赖。Python 的标准库、部署方显式提供的依赖优先于内置包。默认设置保持现有 Python 导入范围。

用真实脚本验证两个包的导入与查询、表格输出、关闭开关时的行为、显式依赖优先级和执行器关闭后的回收。
