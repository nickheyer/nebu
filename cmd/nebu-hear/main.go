package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/lotekrelay/nebu/pkg/asr"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/hear"
	"github.com/lotekrelay/nebu/pkg/proc"
)

var releaseVersion string

func main() {
	proc.Init()
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "nebu-hear:", err)
		os.Exit(1)
	}
}

// The release/module version, devel for dev builds
func buildVersion() string {
	if releaseVersion != "" {
		return releaseVersion
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "devel"
}

// Loads the model and serves it until SIGTERM or interrupt, then gives requests in flight a moment to finish
func run(args []string, out, errw io.Writer) error {
	fs := flag.NewFlagSet("nebu-hear", flag.ContinueOnError)
	fs.SetOutput(errw)
	listen := fs.String("listen", "127.0.0.1:0", "address to serve on")
	library := fs.String("library", "", "ONNX Runtime's shared library, such as /usr/lib/libonnxruntime.so")
	dir := fs.String("model", "", "directory of the model's ONNX graphs, vocabulary and config")
	served := fs.String("served", "", "model name the server answers to, the directory when empty")
	threads := fs.Int("threads", 0, "CPU threads per graph. Set 0 to use the ONNX Runtime default.")
	version := fs.Bool("version", false, "print the version")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *version {
		_, err := fmt.Fprintln(out, "nebu-hear "+buildVersion())
		return err
	}
	if fs.NArg() > 0 || *library == "" || *dir == "" {
		return errors.New("usage: nebu-hear --listen host:port --library libonnxruntime.so --model DIR [--served NAME] [--threads N]")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(errw, nil))
	began := time.Now()
	model, err := asr.Load(*library, *dir, *threads)
	if err != nil {
		return err
	}
	defer model.Close()
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	server := &hear.Server{Model: model, Served: *served, Decode: audio.FFmpeg(), Log: log}
	if server.Served == "" {
		server.Served = strings.TrimRight(*dir, "/")
	}
	srv := &http.Server{Handler: server, ReadHeaderTimeout: 10 * time.Second}
	log.Info("hearing", "addr", ln.Addr().String(), "model", *dir, "served", server.Served, "loaded", time.Since(began).Round(time.Millisecond))
	stopped := make(chan error, 1)
	go func() { stopped <- srv.Serve(ln) }()
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
	}
	drain, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(drain)
	return nil
}
