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
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/redis/go-redis/v9"
	"github.com/wilfex81/rate-limiter/internal/middleware"
	"github.com/wilfex81/rate-limiter/internal/redislimiter"
	"github.com/wilfex81/rate-limiter/limiter"
)

func main() {
	if err := run(); err != nil {
		log.Printf("server error: %v", err)
		os.Exit(1)
	}
}
func run() error {
	addr := flag.String("addr", ":8080", "address to listen on")
	backend := flag.String("backend", "memory", "where counters live: memory or redis")
	redisAddr := flag.String("redis", "localhost:6379", "redis address (backend redis)")
	redisPassword := flag.String("redis-password", "", "redis password (backend redis)")
	failOpen := flag.Bool("fail-open", true, "let requests trough when redis is unreachable")
	algo := flag.String("algo", "token", "fixed, sliding window or token")
	limit := flag.Int("limit", 10, "requests per window (fixed, sliding) or burst size (token)")
	window := flag.Duration("window", time.Minute, "window length (fixed, sliding)")
	rate := flag.Float64("rate", 1, "tokens added per second (token)")
	trusted := flag.String("trusted-proxies", "", "comma separated CIDRs of proxies whose X-Real-IP header is trusted")
	flag.Parse()

	allower, closeFn, readyCheck, err := buildAllower(
		*backend,
		*algo,
		*limit,
		*window,
		*rate,
		*redisAddr,
		*redisPassword,
		*failOpen,
	)
	if err != nil {
		return err
	}
	defer closeFn()

	keyFn, err := KeyFunc(*trusted)
	if err != nil {
		return err
	}
	host, _ := os.Hostname()

	r := chi.NewRouter()
	r.Use(chimw.Recoverer)

	// Never rate limit health checks.
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	})

	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		// Fail-open mode allows the application to server requests
		// even when redis is unavailable
		if *backend == "redis" && !*failOpen {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()

			if err := readyCheck(ctx); err != nil {
				http.Error(w, "backend unavailable", http.StatusServiceUnavailable)
				return
			}
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ready\n"))
	})

	// Rate limit is now in effect
	r.Group(func(r chi.Router) {
		r.Use(middleware.RateLimit(allower, keyFn))
		r.Get("/ping", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("pong from " + host + "\n"))
		})
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
	}

	signalCtx, stop := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stop()

	serverErr := make(chan error, 1)

	go func() {
		log.Printf("listening on %s (backend=%s algo=%s)", *addr, *backend, *algo)
		serverErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("HTTP server failed: %w", err)
		}
		return nil
	case <-signalCtx.Done():
		log.Println("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(
		context.Background(),
		5*time.Second,
	)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown failed: %v; forcing close", err)

		if closeErr := srv.Close(); closeErr != nil {
			return errors.Join(err, closeErr)
		}

		return fmt.Errorf("graceful shutdown timed out: %w", err)
	}

	if err := <-serverErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("HTTP server shutdown: %w", err)
	}

	log.Println("shutdown complete")
	return nil

}

// creates the counter backend and returns a function to close it
func buildAllower(backend, algo string, limit int, window time.Duration, rate float64,
	redisAddr string, redisPassword string, failOpen bool) (middleware.Allower, func(), func(context.Context) error, error) {
	switch backend {
	case "memory":
		newLimiter, idleTTL, err := factory(algo, limit, window, rate)
		if err != nil {
			return nil, nil, nil, err
		}
		store := limiter.NewStore(newLimiter, idleTTL, time.Minute)
		return store, store.Close, func(ctx context.Context) error {
			return nil
		}, nil

	case "redis":
		if algo != "token" {
			return nil, nil, nil, errors.New("the redis backend only supports -algo token")
		}
		rdb := redis.NewClient(&redis.Options{
			Addr:     redisAddr,
			Password: redisPassword,
		})
		rl, err := redislimiter.New(rdb, limit, rate, failOpen)
		if err != nil {
			rdb.Close()
			return nil, nil, nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := rdb.Ping(ctx).Err(); err != nil {
			log.Printf("warning: cannot reach redis at %s: %v", redisAddr, err)
		}
		return rl, func() { rdb.Close() }, func(ctx context.Context) error {
			return rdb.Ping(ctx).Err()
		}, nil
	}
	return nil, nil, nil, fmt.Errorf("unknown backend %q", backend)

}

// factory validates the settings once at startup, then returns a function
// that builds a fresh limiter for each new client, plus how long a client
// must be idle before it is safe to forget
func factory(algo string, limit int, window time.Duration, rate float64) (func() limiter.Limiter, time.Duration, error) {
	switch algo {
	case "fixed":
		if _, err := limiter.NewFixedWindow(limit, window); err != nil {
			return nil, 0, err
		}
		return func() limiter.Limiter {
			l, _ := limiter.NewFixedWindow(limit, window)
			return l
		}, window, nil
	case "sliding":
		if _, err := limiter.NewSlidingWindow(limit, window); err != nil {
			return nil, 0, err
		}
		return func() limiter.Limiter {
			l, _ := limiter.NewSlidingWindow(limit, window)
			return l
		}, 2 * window, nil
	case "token":
		if _, err := limiter.NewTokenBucket(limit, rate); err != nil {
			return nil, 0, err
		}
		refill := time.Duration(float64(limit) / rate * float64(time.Second))
		return func() limiter.Limiter {
			l, _ := limiter.NewTokenBucket(limit, rate)
			return l
		}, refill, nil
	}
	return nil, 0, fmt.Errorf("unknown algorithm %q", algo)
}

func KeyFunc(cidrs string) (func(*http.Request) string, error) {
	if cidrs == "" {
		return middleware.ClientIP, nil
	}
	var nets []*net.IPNet
	for _, c := range strings.Split(cidrs, ",") {
		_, n, err := net.ParseCIDR(strings.TrimSpace(c))
		if err != nil {
			return nil, fmt.Errorf("bad -trusted-proxies entry %q: %w", c, err)
		}
		nets = append(nets, n)
	}
	return middleware.ClientIPBehindProxy(nets), nil
}
