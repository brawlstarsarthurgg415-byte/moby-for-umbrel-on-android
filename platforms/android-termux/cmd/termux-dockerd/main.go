// termux-dockerd: Docker-compatible API socket for Umbrel on Android/Termux.
// Point Umbrel at it with:  export DOCKER_HOST=unix://$HOME/.termux-engine/docker.sock
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/moby/moby/v2/platforms/android-termux/dockerapi"
	"github.com/moby/moby/v2/platforms/android-termux/images"
)

func main() {
	home, _ := os.UserHomeDir()
	data := flag.String("data", filepath.Join(home, ".termux-engine"), "state directory (same as termux-compose --data)")
	sock := flag.String("socket", "", "unix socket path (default <data>/docker.sock)")
	tcp := flag.String("tcp", "", "optional TCP listen address, e.g. 127.0.0.1:2375")
	platform := flag.String("platform", "linux/arm64", "image platform")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, *data, *sock, *tcp, *platform, nil); err != nil {
		fmt.Fprintln(os.Stderr, "termux-dockerd:", err)
		os.Exit(1)
	}
}

// serve runs until ctx ends. ready (optional) is closed once the socket accepts connections.
func serve(ctx context.Context, data, sock, tcp, platform string, ready chan<- struct{}) error {
	if sock == "" {
		sock = filepath.Join(data, "docker.sock")
	}
	if err := os.MkdirAll(data, 0o755); err != nil {
		return err
	}
	store, err := images.Open(data, platform)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: (&dockerapi.Server{Data: data, Store: store}).Handler(), ReadHeaderTimeout: 10 * time.Second}

	_ = os.Remove(sock) // stale socket from a previous run
	ul, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	_ = os.Chmod(sock, 0o600) // only this Android user may talk to it
	go func() { _ = srv.Serve(ul) }()
	fmt.Println("listening on unix://" + sock)
	if tcp != "" {
		tl, err := net.Listen("tcp", tcp)
		if err != nil {
			return err
		}
		go func() { _ = srv.Serve(tl) }()
		fmt.Println("listening on tcp://" + tcp)
	}
	if ready != nil {
		close(ready)
	}
	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	_ = os.Remove(sock)
	return nil
}
