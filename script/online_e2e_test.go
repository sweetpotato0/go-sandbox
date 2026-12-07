package script_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

// 索引和 wheel 使用不同的 TLS 端口，两次访问都须经过真实沙箱的 HTTPS 代理。
func TestOnlinePipIndexAndWheelOrigins(t *testing.T) {
	requireBackend(t)
	pipLibrary := os.Getenv("GO_SANDBOX_TEST_PIP_LIBRARY")
	if pipLibrary == "" {
		if err := exec.Command("python3", "-I", "-m", "pip", "--version").Run(); err != nil {
			t.Skipf("在线安装测试需要 pip：%v", err)
		}
	}
	dir := t.TempDir()
	localWheel(t, dir)
	const wheelName = "demo_greeter-1.0.0-py3-none-any.whl"
	wheel, err := os.ReadFile(filepath.Join(dir, wheelName))
	if err != nil {
		t.Fatal(err)
	}
	// 使用主机名模拟真实 HTTPS 索引。旧版 urllib3 不会向 IP 地址发送 SNI。
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"localhost"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	startTLS := func(handler http.Handler) (server *httptest.Server, authority string) {
		server = httptest.NewUnstartedServer(handler)
		server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}}
		server.StartTLS()
		t.Cleanup(server.Close)
		return server, fmt.Sprintf("localhost:%d", server.Listener.Addr().(*net.TCPAddr).Port)
	}
	var downloads, lookups atomic.Int32
	_, downloadsHost := startTLS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+wheelName {
			http.NotFound(w, r)
			return
		}
		downloads.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(wheel)
	}))
	index, indexHost := startTLS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/simple/demo-greeter/" {
			http.NotFound(w, r)
			return
		}
		lookups.Add(1)
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!DOCTYPE html><html><body><a href="https://%s/%s#sha256=%x">%s</a></body></html>`, downloadsHost, wheelName, sha256.Sum256(wheel), wheelName)
	}))
	newIndexSession := func(t *testing.T, allowed []string) *script.Session {
		t.Helper()
		repository := &script.PackageIndex{
			URL:              "https://" + indexHost + "/simple/",
			RequirementsFile: filepath.Join(dir, "requirements.txt"),
			CAFile:           ca,
			RequireHashes:    true,
			Network:          sandbox.NetworkPolicy{Allow: allowed},
		}
		e := sessionExecutor(t, script.Config{
			MaxDuration: 30 * time.Second,
			Python:      script.PythonConfig{PipLibrary: pipLibrary, Index: repository},
		})
		return openSession(t, e)
	}

	t.Run("索引可访问但未批准下载站", func(t *testing.T) {
		s := newIndexSession(t, []string{indexHost})
		var out bytes.Buffer
		r, err := s.Run(t.Context(), "python-project", "print('ran')", sandbox.Streams{Stdout: &out})
		if err == nil || !strings.Contains(err.Error(), "pip") || r.ExitCode != -1 || out.Len() != 0 || lookups.Load() == 0 || downloads.Load() != 0 {
			t.Fatalf("安装拒绝结果 %+v，错误 %v，输出 %q，索引 %d 次，下载 %d 次", r, err, &out, lookups.Load(), downloads.Load())
		}
	})

	t.Run("两站分别授权且安装出口仅用于pip", func(t *testing.T) {
		lookups.Store(0)
		s := newIndexSession(t, []string{indexHost, downloadsHost})
		scriptSource := fmt.Sprintf(`import os, socket
import demo_greeter
assert all(not os.environ.get(k) for k in ("http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY"))
try:
    socket.create_connection(("127.0.0.1", %d), timeout=1).close()
except OSError:
    pass
else:
    raise RuntimeError("script unexpectedly connected to the package index")
print(demo_greeter.message)
`, index.Listener.Addr().(*net.TCPAddr).Port)
		var out, trace bytes.Buffer
		result, err := s.RunWithTrace(t.Context(), "python-project", scriptSource, sandbox.Streams{Stdout: &out}, &trace)
		if err != nil || result.ExitCode != 0 || out.String() != "from local wheel\n" || !strings.Contains(trace.String(), "Successfully installed demo-greeter-1.0.0") {
			t.Fatalf("在线安装结果 %+v，错误 %v，输出 %q，跟踪 %q", result, err, &out, &trace)
		}
		indexHits, fileHits := lookups.Load(), downloads.Load()
		if indexHits == 0 || fileHits == 0 {
			t.Fatalf("未通过本地索引下载依赖：%d/%d", indexHits, fileHits)
		}
		if out := runSession(t, s, "python-project", scriptSource); out != "from local wheel\n" {
			t.Fatal(out)
		}
		if lookups.Load() != indexHits || downloads.Load() != fileHits {
			t.Fatal("同会话重复安装了依赖")
		}
	})
}
