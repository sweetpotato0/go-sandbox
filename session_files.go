package sandbox

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

var (
	ErrInvalidPath  = errors.New("invalid session file path")
	ErrFileTooLarge = errors.New("session file exceeds the transfer limit")
)

// WriteFile 将 src 的内容写入工作区相对路径指定的普通文件，按需创建父目录。
// 传输失败时保留原有目标文件，返回的已提交字节数为零。
// 调用方负责管理 src，并须确保取消操作时阻塞的读取能够返回。
func (s *Session) WriteFile(ctx context.Context, name string, src io.Reader) (int64, error) {
	return s.writeFile(ctx, name, src, s.maxFileBytes)
}

func (s *Session) writeFile(ctx context.Context, name string, src io.Reader, limit int64) (int64, error) {
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	if src == nil {
		return 0, errors.New("missing session file source")
	}
	root, err := sessionFileRoot(ctx, s.path, name, true)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	if _, err := ordinaryFile(root, name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	tmp := path.Join(path.Dir(name), ".sandbox-upload-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	defer root.Remove(tmp)
	n, copyErr := transferFile(ctx, f, src, limit)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return 0, err
	}
	if err := commitUpload(ctx, root, tmp, name); err != nil {
		return 0, err
	}
	return n, nil
}

// 临时文件已关闭。提交前最后一次检查取消状态。
func commitUpload(ctx context.Context, root *os.Root, tmp, name string) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

// ReadFile 将工作区中的普通文件复制到 dst，返回写入的字节数。
// 调用方负责管理 dst，并须确保取消操作时阻塞的写入能够返回。
func (s *Session) ReadFile(ctx context.Context, name string, dst io.Writer) (int64, error) {
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	if dst == nil {
		return 0, errors.New("missing session file destination")
	}
	root, err := sessionFileRoot(ctx, s.path, name, false)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	before, err := ordinaryFile(root, name)
	if err != nil {
		return 0, err
	}
	f, err := root.OpenFile(name, os.O_RDONLY|nonblockingOpen, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return copySessionFile(ctx, dst, f, before, s.maxFileBytes)
}

// 校验打开后的文件身份，避免读取检查后发生替换的文件。
func copySessionFile(ctx context.Context, dst io.Writer, f *os.File, before fs.FileInfo, limit int64) (int64, error) {
	opened, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !os.SameFile(before, opened) || !singleRegularFile(opened) {
		return 0, ErrInvalidPath
	}
	if opened.Size() > limit {
		return 0, ErrFileTooLarge
	}
	return transferFile(ctx, dst, f, limit)
}

// Every filesystem operation stays rooted even if a command left links behind.
// Check path components separately so uploaded artifacts cannot redirect callers
// to a different file elsewhere in the same session either.
func sessionFileRoot(ctx context.Context, workspace, name string, create bool) (*os.Root, error) {
	if name == "." || !fs.ValidPath(name) || !filepath.IsLocal(name) || strings.ContainsAny(name, "\\\x00") {
		return nil, ErrInvalidPath
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	prefix := ""
	parts := strings.Split(name, "/")
	for _, component := range parts[:len(parts)-1] {
		if err := context.Cause(ctx); err != nil {
			root.Close()
			return nil, err
		}
		prefix = path.Join(prefix, component)
		info, err := root.Lstat(prefix)
		if create && errors.Is(err, fs.ErrNotExist) {
			err = root.Mkdir(prefix, 0700)
			if err == nil {
				continue
			}
		}
		if err != nil {
			root.Close()
			return nil, err
		}
		if !info.IsDir() {
			root.Close()
			return nil, fmt.Errorf("%w: %s is not a directory", ErrInvalidPath, prefix)
		}
	}
	return root, nil
}

func ordinaryFile(root *os.Root, name string) (fs.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !singleRegularFile(info) {
		return nil, fmt.Errorf("%w: %s is not a single-link regular file", ErrInvalidPath, name)
	}
	return info, nil
}

// Inspect one extra byte at the boundary, including when limit is MaxInt64.
func transferFile(ctx context.Context, dst io.Writer, src io.Reader, limit int64) (int64, error) {
	var buf [32 * 1024]byte
	var total int64
	var emptyReads int
	for {
		if err := context.Cause(ctx); err != nil {
			return total, err
		}
		chunk := buf[:]
		if left := limit - total; left < int64(len(chunk)) {
			chunk = chunk[:left+1]
		}
		n, readErr := src.Read(chunk)
		if err := context.Cause(ctx); err != nil {
			return total, err
		}
		if n < 0 || n > len(chunk) {
			return total, errors.New("invalid session file read count")
		}
		if int64(n) > limit-total {
			return total, ErrFileTooLarge
		}
		if n > 0 {
			emptyReads = 0
			written, err := dst.Write(chunk[:n])
			if written < 0 || written > n {
				return total, io.ErrShortWrite
			}
			total += int64(written)
			if err != nil {
				return total, err
			}
			if written != n {
				return total, io.ErrShortWrite
			}
		} else if readErr == nil {
			emptyReads++
			if emptyReads == 100 {
				return total, io.ErrNoProgress
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				return total, context.Cause(ctx)
			}
			return total, readErr
		}
	}
}
