package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"agent-sandbox/internal/app"
	"agent-sandbox/internal/httpapi"
)

func parseWarmPool(s string) map[string]int {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	out := map[string]int{}
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name, countStr, has := strings.Cut(item, "=")
		name = strings.TrimSpace(name)
		count := 1
		if has && strings.TrimSpace(countStr) != "" {
			n, err := strconv.Atoi(strings.TrimSpace(countStr))
			if err != nil {
				log.Fatalf("invalid warm pool count in %q: %v", item, err)
			}
			count = n
		}
		out[name] = count
	}
	return out
}

func main() {
	host := flag.String("host", "127.0.0.1", "listen host")
	port := flag.Int("port", 8787, "listen port")
	dataDir := flag.String("data-dir", "", "data directory (contains workspaces/)")
	runtimeName := flag.String("runtime", envOr("SANDBOXD_RUNTIME", "local"), "local | cloud-hypervisor")
	root := flag.String("root", "", "project root holding bin/, vendor/, images/")
	warmPool := flag.String("warm-pool", "", "pre-booted warm VM pool sizes, e.g. cpu.small=2,cpu.large=1")
	fsURL := flag.String("fs-url", envOr("FS_BASE_URL", ""), "external FS base URL (empty = local directory mode)")
	mountRoot := flag.String("mount-root", envOr("SANDBOXD_MOUNT_ROOT", ""), "host mount root of the external FS (default /run/agentfs when -fs-url is set)")
	branchMountRoot := flag.String("branch-mount-root", envOr("SANDBOXD_BRANCH_MOUNT_ROOT", ""), "host branch mount root of agentfsd --fuse-branch-root (enables branch mounts)")
	flag.Parse()

	a, err := app.New(app.Options{
		DataDir:         *dataDir,
		RuntimeName:     *runtimeName,
		ProjectRoot:     *root,
		WarmPoolSizes:   parseWarmPool(*warmPool),
		FSBaseURL:       *fsURL,
		MountRoot:       *mountRoot,
		BranchMountRoot: *branchMountRoot,
	})
	if err != nil {
		log.Fatalf("init app: %v", err)
	}
	defer a.Close()

	ln, err := net.Listen("tcp", net.JoinHostPort(*host, strconv.Itoa(*port)))
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: httpapi.NewHandler(a)}

	fmt.Printf("sandboxd (go) listening on http://%s\n", ln.Addr().String())
	fmt.Printf("runtime:  %s\n", a.RuntimeName)
	fmt.Printf("data dir: %s\n", a.DataDir)
	if a.FSBaseURL != "" {
		fmt.Printf("fs url:          %s\n", a.FSBaseURL)
		fmt.Printf("mount:           %s\n", a.MountRoot)
		if *branchMountRoot != "" {
			fmt.Printf("branch mount:    %s\n", *branchMountRoot)
		}
	}
	wsList := a.Store.List()
	ids := make([]string, 0, len(wsList))
	for _, ws := range wsList {
		ids = append(ids, ws.ID)
	}
	fmt.Printf("workspaces: %v\n", ids)
	if *warmPool != "" {
		fmt.Printf("warm pool: %s (filling in background)\n", *warmPool)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
