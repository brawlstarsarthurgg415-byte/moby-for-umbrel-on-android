package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/moby/moby/v2/platforms/android-termux/vmlab"
)

func main() {
	rootDefault := filepath.Join(os.Getenv("HOME"), ".local", "share", "termux-engine")
	root := flag.String("root", rootDefault, "persistent VM Lab state and disk directory")
	addr := flag.String("listen", "127.0.0.1:2375", "loopback Docker API proxy listen address")
	ram := flag.Int("ram-mib", 1024, "shared guest RAM in MiB (768-2048)")
	cpus := flag.Int("cpus", 2, "shared guest vCPU count (1-4)")
	disk := flag.Int("disk-gib", 12, "shared guest virtual disk size in GiB (8-64)")
	flag.Parse()

	host, _, err := net.SplitHostPort(*addr)
	if err != nil {
		log.Fatalf("invalid listen address: %v", err)
	}
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		log.Fatal("refusing to expose the Docker API proxy outside loopback")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("resolve Termux home: %v", err)
	}
	share := os.Getenv("UMBREL_DATA_DIR")
	if share == "" { share = filepath.Join(home, "umbrel-data") }
	lab, err := vmlab.New(vmlab.Config{
		Root: filepath.Join(*root, "vm-lab"),
		Home: share,
		RAMMiB: *ram,
		CPUs: *cpus,
		DiskGiB: *disk,
		Logger: log.New(os.Stderr, "[vm-lab] ", log.LstdFlags),
	})
	if err != nil {
		log.Fatalf("configure VM Lab: %v", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	go func() {
		if err := lab.Start(ctx); err != nil && ctx.Err() == nil {
			log.Printf("VM Lab is unavailable: %v", err)
		}
	}()

	server := &http.Server{
		Addr:              *addr,
		Handler:           lab.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serverErr := make(chan error, 1)
	go func() {
		log.Printf("VM Lab supervisor started; HTTP control and Docker API proxy listen on %s", *addr)
		serverErr <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		log.Printf("stopping VM Lab supervisor")
	case err := <-serverErr:
		if err != nil && err != http.ErrServerClosed {
			log.Printf("VM Lab API server stopped: %v", err)
		}
		cancel()
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = server.Shutdown(shutdownCtx)
	shutdownCancel()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer stopCancel()
	if err := lab.Stop(stopCtx); err != nil {
		log.Printf("VM Lab shutdown: %v", err)
	}
	fmt.Fprintln(os.Stderr, "VM Lab supervisor stopped")
}
