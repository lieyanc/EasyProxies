package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"easy-proxies/internal/boxmgr"
	"easy-proxies/internal/config"
	"easy-proxies/internal/monitor"
	"easy-proxies/internal/outbound/pool"
	"easy-proxies/internal/subscription"
	"easy-proxies/internal/updater"
)

// EnvironmentError marks a startup failure caused by the host environment
// (such as a port already in use or bind permission denied) rather than a
// broken binary. OTA startup rollback must skip EnvironmentError so a healthy
// update is not downgraded over an operator-resolvable host conflict.
type EnvironmentError struct {
	Err error
}

func (e EnvironmentError) Error() string { return e.Err.Error() }
func (e EnvironmentError) Unwrap() error { return e.Err }

// IsEnvironmentError reports whether err is a host-environment startup error.
func IsEnvironmentError(err error) bool {
	var envErr EnvironmentError
	return errors.As(err, &envErr)
}

func isBindEnvironmentError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EADDRINUSE) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EADDRNOTAVAIL) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "address already in use") ||
		strings.Contains(lower, "only one usage of each socket address") ||
		strings.Contains(lower, "cannot assign requested address") ||
		(strings.Contains(lower, "bind:") && strings.Contains(lower, "permission denied"))
}

// Run builds the runtime components from config and blocks until shutdown.
func Run(ctx context.Context, cfg *config.Config) error {
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	if cfg.ManagementEnabled() && !monitor.BundleAvailable() {
		return errors.New("embedded monitor WebUI bundle is missing; build frontend assets before building binary")
	}

	// Build monitor config
	proxyUsername := cfg.Listener.Username
	proxyPassword := cfg.Listener.Password
	if cfg.Mode == "multi-port" || cfg.Mode == "hybrid" {
		proxyUsername = cfg.MultiPort.Username
		proxyPassword = cfg.MultiPort.Password
	}

	monitorCfg := monitor.Config{
		Enabled:                cfg.ManagementEnabled(),
		Listen:                 cfg.Management.Listen,
		ProbeTarget:            cfg.Management.ProbeTarget,
		HealthCheckInterval:    cfg.Management.HealthCheckInterval,
		HealthCheckConcurrency: cfg.Management.HealthCheckConcurrency,
		Password:               cfg.Management.Password,
		ProxyUsername:          proxyUsername,
		ProxyPassword:          proxyPassword,
		ExternalIP:             cfg.ExternalIP,
		ExitIPProbeMode:        cfg.GeoIP.ExitIPProbeMode,
		ExitIPProbeInterval:    cfg.GeoIP.ExitIPProbeInterval,
	}

	// Create and start BoxManager
	boxMgr := boxmgr.New(cfg, monitorCfg)
	if err := boxMgr.Start(runCtx); err != nil {
		if isBindEnvironmentError(err) {
			return EnvironmentError{Err: fmt.Errorf("start box manager: %w", err)}
		}
		return fmt.Errorf("start box manager: %w", err)
	}
	defer boxMgr.Close()

	// Wire up config to monitor server for settings API
	server := boxMgr.MonitorServer()
	if server != nil {
		server.SetConfig(cfg)
		if listenAddr := server.ListenAddr(); listenAddr != nil {
			healthCtx, healthCancel := context.WithTimeout(runCtx, 3*time.Second)
			healthErr := waitForHTTPReady(healthCtx, listenAddr)
			healthCancel()
			if healthErr != nil {
				_ = boxMgr.Close()
				return fmt.Errorf("monitor startup readiness probe failed: %w", healthErr)
			}
		}
	}

	// Always create SubscriptionManager so WebUI can hot-reload subscription config
	subMgr := subscription.New(cfg, boxMgr)
	defer subMgr.Stop()

	// Start refresh loop only if subscriptions are already configured
	if cfg.SubscriptionRefresh.Enabled && len(cfg.Subscriptions) > 0 {
		subMgr.Start()
	}

	// Wire up subscription manager to monitor server for API endpoints
	if server != nil {
		server.SetSubscriptionRefresher(subMgr)
	}

	var (
		updateShutdownOnce sync.Once
		restartMu          sync.Mutex
		restarting         bool
		restartErrCh       = make(chan error, 1)
	)
	isRestarting := func() bool {
		restartMu.Lock()
		defer restartMu.Unlock()
		return restarting
	}
	updateShutdown := func(tag string) error {
		restartMu.Lock()
		restarting = true
		restartMu.Unlock()
		cancelRun()

		var closeErr error
		updateShutdownOnce.Do(func() {
			fmt.Printf("Preparing OTA restart for %s...\n", tag)
			if subMgr != nil {
				subMgr.Stop()
			}
			closeErr = boxMgr.Close()
		})
		if closeErr != nil {
			select {
			case restartErrCh <- closeErr:
			default:
			}
		}
		return closeErr
	}
	upd := updater.New(
		func() updater.Config { return updaterConfig(cfg.Update) },
		func() string { return cfg.ConfigDir() },
		log.Default(),
		updater.RestartHooks{
			BeforeExec: updateShutdown,
			OnExecFailure: func(err error) {
				log.Printf("update: restart failed: %v", err)
				if isRestarting() {
					select {
					case restartErrCh <- err:
					default:
					}
				}
			},
		},
	)
	upd.SetDialerProvider(func(tag string, fastest bool) (updater.NetDialer, bool) {
		if fastest {
			return pool.GetFastestDialer(tag)
		}
		return pool.GetDialer(tag)
	})
	if server != nil {
		server.SetUpdater(upd)
	}
	upd.StartBackground(runCtx)

	// Confirm OTA update health only after the process runs stably for 3 seconds.
	go func() {
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
			upd.ConfirmHealthy()
		case <-runCtx.Done():
		}
	}()

	// Wait for shutdown signal or fatal monitor error
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	var serverErrCh <-chan error
	if server != nil {
		serverErrCh = server.Err()
	}

	select {
	case <-ctx.Done():
		if isRestarting() {
			return <-restartErrCh
		}
		fmt.Println("Context cancelled, initiating graceful shutdown...")
	case sig := <-sigCh:
		if isRestarting() {
			log.Printf("ignoring %s: an OTA update restart is in progress", sig)
			return <-restartErrCh
		}
		fmt.Printf("Received %s, initiating graceful shutdown...\n", sig)
	case err := <-serverErrCh:
		if isRestarting() {
			return <-restartErrCh
		}
		if err != nil {
			_ = boxMgr.Close()
			return fmt.Errorf("monitor server exited unexpectedly: %w", err)
		}
	case err := <-restartErrCh:
		return err
	}

	// Create shutdown context with timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	// Graceful shutdown sequence
	fmt.Println("Stopping subscription manager...")
	if subMgr != nil {
		subMgr.Stop()
	}

	fmt.Println("Stopping box manager...")
	if err := boxMgr.Close(); err != nil {
		fmt.Printf("Error closing box manager: %v\n", err)
	}

	// Wait for connections to drain
	fmt.Println("Waiting for connections to drain...")
	select {
	case <-time.After(2 * time.Second):
		fmt.Println("Graceful shutdown completed")
	case <-shutdownCtx.Done():
		fmt.Println("Shutdown timeout exceeded, forcing exit")
	}

	return nil
}

func waitForHTTPReady(ctx context.Context, addr net.Addr) error {
	host := addr.String()
	if tcpAddr, ok := addr.(*net.TCPAddr); ok && tcpAddr.IP.IsUnspecified() {
		loopback := "127.0.0.1"
		if tcpAddr.IP.To4() == nil {
			loopback = "::1"
		}
		host = net.JoinHostPort(loopback, fmt.Sprintf("%d", tcpAddr.Port))
	}
	probeURL := "http://" + host + "/"

	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("readiness endpoint returned HTTP %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), lastErr)
		case <-ticker.C:
		}
	}
}

func updaterConfig(cfg config.UpdateConfig) updater.Config {
	return updater.Config{
		Enabled:        cfg.Enabled,
		Channel:        cfg.Channel,
		CheckInterval:  cfg.CheckInterval,
		Source:         cfg.Source,
		ProxyURL:       cfg.ProxyURL,
		Repo:           cfg.Repo,
		UseFastestNode: cfg.UseFastestNode,
		ProxyDialerTag: pool.Tag,
	}
}
