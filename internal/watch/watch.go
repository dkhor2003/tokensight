// Package watch runs tokensight as a long-lived process: it re-scans the log
// directories on an interval and serves /metrics from the same database.
package watch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/dkhor2003/tokensight/internal/config"
	"github.com/dkhor2003/tokensight/internal/metrics"
	"github.com/dkhor2003/tokensight/internal/scan"
	"github.com/dkhor2003/tokensight/internal/store"
)

// DefaultListen is loopback only: /metrics has no auth and names your projects
// and spend. Docker Desktop still reaches it as host.docker.internal:9477, the
// target in docker/prometheus.yml. Plain Docker Engine on Linux does not, and
// needs --listen on the bridge address (see docker/prometheus.yml).
const DefaultListen = "127.0.0.1:9477"

// Options configures a watch run.
type Options struct {
	// Listen is the address for the metrics server.
	Listen string

	// Interval is how often the log directories are re-scanned. Default 15s,
	// matching a typical Prometheus scrape interval: polling faster than the
	// data is read just burns CPU for numbers nobody sees.
	Interval time.Duration

	// Metrics configures the collector (activity window, timeouts).
	Metrics metrics.Options

	// Full re-parses every file on every pass instead of only changed ones.
	// Diagnostic; the cost grows with total history rather than with new data.
	Full bool

	// Out receives one line per pass. Nil discards them.
	Out io.Writer

	// Ready, when set, is called with the address the metrics server actually
	// bound to, once it is listening. With Listen set to a :0 port that is the
	// only way to learn the real one.
	Ready func(addr string)
}

func (o Options) withDefaults() Options {
	if o.Listen == "" {
		o.Listen = DefaultListen
	}
	if o.Interval <= 0 {
		o.Interval = 15 * time.Second
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	return o
}

// Run serves metrics and re-scans until ctx is canceled.
//
// The scan loop and the HTTP handler share one *store.Store, and therefore one
// SQLite connection: a scrape landing mid-pass waits for the in-flight file
// transaction rather than racing it. That is why scan commits per file instead
// of per run — the longest a scrape can block is one file, not one pass.
//
// Returns nil on a clean shutdown via ctx; a failure to bind the listener is
// an error, since a watch that cannot serve metrics is not doing its job even
// if it keeps scanning.
func Run(ctx context.Context, cfg *config.Config, st *store.Store, opts Options) error {
	opts = opts.withDefaults()

	handler, err := metrics.Handler(st, opts.Metrics)
	if err != nil {
		return fmt.Errorf("build metrics handler: %w", err)
	}

	// Bind before anything else. ListenAndServe in a goroutine would report a
	// port conflict only after the first scan pass had already run, so a watch
	// that can never serve metrics would look like it started fine.
	ln, err := net.Listen("tcp", opts.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", opts.Listen, err)
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", handler)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "tokensight\n\nmetrics: /metrics\n")
	})

	srv := &http.Server{
		Addr:              opts.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		// loop may already have taken the one value; closing keeps the final
		// receive in Run from blocking forever after a server failure.
		defer close(errCh)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("serve %s: %w", ln.Addr(), err)
			return
		}
		errCh <- nil
	}()

	fmt.Fprintf(opts.Out, "serving metrics on http://%s/metrics, scanning every %s\n",
		ln.Addr(), opts.Interval)
	if opts.Ready != nil {
		opts.Ready(ln.Addr().String())
	}

	runErr := loop(ctx, cfg, st, opts, errCh)

	// Shut the server down on its own context: ctx is already canceled by the
	// time we get here, and passing it would skip the graceful drain entirely.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		fmt.Fprintf(opts.Out, "warning: metrics server shutdown: %v\n", err)
	}
	// Nil when loop already took the error: the channel is closed by then.
	if err := <-errCh; runErr == nil {
		runErr = err
	}

	return runErr
}

// loop scans immediately, then on every tick, until ctx ends or the server
// fails.
func loop(ctx context.Context, cfg *config.Config, st *store.Store, opts Options, errCh <-chan error) error {
	ticker := time.NewTicker(opts.Interval)
	defer ticker.Stop()

	for {
		// Scan before waiting for the first tick: a freshly started watch whose
		// metrics read empty for 15 seconds looks exactly like a broken
		// exporter to whoever is watching the dashboard.
		if err := pass(ctx, cfg, st, opts); err != nil {
			if ctx.Err() != nil {
				return nil // a canceled scan during shutdown is not a failure
			}
			return err
		}

		select {
		case <-ctx.Done():
			return nil
		case err := <-errCh:
			if err != nil {
				return err
			}
			return nil
		case <-ticker.C:
		}
	}
}

// pass runs one scan and reports anything that changed.
//
// A per-file error does not stop the loop: a log file deleted mid-read or a
// permissions problem on one project must not take the exporter down, and the
// health metrics already carry that signal — a pass with errors does not
// refresh last_successful_parse, so the staleness shows up on the dashboard
// rather than only in a log nobody is tailing.
func pass(ctx context.Context, cfg *config.Config, st *store.Store, opts Options) error {
	rep, err := scan.Run(ctx, cfg, st, scan.Options{Full: opts.Full})
	if err != nil {
		return err
	}

	for _, t := range rep.Tools {
		if t.DirMissing {
			continue
		}
		if t.Inserted.TurnsInserted > 0 || t.Inserted.UsageInserted > 0 || t.Inserted.ToolCallsInserted > 0 {
			fmt.Fprintf(opts.Out, "%s: %d file(s) changed, +%d turns +%d requests +%d tool calls\n",
				t.Tool, t.FilesScanned,
				t.Inserted.TurnsInserted, t.Inserted.UsageInserted, t.Inserted.ToolCallsInserted)
		}
		for _, e := range t.Errs {
			fmt.Fprintf(opts.Out, "%s: %v\n", t.Tool, e)
		}
	}
	return nil
}
