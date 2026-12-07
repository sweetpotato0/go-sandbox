package script_test

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

func TestPreinstalledPackageSurvivesTwoOfflineWorkspaces(t *testing.T) {
	dir := t.TempDir()
	module := filepath.Join(dir, "image_package.py")
	const contents = "def total(values):\n    return sum(values)\n"
	if err := os.WriteFile(module, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	e := sessionExecutor(t, script.Config{Python: script.PythonConfig{PackagesDir: dir}})

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	source := fmt.Sprintf(`import errno, socket
from pathlib import Path
import image_package
package = Path(image_package.__file__)
assert package == Path(%q)
try:
    with package.open("a") as f:
        f.write("changed by script")
except OSError as e:
    assert e.errno in (errno.EPERM, errno.EACCES, errno.EROFS)
else:
    raise AssertionError("脚本修改了共享包")
try:
    socket.create_connection(("127.0.0.1", %d), timeout=1).close()
except OSError:
    pass
else:
    raise AssertionError("脚本连接到了宿主监听端口")
assert not Path("deps").exists()
print(image_package.total([2, 3, 5]))
`, module, listener.Addr().(*net.TCPAddr).Port)

	var previousWorkspace string
	for range 2 {
		var stdout, stderr, trace bytes.Buffer
		r, err := e.RunWithTrace(t.Context(), "python", source, sandbox.Streams{Stdout: &stdout, Stderr: &stderr}, &trace)
		if err != nil || r.ExitCode != 0 || stdout.String() != "10\n" {
			t.Fatalf("预装包执行结果 %+v，错误 %v，输出 %q，诊断 %q", r, err, &stdout, &stderr)
		}
		if strings.Contains(trace.String(), "[pip]") {
			t.Fatalf("预装模式启动了安装阶段：%s", &trace)
		}
		path := tracePath(t, trace.String())
		if path == previousWorkspace {
			t.Fatal("一次性任务复用了工作区", path)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("工作区 %q 回收结果：%v", path, err)
		}
		previousWorkspace = path
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(module)
	if err != nil || string(got) != contents {
		t.Fatalf("执行器关闭后读取预装包：%q，%v", got, err)
	}
}
