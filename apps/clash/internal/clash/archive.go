package clash

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"syscall"
)

// MaxExpandedCore is the hard upper bound on an extracted mihomo binary.
const MaxExpandedCore int64 = 256 * 1024 * 1024

// ExtractOptions configures ExtractGzip verification and permissions.
type ExtractOptions struct {
	ExpectedSHA256 string
	ExpectedSize   int64
	Arch           string
	Mode           os.FileMode
	MaxSize        int64
}

// ExtractResult describes the extracted binary.
type ExtractResult struct {
	Size   int64
	SHA256 string
}

// ExtractGzip verifies and decompresses a gzip-compressed mihomo binary into destination.
func ExtractGzip(ctx context.Context, archive, destination string, opts ExtractOptions) (ExtractResult, error) {
	maxSize := opts.MaxSize
	if maxSize <= 0 {
		maxSize = MaxExpandedCore
	}
	mode := opts.Mode
	if mode == 0 {
		mode = 0o555
	}
	info, err := os.Stat(archive)
	if err != nil {
		return ExtractResult{}, fail("下载的 Core 文件不存在", http.StatusBadRequest)
	}
	if info.Size() > maxSize {
		return ExtractResult{}, fail("Core 压缩包超过大小限制", http.StatusBadRequest)
	}
	if opts.ExpectedSize > 0 && info.Size() != opts.ExpectedSize {
		return ExtractResult{}, fail("Core 压缩包大小与锁定信息不符", http.StatusBadRequest)
	}
	digest := ""
	if opts.ExpectedSHA256 != "" {
		digest, err = HashFile(archive)
		if err != nil {
			return ExtractResult{}, fail("Core 解压失败："+err.Error(), http.StatusBadRequest)
		}
		if digest != opts.ExpectedSHA256 {
			return ExtractResult{}, fail("Core 下载文件 SHA256 校验失败", http.StatusBadRequest)
		}
	}

	tmp := fmt.Sprintf("%s.%d.part", destination, os.Getpid())
	cleanup := func(cause error) (ExtractResult, error) {
		_ = os.Remove(tmp)
		var appErr *AppError
		if errors.As(cause, &appErr) {
			return ExtractResult{}, cause
		}
		if errors.Is(cause, syscall.ENOSPC) {
			return ExtractResult{}, fail("磁盘空间不足，无法解压 Core", http.StatusInsufficientStorage)
		}
		return ExtractResult{}, fail("Core 解压失败："+cause.Error(), http.StatusBadRequest)
	}

	in, err := os.Open(archive)
	if err != nil {
		return cleanup(err)
	}
	defer in.Close()

	gz, err := gzip.NewReader(in)
	if err != nil {
		return cleanup(err)
	}
	defer gz.Close()

	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return cleanup(err)
	}
	var written int64
	buf := make([]byte, 32*1024)
	for {
		if ctx != nil && ctx.Err() != nil {
			_ = out.Close()
			return cleanup(fail("Core 解压已取消", http.StatusBadRequest))
		}
		n, readErr := gz.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxSize {
				_ = out.Close()
				return cleanup(fail("Core 解压后超过大小限制", http.StatusBadRequest))
			}
			if _, writeErr := out.Write(buf[:n]); writeErr != nil {
				_ = out.Close()
				return cleanup(writeErr)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = out.Close()
			return cleanup(readErr)
		}
	}
	if err := out.Close(); err != nil {
		return cleanup(err)
	}

	arch := ELFArchitecture(tmp)
	if arch == "" {
		return cleanup(fail("Core 不是可执行的静态 Linux ELF 文件", http.StatusBadRequest))
	}
	if opts.Arch != "" && arch != opts.Arch {
		return cleanup(fail(fmt.Sprintf("Core 架构不匹配：需要 %s，实际 %s", opts.Arch, arch), http.StatusBadRequest))
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return cleanup(err)
	}
	if err := os.Rename(tmp, destination); err != nil {
		return cleanup(err)
	}
	return ExtractResult{Size: written, SHA256: digest}, nil
}
