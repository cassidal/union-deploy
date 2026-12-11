package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"uniondeploy/internal/dashboard"
	"uniondeploy/internal/inventory"
)

func uiCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("ui", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	port := flags.Uint("port", 8787, "")
	path := flags.String("inventory", "", "")
	dir := flags.String("state-dir", "", "")
	bundle := flags.String("agent-bundle", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *port > 65535 {
		return usage(stderr)
	}
	var err error
	if *path == "" {
		*path, err = inventory.DefaultPath()
		if err != nil {
			return 1
		}
	}
	if *dir == "" {
		*dir = filepath.Join(filepath.Dir(*path), "ui")
	}
	if *bundle == "" {
		executable, e := os.Executable()
		if e != nil {
			return 1
		}
		*bundle = filepath.Join(filepath.Dir(executable), "releases", "union-v1-linux-amd64.tar.gz")
	}
	*bundle, err = filepath.Abs(*bundle)
	if err != nil {
		return 1
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		fmt.Fprintln(stderr, "cannot bind UI loopback port")
		return 1
	}
	defer listener.Close()
	token := make([]byte, 32)
	if _, err = rand.Read(token); err != nil {
		return 1
	}
	address := listener.Addr().String()
	ui, err := dashboard.New(dashboard.Config{Inventory: *path, StateDir: *dir, Address: address, Token: hex.EncodeToString(token), AgentBundle: *bundle})
	if err != nil {
		fmt.Fprintln(stderr, "cannot open private UI state; check permissions and other running UI instances")
		return 1
	}
	defer ui.Close()
	server := &http.Server{Handler: ui, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	fmt.Fprintf(stdout, "Union Deploy UI: http://%s/#token=%s\nLocal session link; keep it private. Ctrl+C stops the UI, not your agents.\n", address, hex.EncodeToString(token))
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err = <-served:
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if shutdownErr := server.Shutdown(shutdown); shutdownErr != nil {
			_ = server.Close()
		}
		err = <-served
	}

	if err != nil && err != http.ErrServerClosed {
		return 1
	}
	return 0
}
