package script

import (
	"bytes"
	"context"
	"fmt"

	"github.com/sweetpotato0/go-sandbox"
)

// Check 在一次性工作区执行固定探针，验证指定模式能够建立隔离并运行解释器。
// 探针使用该模式的时限、容量和网络策略。python-project 会实际安装锁定依赖。
func (e *Executor) Check(ctx context.Context, profile string) error {
	source := "print('1',end='')"
	if profile == "shell" {
		source = "printf 1"
	}
	var out, diag bytes.Buffer
	result, err := e.Run(ctx, profile, source, sandbox.Streams{Stdout: &out, Stderr: &diag})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 || result.Truncated || out.String() != "1" {
		return fmt.Errorf("执行配置 %q 探测失败，退出码 %d，标准错误 %q", profile, result.ExitCode, diag.String())
	}
	return nil
}
