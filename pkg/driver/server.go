// SPDX-License-Identifier: Apache-2.0
//
// gRPC server wiring for the CSI services.
package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// Serve starts a gRPC server exposing the Identity, Controller, and Node
// services (plus the standard gRPC health service) on the given CSI endpoint,
// and blocks until ctx is cancelled or a termination signal is received, then
// stops gracefully.
//
// A single binary serves all three services; the deployment decides which are
// used (controller plugin runs external-provisioner/attacher against the
// Controller service, the DaemonSet node plugin against the Node service).
func Serve(ctx context.Context, endpoint string, d *Driver, log *slog.Logger) error {
	network, addr, err := endpointAddress(endpoint)
	if err != nil {
		return err
	}

	// Remove a stale socket left behind by a previous run.
	if network == "unix" {
		if err := os.Remove(addr); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale socket %s: %w", addr, err)
		}
	}

	lis, err := net.Listen(network, addr)
	if err != nil {
		return fmt.Errorf("listen on %s://%s: %w", network, addr, err)
	}
	if network == "unix" {
		// kubelet and sidecars expect permissive permissions on the socket.
		if err := os.Chmod(addr, 0o666); err != nil {
			log.Warn("could not chmod socket", "addr", addr, "error", err)
		}
	}

	srv := grpc.NewServer()
	csi.RegisterIdentityServer(srv, d)
	csi.RegisterControllerServer(srv, d)
	csi.RegisterNodeServer(srv, d)

	healthSrv := health.NewServer()
	healthSrv.SetServingStatus(DriverName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(srv, healthSrv)

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(lis) }()
	log.Info("CSI server listening", "endpoint", endpoint, "driver", DriverName)

	select {
	case <-ctx.Done():
		log.Info("shutting down CSI server")
		healthSrv.Shutdown()
		srv.GracefulStop()
	case err := <-serveErr:
		return fmt.Errorf("gRPC server exited: %w", err)
	}

	if network == "unix" {
		_ = os.Remove(addr)
	}
	log.Info("CSI server stopped")
	return nil
}

// endpointAddress parses a CSI endpoint into a net network/address pair.
// CSI endpoints are typically unix:///path/to/socket; a bare path is treated
// as a unix socket path, and host:port as tcp.
func endpointAddress(endpoint string) (network, addr string, err error) {
	switch {
	case strings.HasPrefix(endpoint, "unix://"):
		u, perr := url.Parse(endpoint)
		if perr != nil {
			return "", "", fmt.Errorf("parse endpoint %q: %w", endpoint, perr)
		}
		path := u.Path
		if path == "" {
			path = u.Host
		}
		if path == "" {
			return "", "", fmt.Errorf("endpoint %q has no socket path", endpoint)
		}
		return "unix", path, nil
	case strings.HasPrefix(endpoint, "unix:"):
		return "unix", strings.TrimPrefix(endpoint, "unix:"), nil
	case strings.HasPrefix(endpoint, "tcp://"):
		return "tcp", strings.TrimPrefix(endpoint, "tcp://"), nil
	default:
		if strings.Contains(endpoint, ":") && !strings.HasPrefix(endpoint, "/") {
			return "tcp", endpoint, nil
		}
		return "unix", endpoint, nil
	}
}
