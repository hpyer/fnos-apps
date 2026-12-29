package clash

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"syscall"
	"time"
)

// MaxCoreDownload limits downloaded core archives to 128 MiB.
const MaxCoreDownload int64 = 128 * 1024 * 1024

var sha256Hex64Re = regexp.MustCompile(`^[a-f0-9]{64}$`)

// RequestFunc performs an HTTP GET with caller-owned origin/redirect checks.
type RequestFunc func(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, error)

type retryableError struct {
	err    error
	status int
}

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

func isTransientError(err error) bool {
	if err == nil {
		return false
	}
	var re *retryableError
	if errors.As(err, &re) {
		if re.status == 0 || re.status == 408 || re.status == 500 || re.status == 502 || re.status == 503 || re.status == 504 {
			return true
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ETIMEDOUT) || errors.Is(err, syscall.EPIPE) || errors.Is(err, io.ErrUnexpectedEOF)
}

// VerifiedDownloadOptions configures DownloadVerified.
type VerifiedDownloadOptions struct {
	URL         string
	Destination string
	SHA256      string
	Size        int64
	Request     RequestFunc
	Progress    func(received, total int64)
	Label       string
	Timeout     time.Duration
	RetryBase   time.Duration
	MaxSize     int64
}

// DownloadVerified downloads a file to destination while enforcing pinned SHA-256 and exact size.
func DownloadVerified(ctx context.Context, opts VerifiedDownloadOptions) (int64, error) {
	maxSize := opts.MaxSize
	if maxSize <= 0 {
		maxSize = MaxCoreDownload
	}
	if !sha256Hex64Re.MatchString(opts.SHA256) || opts.Size <= 0 || opts.Size > maxSize {
		return 0, fail("下载元数据无效，请重新检查版本", http.StatusBadRequest)
	}
	label := opts.Label
	if label == "" {
		label = "文件"
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	retryBase := opts.RetryBase
	if retryBase <= 0 {
		retryBase = 800 * time.Millisecond
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastErr error
	const maxRetries = 3
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if opCtx.Err() != nil {
			lastErr = opCtx.Err()
			break
		}
		received, err := downloadVerifiedOnce(opCtx, opts, maxSize)
		if err == nil {
			return received, nil
		}
		lastErr = err
		_ = os.Remove(opts.Destination)
		if opCtx.Err() != nil || !isTransientError(err) || attempt >= maxRetries {
			break
		}
		select {
		case <-time.After(retryBase * (1 << attempt)):
		case <-opCtx.Done():
			lastErr = opCtx.Err()
		}
	}
	if ctx.Err() != nil {
		return 0, fail(label+"下载已取消", http.StatusBadRequest)
	}
	if opCtx.Err() != nil {
		return 0, fail(label+"下载超时，请检查 NAS 网络后重试", http.StatusBadRequest)
	}
	if errors.Is(lastErr, syscall.ENOSPC) {
		return 0, fail("磁盘空间不足，下载已停止", http.StatusInsufficientStorage)
	}
	if errors.Is(lastErr, syscall.EACCES) || errors.Is(lastErr, syscall.EPERM) {
		return 0, fail("无法写入下载文件，请检查应用数据目录权限", http.StatusBadRequest)
	}
	msg := "未知错误"
	if lastErr != nil {
		msg = lastErr.Error()
	}
	return 0, fail(label+"下载失败："+msg, http.StatusBadRequest)
}

func downloadVerifiedOnce(ctx context.Context, opts VerifiedDownloadOptions, maxSize int64) (int64, error) {
	resp, err := opts.Request(ctx, opts.URL, map[string]string{"accept-encoding": "identity"})
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, &retryableError{err: fmt.Errorf("文件下载请求失败：HTTP %d", resp.StatusCode), status: resp.StatusCode}
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		if declared, err := strconv.ParseInt(cl, 10, 64); err == nil && declared > 0 && declared != opts.Size {
			return 0, errors.New("下载文件大小与版本记录不符")
		}
	}
	f, err := os.OpenFile(opts.Destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	hasher := sha256.New()
	var received int64
	buf := make([]byte, 32*1024)
	for {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			received += int64(n)
			if received > opts.Size || received > maxSize {
				return 0, errors.New("下载文件超过预期大小")
			}
			if _, wErr := f.Write(buf[:n]); wErr != nil {
				return 0, wErr
			}
			hasher.Write(buf[:n])
			if opts.Progress != nil {
				opts.Progress(received, opts.Size)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, readErr
		}
	}
	if received != opts.Size {
		return 0, &retryableError{err: errors.New("下载文件大小不符，传输提前结束")}
	}
	if hex.EncodeToString(hasher.Sum(nil)) != opts.SHA256 {
		return 0, errors.New("下载文件 SHA256 校验失败")
	}
	return received, nil
}

// UnverifiedDownloadResult returns size and computed SHA-256 of a fallback download.
type UnverifiedDownloadResult struct {
	Size   int64
	SHA256 string
}

// DownloadUnverified downloads a file without a pre-pinned checksum and returns its computed SHA-256.
func DownloadUnverified(ctx context.Context, rawURL, destination string, request RequestFunc, progress func(received, total int64), label string, maxBytes int64, timeout time.Duration) (UnverifiedDownloadResult, error) {
	if label == "" {
		label = "Core"
	}
	if maxBytes <= 0 {
		maxBytes = MaxCoreDownload
	}
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastErr error
	for attempt := 0; attempt <= 2; attempt++ {
		if opCtx.Err() != nil {
			lastErr = opCtx.Err()
			break
		}
		res, err := func() (UnverifiedDownloadResult, error) {
			resp, err := request(opCtx, rawURL, map[string]string{"accept-encoding": "identity"})
			if err != nil {
				return UnverifiedDownloadResult{}, err
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return UnverifiedDownloadResult{}, &retryableError{err: fmt.Errorf("文件下载请求失败：HTTP %d", resp.StatusCode), status: resp.StatusCode}
			}
			f, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return UnverifiedDownloadResult{}, err
			}
			defer f.Close()
			hasher := sha256.New()
			var received int64
			buf := make([]byte, 32*1024)
			for {
				if opCtx.Err() != nil {
					return UnverifiedDownloadResult{}, opCtx.Err()
				}
				n, readErr := resp.Body.Read(buf)
				if n > 0 {
					received += int64(n)
					if received > maxBytes {
						return UnverifiedDownloadResult{}, errors.New("下载文件超过大小限制")
					}
					if _, wErr := f.Write(buf[:n]); wErr != nil {
						return UnverifiedDownloadResult{}, wErr
					}
					hasher.Write(buf[:n])
					if progress != nil {
						progress(received, 0)
					}
				}
				if readErr == io.EOF {
					break
				}
				if readErr != nil {
					return UnverifiedDownloadResult{}, readErr
				}
			}
			return UnverifiedDownloadResult{Size: received, SHA256: hex.EncodeToString(hasher.Sum(nil))}, nil
		}()
		if err == nil {
			return res, nil
		}
		lastErr = err
		_ = os.Remove(destination)
		if ctx.Err() != nil || !isTransientError(err) || attempt >= 2 {
			break
		}
		select {
		case <-time.After(800 * time.Millisecond * (1 << attempt)):
		case <-opCtx.Done():
			lastErr = opCtx.Err()
		}
	}
	if ctx.Err() != nil {
		return UnverifiedDownloadResult{}, fail(label+"下载已取消", http.StatusBadRequest)
	}
	if errors.Is(lastErr, syscall.ENOSPC) {
		return UnverifiedDownloadResult{}, fail("磁盘空间不足，下载已停止", http.StatusInsufficientStorage)
	}
	msg := "未知错误"
	if lastErr != nil {
		msg = lastErr.Error()
	}
	return UnverifiedDownloadResult{}, fail(label+"下载失败："+msg, http.StatusBadRequest)
}

// DownloadedText holds a downloaded subscription/config document and its HTTP validators.
type DownloadedText struct {
	Text         string
	ETag         string
	LastModified string
	Size         int64
}

// DownloadText downloads a UTF-8 text document enforcing a hard size limit.
func DownloadText(ctx context.Context, rawURL string, request RequestFunc, maxBytes int64, timeout time.Duration, label string) (DownloadedText, error) {
	if maxBytes <= 0 {
		maxBytes = 8 * 1024 * 1024
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if label == "" {
		label = "订阅内容"
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := request(opCtx, rawURL, map[string]string{"accept-encoding": "identity"})
	if err != nil {
		var appErr *AppError
		if errors.As(err, &appErr) {
			return DownloadedText{}, err
		}
		if ctx.Err() != nil {
			return DownloadedText{}, fail(label+"下载已取消", http.StatusBadRequest)
		}
		if opCtx.Err() != nil {
			return DownloadedText{}, fail(label+"下载超时", http.StatusBadRequest)
		}
		return DownloadedText{}, fail(label+"下载失败："+err.Error(), http.StatusBadRequest)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		status := http.StatusBadRequest
		if resp.StatusCode == http.StatusNotFound {
			status = http.StatusNotFound
		}
		return DownloadedText{}, fail(fmt.Sprintf("%s下载失败：HTTP %d", label, resp.StatusCode), status)
	}

	var buf bytes.Buffer
	tmp := make([]byte, 16*1024)
	for {
		n, readErr := resp.Body.Read(tmp)
		if n > 0 {
			if int64(buf.Len()+n) > maxBytes {
				return DownloadedText{}, fail(fmt.Sprintf("%s超过 %.0f MiB 限制", label, float64(maxBytes)/(1024*1024)), http.StatusBadRequest)
			}
			buf.Write(tmp[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return DownloadedText{}, fail(label+"下载已取消", http.StatusBadRequest)
			}
			return DownloadedText{}, fail(label+"下载失败："+readErr.Error(), http.StatusBadRequest)
		}
	}
	if buf.Len() == 0 {
		return DownloadedText{}, fail(label+"为空", http.StatusBadRequest)
	}
	return DownloadedText{
		Text:         buf.String(),
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
		Size:         int64(buf.Len()),
	}, nil
}
