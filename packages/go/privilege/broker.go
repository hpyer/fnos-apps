package privilege

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	loginUserRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,31}$`)
	suPromptRe    = regexp.MustCompile(`Password[:：]|密码[:：]`)
	sudoPromptRe  = regexp.MustCompile(`SUDOPASS:|password for|\[sudo\]|密码[:：]`)
	authFailRe    = regexp.MustCompile(`(?i)Authentication failure|incorrect password|Sorry, try again|密码不正确`)
	sudoersFailRe = regexp.MustCompile(`(?i)not in the sudoers|不在 sudoers|sudoers file`)
	ttyFailRe     = regexp.MustCompile(`(?i)a terminal is required|no tty|requiretty`)
	pwdErrorRe    = regexp.MustCompile(`(?i)incorrect password|密码`)
	sudoErrorRe   = regexp.MustCompile(`(?i)not in the sudoers|sudoers`)
)

// PrivilegeError represents a privilege escalation failure with an HTTP status code.
type PrivilegeError struct {
	Message string
	Status  int
}

func (e *PrivilegeError) Error() string { return e.Message }

// RunFunc executes a command using an argument slice (never a shell).
type RunFunc func(ctx context.Context, binary string, args []string, timeout time.Duration) (string, error)

// RunOptions configures a privileged helper invocation.
type RunOptions struct {
	Password          string
	User              string
	AllowPackageOwned bool
	RunAsLoginUser    func(ctx context.Context, helper string, args []string, password, user string) (string, error)
}

// Broker implements common fnOS privilege transport for root-owned helper scripts.
type Broker struct {
	HelperDir  string
	Run        RunFunc
	Redact     func(string) string
	GetUID     func() int
	StatFile   func(string) (os.FileInfo, error)
	ChmodFile  func(string, os.FileMode) error
}

// NewBroker constructs a Broker using standard OS file operations.
func NewBroker(helperDir string, run RunFunc) *Broker {
	return &Broker{
		HelperDir: helperDir,
		Run:       run,
		Redact:    func(s string) string { return s },
		GetUID:    os.Getuid,
		StatFile:  os.Stat,
		ChmodFile: os.Chmod,
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func (b *Broker) redactText(value string) string {
	if b.Redact != nil {
		return b.Redact(value)
	}
	return value
}

// RunAsLoginUser runs helper as root by authenticating as the logged-in fnOS admin via su + sudo inside a PTY (`script`).
func (b *Broker) RunAsLoginUser(ctx context.Context, helper string, args []string, password, user string) (string, error) {
	if !loginUserRe.MatchString(user) {
		return "", &PrivilegeError{Message: "无法识别当前登录的 fnOS 用户，请重新登录后重试", Status: http.StatusUnauthorized}
	}
	if password == "" || len(password) > 512 {
		return "", &PrivilegeError{Message: "管理员密码无效", Status: http.StatusUnauthorized}
	}

	innerParts := make([]string, 0, 7+len(args))
	innerParts = append(innerParts, "sudo", "-S", "-p", "SUDOPASS:", "-u", "root", "--", helper)
	innerParts = append(innerParts, args...)
	quoted := make([]string, len(innerParts))
	for i, part := range innerParts {
		quoted[i] = shellQuote(part)
	}
	suCommand := fmt.Sprintf("su - %s -c %s", shellQuote(user), shellQuote(strings.Join(quoted, " ")))

	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	scriptBin := "script"
	if _, err := exec.LookPath(scriptBin); err != nil {
		for _, candidate := range []string{"/usr/bin/script", "/bin/script"} {
			if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				scriptBin = candidate
				break
			}
		}
	}

	cmd := exec.CommandContext(runCtx, scriptBin, "-q", "-e", "-f", "-c", suCommand, "/dev/null")
	cmd.Env = append(os.Environ(), "TERM=dumb")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", &PrivilegeError{Message: fmt.Sprintf("管理员授权启动失败：%s", err.Error()), Status: http.StatusInternalServerError}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", &PrivilegeError{Message: fmt.Sprintf("管理员授权启动失败：%s", err.Error()), Status: http.StatusInternalServerError}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", &PrivilegeError{Message: fmt.Sprintf("管理员授权启动失败：%s", err.Error()), Status: http.StatusInternalServerError}
	}

	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return "", &PrivilegeError{Message: "系统缺少 script 命令，无法进行管理员授权", Status: http.StatusInternalServerError}
		}
		return "", &PrivilegeError{Message: fmt.Sprintf("管理员授权启动失败：%s", err.Error()), Status: http.StatusInternalServerError}
	}

	var (
		mu              sync.Mutex
		outBuf          bytes.Buffer
		sentSuPassword  bool
		sentSudoPass    bool
		wg              sync.WaitGroup
	)
	handleReader := func(r io.Reader) {
		defer wg.Done()
		buf := make([]byte, 1024)
		for {
			n, readErr := r.Read(buf)
			if n > 0 {
				text := string(buf[:n])
				mu.Lock()
				outBuf.WriteString(text)
				if outBuf.Len() > 8000 {
					trimmed := outBuf.Bytes()[outBuf.Len()-8000:]
					outBuf.Reset()
					outBuf.Write(trimmed)
				}
				if !sentSuPassword && suPromptRe.MatchString(text) && !strings.Contains(text, "SUDOPASS:") {
					sentSuPassword = true
					_, _ = io.WriteString(stdin, password+"\n")
				}
				if !sentSudoPass && sentSuPassword && sudoPromptRe.MatchString(text) {
					sentSudoPass = true
					_, _ = io.WriteString(stdin, password+"\n")
				}
				mu.Unlock()
			}
			if readErr != nil {
				return
			}
		}
	}
	wg.Add(2)
	go handleReader(stdout)
	go handleReader(stderr)

	waitErr := cmd.Wait()
	_ = stdin.Close()
	wg.Wait()

	output := outBuf.String()
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return "", &PrivilegeError{Message: "管理员授权超时，请重试", Status: http.StatusForbidden}
	}
	if waitErr == nil {
		return strings.TrimSpace(output), nil
	}

	clean := output
	if password != "" {
		clean = strings.ReplaceAll(clean, password, "***")
	}
	clean = strings.TrimSpace(b.redactText(clean))
	if authFailRe.MatchString(clean) {
		return "", &PrivilegeError{Message: "管理员密码不正确，提权失败", Status: http.StatusUnauthorized}
	}
	if sudoersFailRe.MatchString(clean) {
		return "", &PrivilegeError{Message: "当前登录用户没有 sudo 权限，请检查 fnOS 管理员账号配置", Status: http.StatusForbidden}
	}
	if ttyFailRe.MatchString(clean) {
		return "", &PrivilegeError{Message: "sudo 需要终端确认，无法在后台完成授权", Status: http.StatusForbidden}
	}
	if len(clean) > 300 {
		clean = clean[:300]
	}
	if clean == "" {
		code := 1
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			code = exitErr.ExitCode()
		}
		clean = fmt.Sprintf("管理员授权失败（退出状态 %d）", code)
	}
	return "", &PrivilegeError{Message: clean, Status: http.StatusForbidden}
}

// PrivilegedRun verifies helper ownership/permissions and executes it via direct call, sudo -n, or login-user escalation.
func (b *Broker) PrivilegedRun(ctx context.Context, helper string, args []string, opts RunOptions) (string, error) {
	statFn := b.StatFile
	if statFn == nil {
		statFn = os.Stat
	}
	chmodFn := b.ChmodFile
	if chmodFn == nil {
		chmodFn = os.Chmod
	}
	getUID := b.GetUID
	if getUID == nil {
		getUID = os.Getuid
	}

	info, err := statFn(helper)
	if err == nil && info != nil {
		if info.Mode().Perm()&0o022 != 0 {
			if chmodErr := chmodFn(helper, 0o755); chmodErr == nil {
				if refreshed, rErr := statFn(helper); rErr == nil {
					info = refreshed
				}
			}
		}
		writableMask := os.FileMode(0o022)
		if opts.AllowPackageOwned {
			writableMask = 0o002
		}
		if info.Mode().Perm()&writableMask != 0 {
			return "", &PrivilegeError{Message: "系统 helper 不可被其他用户写入，已拒绝提权", Status: http.StatusInternalServerError}
		}
		if !opts.AllowPackageOwned {
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != 0 {
				return "", &PrivilegeError{Message: "系统 helper 必须由 root 拥有，已拒绝提权", Status: http.StatusInternalServerError}
			}
		}
	}

	if getUID() == 0 {
		return b.Run(ctx, helper, args, 15*time.Second)
	}

	sudoArgs := make([]string, 0, 2+len(args))
	sudoArgs = append(sudoArgs, "-n", helper)
	sudoArgs = append(sudoArgs, args...)

	if opts.Password != "" {
		if out, err := b.Run(ctx, "sudo", sudoArgs, 10*time.Second); err == nil {
			return out, nil
		}
		if opts.RunAsLoginUser != nil {
			return opts.RunAsLoginUser(ctx, helper, args, opts.Password, opts.User)
		}
		return b.RunAsLoginUser(ctx, helper, args, opts.Password, opts.User)
	}

	out, directErr := b.Run(ctx, helper, args, 15*time.Second)
	if directErr == nil {
		return out, nil
	}
	out, sudoErr := b.Run(ctx, "sudo", sudoArgs, 15*time.Second)
	if sudoErr == nil {
		return out, nil
	}
	msg := sudoErr.Error()
	if pwdErrorRe.MatchString(msg) {
		return "", &PrivilegeError{Message: "管理员密码不正确，提权失败", Status: http.StatusUnauthorized}
	}
	if sudoErrorRe.MatchString(msg) {
		return "", &PrivilegeError{Message: "当前系统不允许该用户通过 sudo 提权，请检查 fnOS 管理员账号配置", Status: http.StatusForbidden}
	}
	if msg == "" {
		msg = directErr.Error()
	}
	return "", &PrivilegeError{Message: fmt.Sprintf("无法执行系统 helper：%s", b.redactText(msg)), Status: http.StatusForbidden}
}
