package sandbox

import (
	"context"
	"errors"
	"strings"
)

// ScriptFile 是 RunScript 为本次调用创建的源码文件。将此常量放入解释器配置的 Args。
const ScriptFile = "script"

// RunScript 将源码原样写入新会话中的 ScriptFile，按服务端选定的配置执行，
// 并在返回前关闭会话。源码受 ManagerOptions.MaxFileBytes 限制。
// 用 Streams 接收输出，用 Result.ExitCode 判断脚本执行结果。
// 需要上传输入文件或取回生成文件时，请使用 Create 和 Session 的方法。
func (m *Manager) RunScript(ctx context.Context, profile, source string, streams Streams) (result Result, err error) {
	result.ExitCode = -1
	if int64(len(source)) > m.opts.MaxFileBytes {
		return result, ErrFileTooLarge
	}
	session, err := m.Create(ctx)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, session.Close()) }()
	if _, err := session.WriteFile(ctx, ScriptFile, strings.NewReader(source)); err != nil {
		return result, err
	}
	return session.Run(ctx, profile, nil, streams)
}
