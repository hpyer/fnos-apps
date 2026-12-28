package nginx

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runUninstallCallback(t *testing.T, extraEnv ...string) (string, string, error) {
	t.Helper()
	script := filepath.Join("..", "..", "native", "cmd", "uninstall_callback")
	cmd := exec.Command("/bin/sh", script)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, extraEnv...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func TestUninstallWizardConfig(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "native", "wizard", "uninstall"))
	if err != nil {
		t.Fatalf("read wizard/uninstall failed: %v", err)
	}
	var steps []struct {
		StepTitle string `json:"stepTitle"`
		Items     []struct {
			Type      string `json:"type"`
			Field     string `json:"field"`
			InitValue string `json:"initValue"`
			Options   []struct {
				Value string `json:"value"`
			} `json:"options"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &steps); err != nil {
		t.Fatalf("invalid wizard JSON: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("expected 1 wizard step, got %d", len(steps))
	}
	found := false
	for _, item := range steps[0].Items {
		if item.Field == "wizard_delete_data" {
			found = true
			if item.Type != "radio" || item.InitValue != "keep" {
				t.Fatalf("unexpected wizard field config: %+v", item)
			}
			values := map[string]bool{}
			for _, opt := range item.Options {
				values[opt.Value] = true
			}
			if !values["keep"] || !values["delete"] {
				t.Fatalf("wizard options must include keep and delete: %+v", item.Options)
			}
		}
	}
	if !found {
		t.Fatal("wizard_delete_data field not found")
	}
}

func TestUninstallCallbackDefaultsToKeepAndRejectsUnsafePaths(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "state.json")
	if err := os.WriteFile(marker, []byte(`{"activeVersion":"1.28.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Missing, keep, and unknown values must keep data.
	for _, envVal := range []string{"", "keep", "unknown"} {
		env := []string{"TRIM_PKGVAR=" + dir}
		if envVal != "" {
			env = append(env, "wizard_delete_data="+envVal)
		}
		out, stderr, err := runUninstallCallback(t, env...)
		if err != nil {
			t.Fatalf("value=%q failed: %v stderr=%s", envVal, err, stderr)
		}
		if !strings.Contains(out, "保留") {
			t.Fatalf("value=%q expected keep output, got %q", envVal, out)
		}
		if _, statErr := os.Stat(marker); statErr != nil {
			t.Fatalf("value=%q deleted marker unexpectedly", envVal)
		}
	}

	// Explicit delete on a non-app path (outside /vol*/@appdata/nginx-for-fnos) must be refused.
	_, stderr, err := runUninstallCallback(t, "wizard_delete_data=delete", "TRIM_PKGVAR="+dir)
	if err != nil {
		t.Fatalf("unexpected error on refused path: %v", err)
	}
	if !strings.Contains(stderr, "拒绝清理") {
		t.Fatalf("expected refusal message on stderr, got %q", stderr)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatal("non-app path should not have been deleted")
	}

	// Symlink pointing outside app scope must also be refused.
	link := filepath.Join(t.TempDir(), "nginx-for-fnos")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	_, stderr, err = runUninstallCallback(t, "wizard_delete_data=delete", "TRIM_PKGVAR="+link)
	if err != nil {
		t.Fatalf("unexpected error on symlink path: %v", err)
	}
	if !strings.Contains(stderr, "拒绝清理") {
		t.Fatalf("expected refusal message for symlink, got %q", stderr)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatal("symlink target should not have been deleted")
	}

	// Missing directory or empty TRIM_PKGVAR must be idempotent (exit 0).
	missing := filepath.Join(t.TempDir(), "already-removed")
	if _, _, err := runUninstallCallback(t, "wizard_delete_data=delete", "TRIM_PKGVAR="+missing); err != nil {
		t.Fatalf("missing dir should be idempotent: %v", err)
	}
	if _, _, err := runUninstallCallback(t, "wizard_delete_data=delete"); err != nil {
		t.Fatalf("empty TRIM_PKGVAR should be idempotent: %v", err)
	}
}
