package server

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/echohuhu/colab-studio/internal/backend"
	"github.com/echohuhu/colab-studio/internal/console"
	"github.com/echohuhu/colab-studio/internal/host"
	"github.com/echohuhu/colab-studio/internal/images"
	"github.com/echohuhu/colab-studio/internal/updates"
	"github.com/echohuhu/colab-studio/internal/webui"
)

type Options struct {
	Port      int
	Host      *host.HostToolchain
	AutoSync  bool
	EnableMCP bool
	Version   string
}

type StudioApp struct {
	Backend     *backend.RealBackend
	Handler     http.Handler
	API, Comfy  http.Handler
	db          *console.Store
	images      *images.Service
	queue       requestQueue
	tunnels     sync.Mutex
	configMu    sync.RWMutex
	preferences preferences
	cancel      context.CancelFunc
	workers     sync.WaitGroup
}

func New(opts Options) *StudioApp {
	app, err := Open(opts)
	if err != nil {
		panic(err)
	}
	return app
}

func Open(opts Options) (*StudioApp, error) {
	accessPolicy, err := accessFromEnv()
	if err != nil {
		return nil, err
	}
	port := opts.Port
	if port == 0 {
		port = 4780
	}
	b := backend.NewRealBackend(backend.Options{
		Host: opts.Host,
		Port: port,
	})
	db, err := console.Open(b.Host.DataDir)
	if err != nil {
		b.Dispose()
		return nil, fmt.Errorf("打开控制台数据库失败: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	app := &StudioApp{Backend: b, db: db, cancel: cancel}
	app.images = images.New(filepath.Join(b.Host.DataDir, "images"), app.imageTarget, b.SetBusy, app.exportImage)
	prefs := preferences{Concurrency: 1, RetentionDays: 30, Transport: "auto"}
	_ = db.Get("settings", "preferences", &prefs)
	app.apply(prefs)

	mux := http.NewServeMux()
	mountAPIRoutes(mux, b)
	app.mountConsole(mux, opts, accessPolicy.admin != nil, port)
	mux.Handle("/api/drive/", b.DriveHandler())
	updater := updates.Handler(ctx, b.Host.DataDir, opts.Version)
	mux.Handle("/api/updates", updater)
	mux.Handle("/api/updates/", updater)
	mux.Handle("/api/inference/", http.StripPrefix("/api/inference", http.HandlerFunc(app.inference)))
	mux.Handle("/api/", http.NotFoundHandler())
	mux.Handle("/", webui.Handler())

	root := http.NewServeMux()
	root.Handle("/", accessPolicy.wrap(mux, false))
	var mcp http.Handler = http.NotFoundHandler()
	if opts.EnableMCP {
		tools := http.NewServeMux()
		mountMCPRoutes(tools, b)
		mcp = (&access{}).wrap(tools, false)
	}
	root.Handle("/mcp", mcp)
	root.Handle("/mcp/", mcp)
	app.Handler = root
	app.API = http.HandlerFunc(app.authorized)
	app.Comfy = accessPolicy.wrap(http.HandlerFunc(app.comfy), true)
	events, unsubscribe := b.Subscribe()
	app.workers.Add(1)
	go func() {
		defer app.workers.Done()
		defer unsubscribe()
		app.observe(ctx, events)
	}()
	if opts.AutoSync {
		app.workers.Add(1)
		go func() {
			defer app.workers.Done()
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				b.SyncAll()
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	return app, nil
}

func (a *StudioApp) Dispose() {
	a.cancel()
	a.images.Close()
	a.workers.Wait()
	a.Backend.Dispose()
	a.db.Close()
}
