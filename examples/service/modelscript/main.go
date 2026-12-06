// 业务服务把模型生成的结构化消息交给沙箱，在私有工作区中执行脚本。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"example.com/go-sandbox"
)

const sourceLimit = 64 << 10

type modelScript struct {
	Language     string `json:"language"`
	Code         string `json:"code"`
	Dependencies string `json:"dependencies,omitempty"`
}

type output struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

// 服务启动时创建一次，所有请求共用同一个执行队列。
type scriptService struct {
	runner       *sandbox.Runner
	manager      *sandbox.Manager
	pythonError  error
	projectError error
}

func newService() (*scriptService, error) {
	profiles := map[string]sandbox.Profile{
		"shell": {Program: "/bin/sh", Args: []string{sandbox.ScriptFile}},
	}
	python, baseErr := pythonBaseProfile()
	pythonErr, projectErr := baseErr, baseErr
	if baseErr == nil {
		var preinstalled sandbox.Profile
		preinstalled, pythonErr = withPreinstalled(python)
		if pythonErr == nil {
			profiles["python"] = preinstalled
		}
		if dir := os.Getenv("SANDBOX_WHEELHOUSE"); dir != "" {
			var install sandbox.Profile
			install, projectErr = installProfile(python, dir)
			if projectErr == nil {
				profiles["install-project"] = install
				profiles["python-project"] = scriptWithPackages(python, "deps")
			}
		} else {
			projectErr = errors.New("本服务尚未配置 project 依赖组")
		}
	}
	r, err := sandbox.New(sandbox.Config{
		Profiles: profiles, MaxConcurrent: 1, MaxQueued: 2,
		MaxDuration: 15 * time.Second, MaxOutputBytes: 64 << 10,
	})
	if err != nil {
		return nil, err
	}
	m, err := sandbox.NewManager(r, sandbox.ManagerOptions{MaxSessions: 3, MaxLifetime: time.Minute, MaxFileBytes: sourceLimit})
	if err != nil {
		r.Close()
		return nil, err
	}
	return &scriptService{runner: r, manager: m, pythonError: pythonErr, projectError: projectErr}, nil
}

func (s *scriptService) close() error {
	err := s.manager.Close()
	s.runner.Close()
	return err
}

func (s *scriptService) execute(ctx context.Context, request modelScript) (output, error) {
	if request.Code == "" {
		return output{}, errors.New("请提供脚本正文 code")
	}
	if len(request.Code) > sourceLimit {
		return output{}, sandbox.ErrFileTooLarge
	}
	if request.Dependencies != "" && (request.Dependencies != "project" || request.Language != "python") {
		return output{}, errors.New("依赖组仅支持 Python 的 project")
	}
	var out, diag bytes.Buffer
	streams := sandbox.Streams{Stdout: &out, Stderr: &diag}
	var res sandbox.Result
	var err error
	switch request.Language {
	case "shell":
		res, err = s.manager.RunScript(ctx, "shell", request.Code, streams)
	case "python":
		if request.Dependencies == "project" {
			if s.projectError != nil {
				return output{}, s.projectError
			}
			res, err = runWithPackages(ctx, s.manager, request.Code, streams)
		} else {
			if s.pythonError != nil {
				return output{}, s.pythonError
			}
			res, err = s.manager.RunScript(ctx, "python", request.Code, streams)
		}
	default:
		return output{}, errors.New("language 只接受 python 或 shell")
	}
	return output{ExitCode: res.ExitCode, Stdout: out.String(), Stderr: diag.String(), Truncated: res.Truncated}, err
}

func readRequest(src io.Reader) (modelScript, error) {
	// JSON 转义会增加长度。先限制整条消息，再单独校验解码后的脚本大小。
	const messageLimit = 512 << 10
	data, err := io.ReadAll(io.LimitReader(src, messageLimit+1))
	if err != nil {
		return modelScript{}, err
	}
	if len(data) > messageLimit {
		return modelScript{}, errors.New("模型消息超过 512 KiB")
	}
	var request modelScript
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return modelScript{}, fmt.Errorf("模型消息格式错误：%w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return modelScript{}, errors.New("每次执行只接受一条 JSON 消息")
	}
	return request, nil
}

func run(ctx context.Context, src io.Reader, dst io.Writer) (code int, err error) {
	request, err := readRequest(src)
	if err != nil {
		return 1, err
	}
	service, err := newService()
	if err != nil {
		return 1, err
	}
	defer func() { err = errors.Join(err, service.close()) }()
	result, err := service.execute(ctx, request)
	if err != nil {
		return 1, err
	}
	if err := json.NewEncoder(dst).Encode(result); err != nil {
		return 1, err
	}
	if result.ExitCode < 0 {
		return 1, nil
	}
	return result.ExitCode, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code, err := run(ctx, os.Stdin, os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(code)
}
