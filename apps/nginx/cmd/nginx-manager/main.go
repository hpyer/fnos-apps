package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/hpyer/fnos-apps/apps/nginx/internal/nginx"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
}

func run() error {
	dev := flag.Bool("dev", false, "run in local development mode")
	assetsFlag := flag.String("assets", "", "path to built web assets directory")
	devPortFlag := flag.Int("port", 3083, "local development TCP port")
	flag.Parse()

	if !*dev && os.Getuid() == 0 {
		return errors.New("Nginx 应用必须以应用用户运行")
	}

	root := os.Getenv("TRIM_PKGVAR")
	if root == "" && *dev {
		abs, err := filepath.Abs(".local/nginx")
		if err != nil {
			return err
		}
		root = abs
	}
	if root == "" {
		return errors.New("缺少 TRIM_PKGVAR")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}

	shareRoot, err := resolveShareRoot(*dev, root)
	if err != nil {
		return err
	}

	manager := nginx.NewManager(root, nginx.Options{ShareRoot: shareRoot})
	if err := manager.Init(); err != nil {
		return err
	}

	appDir := os.Getenv("TRIM_APPDEST")
	assetsDir := *assetsFlag
	if assetsDir == "" {
		if appDir != "" {
			assetsDir = filepath.Join(appDir, "web")
		} else {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			// Binary lives at app/bin/<arch>/nginx-manager -> assets at app/web
			assetsDir = filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(exe))), "web")
		}
	}

	versionPaths := []string{}
	if appDir != "" {
		versionPaths = append(versionPaths, filepath.Join(appDir, "version"))
	}
	versionPaths = append(versionPaths,
		filepath.Join(filepath.Dir(assetsDir), "version"),
		filepath.Join("native", "manifest"),
	)

	serveOpts := nginx.ServeOptions{
		AssetsDir:    assetsDir,
		VersionPaths: versionPaths,
	}
	if *dev {
		port := *devPortFlag
		serveOpts.DevPort = &port
	} else {
		if appDir == "" {
			return errors.New("缺少 TRIM_APPDEST")
		}
		serveOpts.Socket = filepath.Join(appDir, "app.sock")
	}

	service, err := nginx.Serve(manager, serveOpts)
	if err != nil {
		_ = manager.Close()
		return err
	}

	if *dev {
		fmt.Printf("Nginx 管理页：http://%s%s/\n", service.Addr, nginx.Prefix)
	} else {
		fmt.Println("Nginx 管理服务已启动")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	<-sigCh

	_ = service.Close()
	_ = manager.Close()
	return nil
}

func resolveShareRoot(dev bool, root string) (string, error) {
	if dev {
		return filepath.Abs(".local/nginx-share")
	}
	for _, value := range strings.Split(os.Getenv("TRIM_DATA_SHARE_PATHS"), ":") {
		if value != "" && filepath.Base(value) == "nginx-for-fnos" {
			if filepath.Base(filepath.Dir(value)) == "@appshare" {
				return value, nil
			}
			return "", errors.New("无法确定 nginx-for-fnos 的应用共享目录")
		}
	}
	if filepath.Base(root) == "nginx-for-fnos" && filepath.Base(filepath.Dir(root)) == "@appdata" {
		return filepath.Join(filepath.Dir(filepath.Dir(root)), "@appshare", "nginx-for-fnos"), nil
	}
	return "", errors.New("无法确定 nginx-for-fnos 的应用共享目录")
}
