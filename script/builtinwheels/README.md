# 内置 Python 库

启用 `script.PythonConfig{Builtins: true}` 后，脚本可以导入下列库。使用 Python 3.9 或以上版本，并确保解释器支持 zlib。两个 wheel 共 55,671 字节，执行器创建时写入独立目录，沙箱中的解释器从只读 wheel 直接导入模块。每次运行可离线使用这些库，部署方的同名包优先。

| 导入名 | 版本 | 用途 | 原始文件 SHA-256 |
| --- | --- | --- | --- |
| `jmespath` | 1.1.0 | 从嵌套的 JSON 对象和数组中查询数据 | `a5663118de4908c91729bea0acadca56526eb2698e83de10cd116ae0f4e97c64` |
| `tabulate` | 0.9.0 | 将数据渲染为文本或 Markdown 表格 | `024ca478df22e9340661486f85298cff5f6dcdba14f3813e8830015b9ed1948f` |

本目录保留 PyPI 上游发布的完整 wheel。两个库的基础用法只依赖 Python 标准库。`tabulate` 的宽字符对齐功能还可使用部署方提供的 `wcwidth`。[jmespath 发布文件](https://pypi.org/project/jmespath/1.1.0/#files) · [jmespath 许可证](jmespath-LICENSE.txt) · [tabulate 发布文件](https://pypi.org/project/tabulate/0.9.0/#files) · [tabulate 许可证](tabulate-LICENSE.txt)

维护者升级版本时，从发布页面选择兼容的 `py3-none-any.whl`，按页面提供的 SHA-256 核对文件，替换对应的 wheel 和许可证副本，更新上表及哈希测试，再运行 `go test ./script`。可在此目录运行 `shasum -a 256 *.whl` 核对本地文件。
