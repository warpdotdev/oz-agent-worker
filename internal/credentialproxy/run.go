package credentialproxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

// initialLoadTimeout is shorter than the worker's 30 second readiness wait, so a proxy that cannot
// load its credentials exits with an error instead of timing out silently.
const initialLoadTimeout = 25 * time.Second

// Run serves the proxy until ctx ends. It reads its configuration from the environment and the CA
// files, and returns an error if the first credential load does not succeed.
func Run(ctx context.Context, getenv func(string) string, logOutput io.Writer) error {
	ca, err := tls.LoadX509KeyPair(CACertPath, CAKeyPath)
	if err != nil {
		return errors.New("cannot load the execution CA")
	}
	proxy, err := New(Options{
		ServerURL:    getenv(EnvServerURL),
		ProxyToken:   getenv(EnvProxyToken),
		SessionToken: getenv(EnvSession),
		CA:           ca,
		Log:          logOutput,
	})
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", Port))
	if err != nil {
		return err
	}
	if err := initialLoad(ctx, proxy); err != nil {
		_ = listener.Close()
		return err
	}
	if err := os.WriteFile(ReadyPath, nil, 0o644); err != nil {
		_ = listener.Close()
		return err
	}
	go proxy.RefreshLoop(ctx)
	server := &http.Server{Handler: proxy, ReadHeaderTimeout: 30 * time.Second, ErrorLog: discardLog}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func initialLoad(ctx context.Context, proxy *Proxy) error {
	ctx, cancel := context.WithTimeout(ctx, initialLoadTimeout)
	defer cancel()
	for {
		err := proxy.Refresh(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("initial credential load failed: %w", err)
		case <-time.After(2 * time.Second):
		}
	}
}
