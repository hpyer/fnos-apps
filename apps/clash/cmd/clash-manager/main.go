package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/hpyer/fnos-apps/apps/clash/internal/clash"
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
	appRootFlag := flag.String("app-root", "", "path to application root directory")
	portFlag := flag.Int("port", 3085, "local development TCP port")
	flag.Parse()

	if !*dev && os.Getuid() == 0 {
		return errors.New("Clash 管理服务必须以应用用户运行")
	}

	root := os.Getenv("TRIM_PKGVAR")
	if root == "" && *dev {
		abs, err := filepath.Abs(".local/clash")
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

	appRoot := *appRootFlag
	if appRoot == "" {
		appRoot = os.Getenv("TRIM_APPDEST")
	}
	if appRoot == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		// Binary lives at app/bin/<arch>/clash-manager -> appRoot is app/
		appRoot = filepath.Dir(filepath.Dir(filepath.Dir(exe)))
	}

	assetsDir := *assetsFlag
	if assetsDir == "" {
		assetsDir = filepath.Join(appRoot, "web")
	}

	manager := clash.NewManager(root, clash.ManagerOptions{AppRoot: appRoot})
	if err := manager.Init(); err != nil {
		return err
	}

	serveOpts := clash.ServeOptions{
		AssetsDir: assetsDir,
		VersionPaths: []string{
			filepath.Join(appRoot, "version"),
			filepath.Join("native", "manifest"),
		},
	}
	if *dev {
		port := *portFlag
		serveOpts.DevPort = &port
	} else {
		dest := os.Getenv("TRIM_APPDEST")
		if dest == "" {
			_ = manager.Close()
			return errors.New("缺少 TRIM_APPDEST")
		}
		serveOpts.Socket = filepath.Join(dest, "app.sock")
	}

	service, err := clash.Serve(manager, serveOpts)
	if err != nil {
		_ = manager.Close()
		return err
	}

	if *dev {
		fmt.Printf("Clash 管理页：http://%s%s/\n", service.Addr, clash.Prefix)
	} else {
		fmt.Println("Clash 管理服务已启动")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	<-sigCh

	_ = service.Close()
	_ = manager.Close()
	return nil
}
