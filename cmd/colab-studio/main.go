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
	"syscall"
	"time"

	"github.com/echohuhu/colab-studio/internal/server"
)

var Version = "dev"

func defaultPort() int {
	if p := os.Getenv("PORT"); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			return n
		}
	}
	return 4780
}

func main() {
	var port int
	flag.IntVar(&port, "port", defaultPort(), "First loopback port (console, API, ComfyUI)")
	flag.IntVar(&port, "p", defaultPort(), "First loopback port")
	host := flag.String("host", "127.0.0.1", "Loopback address")
	version := flag.Bool("version", false, "Print version and exit")
	mcp := flag.Bool("mcp", os.Getenv("CC_ENABLE_MCP") == "1", "Enable local MCP")
	flag.Parse()
	if *version {
		fmt.Printf("colab-console %s\n", Version)
		return
	}
	if *host == "localhost" {
		*host = "127.0.0.1"
	}
	if !net.ParseIP(*host).IsLoopback() || port < 1 || port > 65533 {
		log.Fatal("请使用回环地址和有效的起始端口")
	}
	if err := serve(*host, port, *mcp); err != nil {
		log.Fatal(err)
	}
}

func serve(host string, port int, mcp bool) error {
	var listeners [3]net.Listener
	for i := range listeners {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port+i)))
		if err != nil {
			return err
		}
		defer ln.Close()
		listeners[i] = ln
	}
	app, err := server.Open(server.Options{Port: port, AutoSync: true, EnableMCP: mcp, Version: Version})
	if err != nil {
		return err
	}
	defer app.Dispose()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	var servers []*http.Server
	failures := make(chan error, len(listeners))
	for i, handler := range []http.Handler{app.Handler, app.API, app.Comfy} {
		srv := &http.Server{Handler: handler, ReadHeaderTimeout: 12 * time.Second, IdleTimeout: 90 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
		servers = append(servers, srv)
		log.Printf("%s http://%s", []string{"Colab Console", "API", "ComfyUI"}[i], listeners[i].Addr())
		go func() {
			if err := srv.Serve(listeners[i]); !errors.Is(err, http.ErrServerClosed) {
				failures <- err
			}
		}()
	}
	select {
	case <-ctx.Done():
	case err = <-failures:
		cancel()
	}
	shutdown, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	for _, srv := range servers {
		if srv.Shutdown(shutdown) != nil {
			_ = srv.Close()
		}
	}
	return err
}
