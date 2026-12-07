// 在同一沙箱中运行 Python 与 Shell，把输入订单转换为 Markdown 报表。
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

const tableScript = `import json
from pathlib import Path
import jmespath
from tabulate import tabulate

orders = json.loads(Path("orders.json").read_text(encoding="utf-8"))
rows = jmespath.search("[?paid].[id, total]", orders)
table = tabulate(rows, headers=["ID", "Total"], tablefmt="github")
Path("table.md").write_text(table + "\n", encoding="utf-8")
`

const titleScript = `{ printf '# Orders\n\n' && cat table.md; } > report.md`

func report(ctx context.Context, orders io.Reader, dst io.Writer) (err error) {
	e, err := script.New(script.Config{Python: script.PythonConfig{Builtins: true}})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, e.Close()) }()

	return writeReport(ctx, e, orders, dst)
}

// 一个业务进程可以将同一个执行器传给所有请求。
func writeReport(ctx context.Context, e *script.Executor, orders io.Reader, dst io.Writer) (err error) {
	s, err := e.NewSession(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()
	if _, err := s.WriteFile(ctx, "orders.json", orders); err != nil {
		return err
	}
	for _, step := range []struct{ profile, source string }{
		{"python", tableScript}, {"shell", titleScript},
	} {
		var diag bytes.Buffer
		result, err := s.Run(ctx, step.profile, step.source, sandbox.Streams{Stderr: &diag})
		if err != nil {
			return err
		}
		if result.ExitCode != 0 {
			return fmt.Errorf("%s 退出码 %d：%s", step.profile, result.ExitCode, diag.String())
		}
	}
	_, err = s.ReadFile(ctx, "report.md", dst)
	return err
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := report(ctx, os.Stdin, os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
