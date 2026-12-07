package script

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sweetpotato0/go-sandbox"
)

func TestProjectIndexConfiguration(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "requirements.txt")
	ca := filepath.Join(dir, "ca.pem")
	for _, path := range []string{lock, ca} {
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	base := sandbox.Profile{Program: "/bin/sh", ReadOnly: []string{"/runtime"}}
	good := PackageIndex{URL: "https://example.org/simple", RequirementsFile: lock, Network: sandbox.NetworkPolicy{Allow: []string{"EXAMPLE.org:443"}}}
	for _, test := range []struct {
		name       string
		mutate     func(*PackageIndex)
		wheelhouse string
	}{
		{"relative-lock", func(i *PackageIndex) { i.RequirementsFile = "relative.txt" }, ""},
		{"missing-lock", func(i *PackageIndex) { i.RequirementsFile = filepath.Join(dir, "missing.txt") }, ""},
		{"lock-is-directory", func(i *PackageIndex) { i.RequirementsFile = dir }, ""},
		{"relative-ca", func(i *PackageIndex) { i.CAFile = "ca.pem" }, ""},
		{"malformed-url", func(i *PackageIndex) { i.URL = "https://%" }, ""},
		{"http", func(i *PackageIndex) { i.URL = "http://example.org/simple" }, ""},
		{"credentials", func(i *PackageIndex) { i.URL = "https://user:secret@example.org/" }, ""},
		{"empty-policy", func(i *PackageIndex) { i.Network = sandbox.NetworkPolicy{} }, ""},
		{"index-not-authorized", func(i *PackageIndex) { i.Network.Allow = []string{"different.example:443"} }, ""},
		{"invalid-authority", func(i *PackageIndex) { i.Network.Allow = []string{"host:100000"} }, ""},
		{"both-sources", func(i *PackageIndex) {}, dir},
	} {
		t.Run(test.name, func(t *testing.T) {
			i := good
			test.mutate(&i)
			if _, err := projectInstallProfile(base, PythonConfig{Index: &i, Wheelhouse: test.wheelhouse}); err == nil {
				t.Fatal("接受无效索引配置")
			}
		})
	}
	if _, err := projectInstallProfile(base, PythonConfig{Index: &good, PipLibrary: "invalid"}); err == nil {
		t.Fatal("接受了无效 pip 目录")
	}
	for _, strict := range []bool{true, false} {
		i := good
		i.RequireHashes = strict
		i.CAFile = ca
		if !strict {
			i.URL = ""
			i.Network = sandbox.NetworkPolicy{AllowAll: true}
		}
		p, err := projectInstallProfile(base, PythonConfig{Index: &i})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(p.ReadOnly, filepath.Join(realDir, "requirements.txt")) || !slices.Contains(p.ReadOnly, filepath.Join(realDir, "ca.pem")) || slices.Contains(p.ReadOnly, realDir) {
			t.Fatalf("授权范围 %q", p.ReadOnly)
		}
		if !slices.Equal(p.Network.Allow, i.Network.Allow) || slices.Contains(p.Args, "--no-index") || slices.Contains(p.Args, "--require-hashes") != strict {
			t.Fatalf("安装参数不正确 %+v", p)
		}
		address := i.URL
		if address == "" {
			address = "https://pypi.org/simple"
		}
		if !slices.Contains(p.Args, address) || !slices.Contains(p.Args, "--only-binary=:all:") {
			t.Fatal(p.Args)
		}
	}
}
