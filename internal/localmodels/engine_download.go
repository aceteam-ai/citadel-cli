package localmodels

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

func releaseAssetHost(address *url.URL) bool {
	if address == nil || address.Scheme != "https" || address.User != nil || address.Port() != "" || address.Fragment != "" {
		return false
	}
	switch address.Hostname() {
	case "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com":
		return true
	default:
		return false
	}
}

func pinnedEngineHTTPClient(allowed func(*url.URL) bool) *http.Client {
	return &http.Client{
		Timeout: 30 * time.Minute,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) > 5 || !allowed(request.URL) {
				return fmt.Errorf("engine archive redirect refused")
			}
			return nil
		},
	}
}

// DownloadWindowsEngineArchive fetches one compiled release asset only when
// called by an explicit install operation. It bounds the stream and verifies
// the complete pinned digest before the caller can extract it.
func DownloadWindowsEngineArchive(ctx context.Context, variant string, index int, output io.Writer) error {
	if err := requireExplicitNetworkRequest(ctx); err != nil {
		return err
	}
	assets, ok := WindowsEngineAssets()[variant]
	if !ok || index < 0 || index >= len(assets) {
		return fmt.Errorf("unknown Windows engine asset")
	}
	asset := assets[index]
	return downloadEngineArchive(ctx, pinnedEngineHTTPClient(releaseAssetHost), asset, asset.URL(), releaseAssetHost, output)
}

func downloadEngineArchive(ctx context.Context, client *http.Client, asset EngineAsset,
	address string, allowed func(*url.URL) bool, output io.Writer) error {
	parsed, err := url.Parse(address)
	if err != nil || !allowed(parsed) {
		return fmt.Errorf("engine archive URL refused")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return fmt.Errorf("create engine archive request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("download engine archive: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("engine archive returned HTTP %d", response.StatusCode)
	}
	if response.ContentLength >= 0 && response.ContentLength != asset.Size {
		return fmt.Errorf("engine archive has unexpected content length")
	}
	if err := asset.Verify(io.TeeReader(response.Body, output)); err != nil {
		return fmt.Errorf("verify engine archive: %w", err)
	}
	return nil
}
