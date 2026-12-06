package main

import (
	"bytes"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestOrderReport(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("需要 nsjail")
		}
	} else if runtime.GOOS != "darwin" {
		t.Skip("需要 Linux 或 macOS")
	}
	var out bytes.Buffer
	const orders = `[{"id":"A17","total":30,"paid":true},{"id":"B42","total":90,"paid":false}]`
	if err := report(t.Context(), strings.NewReader(orders), &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.HasPrefix(got, "# Orders\n\n|") || !strings.Contains(got, "A17") || !strings.Contains(got, "30") || strings.Contains(got, "B42") {
		t.Fatalf("报表与输入不符：%s", got)
	}
	out.Reset()
	if err := report(t.Context(), strings.NewReader("{"), &out); err == nil || out.Len() != 0 {
		t.Fatalf("无效 JSON 应中止报表生成：%q，%v", out.String(), err)
	}
}
