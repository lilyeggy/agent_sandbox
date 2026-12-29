package app

import (
	"fmt"
	"os"
	"path/filepath"

	"agent-sandbox/internal/compute"
	"agent-sandbox/internal/metrics"
	"agent-sandbox/internal/runtime"
	"agent-sandbox/internal/workspace"
)

type Options struct {
	DataDir       string
	RuntimeName   string
	Runtime       runtime.Runtime
	ProjectRoot   string
	WarmPoolSizes map[string]int
}

type App struct {
	DataDir     string
	RuntimeName string
	Store       *workspace.Store
	Metrics     *metrics.Metrics
	Manager     *compute.Manager
}

func New(opts Options) (*App, error) {
	root := opts.ProjectRoot
	if root == "" {
		root = os.Getenv("SANDBOXD_ROOT")
	}
	if root == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		root = wd
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	dataDir := opts.DataDir
	if dataDir == "" {
		dataDir = os.Getenv("SANDBOXD_DATA_DIR")
	}
	if dataDir == "" {
		dataDir = filepath.Join(root, "data")
	}
	dataDir, err = filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	store, err := workspace.NewStore(dataDir)
	if err != nil {
		return nil, err
	}
	m := &metrics.Metrics{}
	rt := opts.Runtime
	if rt == nil {
		name := opts.RuntimeName
		if name == "" {
			name = os.Getenv("SANDBOXD_RUNTIME")
		}
		if name == "" {
			name = "local"
		}
		switch name {
		case "local":
			rt = runtime.NewLocalRuntime()
		case "cloud-hypervisor", "cloud", "vm":
			rt, err = runtime.NewCloudHypervisorRuntime(root)
			if err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unknown runtime: %q", name)
		}
	}
	mgr, err := compute.NewManager(store, rt, m, opts.WarmPoolSizes)
	if err != nil {
		return nil, err
	}
	return &App{
		DataDir:     dataDir,
		RuntimeName: rt.Name(),
		Store:       store,
		Metrics:     m,
		Manager:     mgr,
	}, nil
}

func (a *App) Close() {
	if a.Manager != nil {
		a.Manager.Close()
	}
}
