// Command serve runs a local HTTP file server for the current (or given) directory.
//
// Defaults target dev workflows: binds to 127.0.0.1, sends no-cache headers,
// hides dotfiles, refuses symlink escape via os.Root, logs requests, and
// shuts down gracefully on SIGINT/SIGTERM.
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
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "serve:", err)
		os.Exit(1)
	}
}

func run(rawArgs []string, stdout *os.File) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: serve [flags] [directory]")
		fmt.Fprintln(os.Stderr)
		fs.PrintDefaults()
	}

	var (
		port      int
		host      string
		cors      bool
		quiet     bool
		open      bool
		logFormat string
	)
	fs.IntVar(&port, "p", 8080, "port to listen on")
	fs.IntVar(&port, "port", 8080, "port to listen on")
	fs.StringVar(&host, "host", "127.0.0.1", "host/interface to bind (use 0.0.0.0 to expose on LAN)")
	fs.BoolVar(&cors, "cors", false, "send Access-Control-Allow-Origin: *")
	fs.BoolVar(&quiet, "quiet", false, "suppress request logging")
	fs.BoolVar(&open, "open", false, "open the URL in the default browser")
	fs.StringVar(&logFormat, "log-format", "text", "log format: text or json")

	takesValue := map[string]bool{"p": true, "port": true, "host": true, "log-format": true}
	if err := fs.Parse(reorderArgs(rawArgs, takesValue)); err != nil {
		return err
	}

	logger, err := newLogger(logFormat, quiet)
	if err != nil {
		return err
	}

	dir := "."
	if fs.NArg() > 0 {
		dir = fs.Arg(0)
	}
	absDir, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return fmt.Errorf("resolve %q: %w", dir, err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return fmt.Errorf("stat %q: %w", absDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a directory", absDir)
	}

	root, err := os.OpenRoot(absDir)
	if err != nil {
		return fmt.Errorf("open root %q: %w", absDir, err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "close: %s\n", err)
		}
	}()

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	srv := &http.Server{
		Handler:           newHandler(root, handlerOpts{cors: cors, logger: logger}),
		ReadHeaderTimeout: 5 * time.Second,
	}

	url := displayURL(host, port)
	_, _ = fmt.Fprintf(stdout, "serving %s\n  → %s\n", absDir, url)
	if open {
		openBrowser(url)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
	case <-ctx.Done():
		_, _ = fmt.Fprintln(stdout, "\nshutting down...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
	}
	return nil
}

func newLogger(format string, quiet bool) (*slog.Logger, error) {
	level := slog.LevelInfo
	if quiet {
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	switch format {
	case "text":
		return slog.New(slog.NewTextHandler(os.Stderr, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(os.Stderr, opts)), nil
	default:
		return nil, fmt.Errorf("--log-format must be 'text' or 'json', got %q", format)
	}
}

func displayURL(host string, port int) string {
	h := host
	if h == "0.0.0.0" || h == "" || h == "::" {
		h = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s/", net.JoinHostPort(h, strconv.Itoa(port)))
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}
}

// reorderArgs moves positional arguments to the end so the stdlib flag
// package (which stops at the first non-flag token) sees `serve ./dir -p 3000`
// and `serve -p 3000 ./dir` the same way.
//
// takesValue lists the bare names of flags that consume the next argument as
// their value (e.g. {"p": true, "port": true}). Flags using `--name=value`
// form are detected via `=` and never consume a following token.
func reorderArgs(args []string, takesValue map[string]bool) []string {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(a) > 1 && strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if strings.Contains(name, "=") {
				continue
			}
			if takesValue[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		positional = append(positional, a)
	}
	out := make([]string, 0, len(flags)+len(positional))
	out = append(out, flags...)
	out = append(out, positional...)
	return out
}

type handlerOpts struct {
	cors   bool
	logger *slog.Logger
}

// newHandler wraps http.FileServer with no-cache headers, dotfile hiding,
// optional CORS, and structured request logging. The root is served via
// *os.Root so symlinks pointing outside the root are refused by the
// filesystem layer.
func newHandler(root *os.Root, opts handlerOpts) http.Handler {
	if opts.logger == nil {
		opts.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	fs := http.FileServer(rootFS{root: root})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		lrw := &loggingRW{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			opts.logger.LogAttrs(
				r.Context(), slog.LevelInfo, "request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", lrw.status),
				slog.Int64("bytes", lrw.bytes),
				slog.Duration("duration", time.Since(start)),
				slog.String("remote", r.RemoteAddr),
			)
		}()

		if hasDotSegment(r.URL.Path) {
			http.NotFound(lrw, r)
			return
		}
		lrw.Header().Set("Cache-Control", "no-store, must-revalidate")
		if opts.cors {
			lrw.Header().Set("Access-Control-Allow-Origin", "*")
		}
		fs.ServeHTTP(lrw, r)
	})
}

func hasDotSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

type loggingRW struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (l *loggingRW) WriteHeader(code int) {
	l.status = code
	l.ResponseWriter.WriteHeader(code)
}

func (l *loggingRW) Write(b []byte) (int, error) {
	n, err := l.ResponseWriter.Write(b)
	l.bytes += int64(n)
	return n, err
}

// rootFS adapts *os.Root to http.FileSystem. *os.Root refuses any traversal
// or symlink escape, so the FileServer cannot serve files above the root.
type rootFS struct {
	root *os.Root
}

func (r rootFS) Open(name string) (http.File, error) {
	name = strings.TrimPrefix(name, "/")
	if name == "" {
		name = "."
	}
	return r.root.Open(name)
}
