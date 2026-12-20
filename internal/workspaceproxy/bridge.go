package workspaceproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ServeBridgeWithCanary proves that the helper reaches the held node guard
// before it accepts workspace traffic. The guard itself stays held until the
// node observes the canary and explicitly releases it.
func ServeBridgeWithCanary(ctx context.Context, socketPath string, listener net.Listener, canaryURL string) error {
	u, err := url.Parse(canaryURL)
	if err != nil || u.Scheme != "http" || !strings.HasSuffix(u.Hostname(), ".egress-canary.invalid") ||
		u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" || u.Path != "/" {
		return errors.New("workspace proxy: invalid guard canary")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ServeBridge(ctx, socketPath, listener) }()
	proxyURL, _ := url.Parse("http://" + listener.Addr().String())
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}
	resp, err := client.Get(canaryURL)
	if err != nil {
		cancel()
		<-done
		return fmt.Errorf("workspace proxy canary: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		cancel()
		<-done
		return fmt.Errorf("workspace proxy canary: status %d", resp.StatusCode)
	}
	return <-done
}

// ServeBridge carries proxy bytes from container loopback to a node-owned
// Unix socket. It does not inspect or authorize destinations. The node's
// egress guard makes every destination decision and owns every outbound dial.
func ServeBridge(ctx context.Context, socketPath string, listener net.Listener) error {
	if listener == nil || socketPath == "" || !filepath.IsAbs(socketPath) {
		return errors.New("workspace proxy: a listener and absolute socket path are required")
	}
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() {
		return errors.New("workspace proxy: listener must be on loopback")
	}
	ctx, stop := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer stop()
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()
	for {
		client, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer client.Close()
			// A missing or replaced socket fails this connection closed. The
			// owner-only mount and node-held listener protect the socket path.
			fi, err := os.Lstat(socketPath)
			if err != nil || fi.Mode()&os.ModeSocket == 0 {
				return
			}
			dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			upstream, err := (&net.Dialer{}).DialContext(dialCtx, "unix", socketPath)
			cancel()
			if err != nil {
				return
			}
			defer upstream.Close()
			closed := make(chan struct{})
			defer close(closed)
			go func() {
				select {
				case <-ctx.Done():
					_ = client.Close()
					_ = upstream.Close()
				case <-closed:
				}
			}()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(upstream, client); done <- struct{}{} }()
			go func() { _, _ = io.Copy(client, upstream); done <- struct{}{} }()
			<-done
			_ = client.Close()
			_ = upstream.Close()
			<-done
		}()
	}
}
