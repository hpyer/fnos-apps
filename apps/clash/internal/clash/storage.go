package clash

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var safeIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,159}$`)

// SafeID validates an identifier against path traversal and unsafe characters.
func SafeID(value, label string) (string, error) {
	if label == "" {
		label = "标识"
	}
	if !safeIDRe.MatchString(value) || strings.Contains(value, "..") {
		return "", fail(label+"无效", http.StatusBadRequest)
	}
	return value, nil
}

// RandomSecret returns a hex-encoded cryptographically random secret of `numBytes` bytes.
func RandomSecret(numBytes int) string {
	b := make([]byte, numBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// EnsureDir creates a directory hierarchy and enforces mode on the leaf directory.
func EnsureDir(directory string, mode os.FileMode) error {
	if err := os.MkdirAll(directory, mode); err != nil {
		return err
	}
	return os.Chmod(directory, mode)
}

// AtomicWrite writes data to a temporary file and atomically renames it into place.
func AtomicWrite(file string, data []byte, mode os.FileMode) error {
	tmp := fmt.Sprintf("%s.%s.tmp", file, RandomSecret(8))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, file); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// AtomicJSON marshals value with indentation and writes it atomically.
func AtomicJSON(file string, value any, mode os.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return AtomicWrite(file, data, mode)
}

// ReadJSON reads and decodes a JSON file. Returns (false, nil) if the file does not exist.
func ReadJSON(file string, dst any) (bool, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, fail("状态文件损坏："+filepath.Base(file), http.StatusBadRequest)
	}
	return true, nil
}

// HashFile returns the lowercase hex SHA-256 digest of file.
func HashFile(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// PathExists reports whether target exists using Lstat (does not follow symlinks).
func PathExists(target string) (bool, error) {
	_, err := os.Lstat(target)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// IsInside reports whether child resolves to parent or inside parent.
func IsInside(parent, child string) bool {
	root, err1 := filepath.Abs(parent)
	target, err2 := filepath.Abs(child)
	if err1 != nil || err2 != nil {
		return false
	}
	return target == root || strings.HasPrefix(target, root+string(filepath.Separator))
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return os.Chmod(dst, mode)
}
