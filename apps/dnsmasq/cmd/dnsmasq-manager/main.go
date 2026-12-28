package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/hpyer/fnos-apps/apps/dnsmasq/internal/dnsmasq"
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
	portFlag := flag.Int("port", 0, "local development TCP port")
	flag.Parse()

	appRoot := os.Getenv("TRIM_APPDEST")
	if appRoot == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		// Binary lives at app/bin/<arch>/dnsmasq-manager -> appRoot is app/
		appRoot = filepath.Dir(filepath.Dir(filepath.Dir(exe)))
	}

	dataRoot := os.Getenv("TRIM_PKGVAR")
	if dataRoot == "" {
		abs, err := filepath.Abs(filepath.Join(".local", "var"))
		if err != nil {
			return err
		}
		dataRoot = abs
	}

	binary := os.Getenv("DNSMASQ_BINARY")
	if binary == "" {
		binary = filepath.Join(appRoot, "bin", "dnsmasq")
	}

	assetsDir := *assetsFlag
	if assetsDir == "" {
		if envWeb := os.Getenv("DNSMASQ_WEB_DIR"); envWeb != "" {
			assetsDir = envWeb
		} else {
			assetsDir = filepath.Join(appRoot, "web")
		}
	}

	manager := dnsmasq.NewManager(dataRoot, dnsmasq.Options{
		AppRoot: appRoot,
		Binary:  binary,
	})
	if err := manager.Init(); err != nil {
		return err
	}
	if manager.Settings.AutoStart {
		go func() {
			if _, err := manager.Start(); err != nil {
				manager.LastError = err.Error()
			}
		}()
	}

	serveOpts := dnsmasq.ServeOptions{
		AssetsDir: assetsDir,
	}
	if !*dev && os.Getenv("TRIM_APPDEST") != "" {
		serveOpts.Socket = filepath.Join(os.Getenv("TRIM_APPDEST"), "app.sock")
	} else {
		port := *portFlag
		if port == 0 {
			port = 3084
			if envPort := os.Getenv("PORT"); envPort != "" {
				if parsed, err := strconv.Atoi(envPort); err == nil && parsed > 0 {
					port = parsed
				}
			}
		}
		serveOpts.DevPort = &port
	}

	web, err := dnsmasq.Serve(manager, serveOpts)
	if err != nil {
		_ = manager.Close()
		return err
	}
	if serveOpts.Socket == "" {
		fmt.Printf("Dnsmasq 管理页：http://%s%s/\n", web.Addr, dnsmasq.Prefix)
	} else {
		fmt.Println("Dnsmasq 管理服务已启动")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	<-sigCh

	_ = manager.Close()
	_ = web.Close()
	return nil
}
