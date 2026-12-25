package localmodels

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/shirou/gopsutil/v3/disk"
)

const (
	hfMetadataTimeout = 30 * time.Second
	hfMaxTreePages    = 50
	hfMaxTreeEntries  = 100000
	hfDiskReserve     = 5_000_000_000
)

// HFDownloadResult identifies files in the repository-specific model store.
type HFDownloadResult struct {
	Commit string
	Files  []string
}

type hfClient struct {
	base       *url.URL
	http       *http.Client
	freeBytes  func(string) (uint64, error)
	token      string
	cachePaths []string
}

func productionHFClient() *hfClient {
	base, _ := url.Parse("https://huggingface.co")
	token := os.Getenv("HF_TOKEN")
	if token == "" {
		token = os.Getenv("HUGGING_FACE_HUB_TOKEN")
	}
	c := &hfClient{base: base, token: token, freeBytes: hfAvailableDisk}
	c.http = c.newHTTPClient()
	return c
}

func hfAvailableDisk(dir string) (uint64, error) {
	usage, err := disk.Usage(dir)
	if err != nil {
		return 0, err
	}
	if usage == nil {
		return 0, fmt.Errorf("disk usage unavailable")
	}
	return usage.Free, nil
}

// Only the Hub and its documented download hosts may receive file requests.
// Tests can use a single explicit local server as their base URL.
func (c *hfClient) allowedURL(address *url.URL) bool {
	if address == nil || address.User != nil || address.Fragment != "" {
		return false
	}
	if c.base.Hostname() == "127.0.0.1" && address.Scheme == c.base.Scheme && address.Host == c.base.Host {
		return true
	}
	if address.Scheme != "https" || address.Port() != "" {
		return false
	}
	switch address.Hostname() {
	case "huggingface.co", "cas-bridge.xethub.hf.co", "cas-server.xethub.hf.co",
		"cas-server.xethub-eu.hf.co", "transfer.xethub.hf.co", "transfer.xethub-eu.hf.co",
		"us.aws.cdn.hf.co", "us.gcp.cdn.hf.co", "cdn-lfs-us-1.hf.co", "cdn-lfs-eu-1.hf.co":
		return true
	default:
		return false
	}
}

func (c *hfClient) newHTTPClient() *http.Client {
	return &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 || !c.allowedURL(req.URL) {
			return fmt.Errorf("Hugging Face redirect refused")
		}
		if req.URL.Hostname() != c.base.Hostname() {
			req.Header.Del("Authorization")
		}
		return nil
	}}
}

func (c *hfClient) request(ctx context.Context, address string, rangeStart int64) (*http.Response, error) {
	parsed, err := url.Parse(address)
	if err != nil || !c.allowedURL(parsed) {
		return nil, fmt.Errorf("Hugging Face URL refused")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if c.token != "" && parsed.Hostname() == c.base.Hostname() {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if rangeStart > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", rangeStart))
	}
	return c.http.Do(req)
}

func (c *hfClient) metadata(ctx context.Context, address string, dest any) (http.Header, error) {
	callCtx, cancel := context.WithTimeout(ctx, hfMetadataTimeout)
	defer cancel()
	resp, err := c.request(callCtx, address, 0)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Hugging Face metadata returned HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(dest); err != nil {
		return nil, fmt.Errorf("decode Hugging Face metadata: %w", err)
	}
	return resp.Header, nil
}

func (c *hfClient) plan(ctx context.Context, ref HFModelRef, quant string) (string, []HFFile, error) {
	parsed, err := ParseHFModelRef(ref.Repo)
	if err != nil || parsed.Repo != ref.Repo || !safeHFRevision(ref.Revision) {
		return "", nil, fmt.Errorf("invalid model repository or revision")
	}
	var model struct {
		SHA string `json:"sha"`
	}
	api := c.base.String() + "/api/models/" + ref.Repo
	if _, err := c.metadata(ctx, api+"/revision/"+ref.Revision, &model); err != nil {
		return "", nil, err
	}
	commit, err := hex.DecodeString(model.SHA)
	if err != nil || len(commit) != 20 {
		return "", nil, fmt.Errorf("Hugging Face did not return a pinned commit")
	}
	address := api + "/tree/" + model.SHA + "?recursive=true&expand=true"
	var entries []HFFile
	for page := 0; page < hfMaxTreePages; page++ {
		var tree []struct {
			Type string `json:"type"`
			Path string `json:"path"`
			Size int64  `json:"size"`
			SHA  string `json:"sha"`
			LFS  *struct {
				OID  string `json:"oid"`
				Size int64  `json:"size"`
			} `json:"lfs"`
		}
		head, err := c.metadata(ctx, address, &tree)
		if err != nil {
			return "", nil, err
		}
		for _, item := range tree {
			if item.Type != "file" {
				continue
			}
			file := HFFile{Path: item.Path, Size: item.Size, GitSHA1: item.SHA}
			if item.LFS != nil {
				file.SHA256 = item.LFS.OID
				if file.Size <= 0 {
					file.Size = item.LFS.Size
				}
			}
			entries = append(entries, file)
			if len(entries) > hfMaxTreeEntries {
				return "", nil, fmt.Errorf("Hugging Face tree is too large")
			}
		}
		next, err := hfNextPage(head.Get("Link"), c.base, "/api/models/"+ref.Repo+"/tree/"+model.SHA)
		if err != nil {
			return "", nil, err
		}
		if next == "" {
			files, err := SelectGGUFFiles(entries, quant)
			return model.SHA, files, err
		}
		address = next
	}
	return "", nil, fmt.Errorf("Hugging Face tree exceeded %d pages", hfMaxTreePages)
}

func hfNextPage(header string, base *url.URL, treePath string) (string, error) {
	if header == "" {
		return "", nil
	}
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(part, ";")
		if len(fields) < 2 || strings.TrimSpace(fields[1]) != `rel="next"` {
			continue
		}
		link := strings.TrimSpace(fields[0])
		if !strings.HasPrefix(link, "<") || !strings.HasSuffix(link, ">") {
			return "", fmt.Errorf("invalid Hugging Face pagination link")
		}
		u, err := url.Parse(link[1 : len(link)-1])
		if err != nil || u.Scheme != base.Scheme || u.Host != base.Host ||
			u.Path != treePath || u.Query().Get("recursive") != "true" || u.Query().Get("expand") != "true" {
			return "", fmt.Errorf("Hugging Face pagination left the model API")
		}
		return u.String(), nil
	}
	return "", nil
}

// DownloadGGUF resolves a commit, selects a quantization, and publishes only
// fully verified GGUF files. It is called solely by an explicit CLI action.
func DownloadGGUF(ctx context.Context, root string, ref HFModelRef, quant string, cachePaths ...string) (HFDownloadResult, error) {
	if err := requireExplicitNetworkRequest(ctx); err != nil {
		return HFDownloadResult{}, err
	}
	client := productionHFClient()
	client.cachePaths = cachePaths
	return client.download(ctx, root, ref, quant)
}

func (c *hfClient) download(ctx context.Context, root string, ref HFModelRef, quant string) (HFDownloadResult, error) {
	commit, files, err := c.plan(ctx, ref, quant)
	if err != nil {
		return HFDownloadResult{}, err
	}
	root = filepath.Join(root, hfRepoDirName(ref.Repo))
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return HFDownloadResult{}, err
	}
	if err := platform.ValidateSettingsParent(filepath.Dir(root)); err != nil {
		return HFDownloadResult{}, fmt.Errorf("model store parent is not trusted: %w", err)
	}
	if err := platform.EnsurePrivateDir(root); err != nil {
		return HFDownloadResult{}, err
	}
	outstanding, err := hfOutstandingBytes(root, files)
	if err != nil {
		return HFDownloadResult{}, err
	}
	if outstanding > 0 {
		if err := c.checkSpace(root, outstanding); err != nil {
			return HFDownloadResult{}, err
		}
	}
	result := HFDownloadResult{Commit: commit}
	for _, file := range files {
		filename, err := c.downloadFile(ctx, root, ref.Repo, commit, file)
		if err != nil {
			return HFDownloadResult{}, err
		}
		result.Files = append(result.Files, filename)
	}
	return result, nil
}

func hfRepoDirName(repo string) string {
	parts := strings.Split(repo, "/")
	return strings.ReplaceAll(parts[0], "_", "%5F") + "__" + strings.ReplaceAll(parts[1], "_", "%5F")
}

func hfPartialPath(final string, file HFFile) string {
	digestID := file.SHA256
	if digestID == "" {
		digestID = file.GitSHA1
	}
	return final + "." + digestID + ".part"
}

func hfOutstandingBytes(root string, files []HFFile) (uint64, error) {
	var outstanding uint64
	for _, file := range files {
		final := filepath.Join(root, filepath.FromSlash(file.Path))
		remaining := file.Size
		if info, err := os.Lstat(final); err == nil {
			if !info.Mode().IsRegular() {
				return 0, fmt.Errorf("model destination is not a regular file")
			}
			if info.Size() == file.Size && verifyHFFile(final, file) == nil {
				remaining = 0
			}
		} else if !os.IsNotExist(err) {
			return 0, err
		}
		if remaining > 0 {
			if info, err := os.Lstat(hfPartialPath(final, file)); err == nil {
				if !info.Mode().IsRegular() || info.Size() > file.Size {
					return 0, fmt.Errorf("model partial file is invalid")
				}
				remaining -= info.Size()
			} else if !os.IsNotExist(err) {
				return 0, err
			}
		}
		if outstanding > ^uint64(0)-uint64(remaining) {
			return 0, fmt.Errorf("model size overflow")
		}
		outstanding += uint64(remaining)
	}
	return outstanding, nil
}

func (c *hfClient) checkSpace(dir string, needed uint64) error {
	free, err := c.freeBytes(dir)
	if err != nil {
		return fmt.Errorf("check model download disk space: %w", err)
	}
	if free < needed || free-needed < hfDiskReserve {
		return fmt.Errorf("insufficient disk space for verified model download")
	}
	return nil
}

func hfResolveURL(base *url.URL, repo, commit, name string) string {
	parts := append(strings.Split(repo, "/"), "resolve", commit)
	parts = append(parts, strings.Split(name, "/")...)
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return base.String() + "/" + strings.Join(parts, "/") + "?download=true"
}

func (c *hfClient) downloadFile(ctx context.Context, root, repo, commit string, file HFFile) (string, error) {
	final := filepath.Join(root, filepath.FromSlash(file.Path))
	if err := platform.EnsurePrivateDir(filepath.Dir(final)); err != nil {
		return "", err
	}
	if info, err := os.Lstat(final); err == nil {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("model destination is not a regular file")
		}
		if info.Size() == file.Size && verifyHFFile(final, file) == nil {
			if err := platform.SecurePrivateFile(final); err != nil {
				return "", err
			}
			return final, nil
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if file.SHA256 != "" {
		hit, err := c.copyFromCache(ctx, root, final, repo, commit, file)
		if err != nil {
			return "", err
		}
		if hit {
			_ = os.Remove(hfPartialPath(final, file))
			return final, nil
		}
	}
	partial := hfPartialPath(final, file)
	if info, err := os.Lstat(partial); err == nil && !info.Mode().IsRegular() {
		return "", fmt.Errorf("model partial file is not regular")
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	output, err := os.OpenFile(partial, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return "", err
	}
	defer output.Close()
	if err := platform.SecurePrivateFile(partial); err != nil {
		return "", err
	}
	info, err := output.Stat()
	if err != nil {
		return "", err
	}
	start := info.Size()
	if start > file.Size {
		return "", fmt.Errorf("partial model file exceeds expected size")
	}
	if start < file.Size {
		if err := c.checkSpace(root, uint64(file.Size-start)); err != nil {
			return "", err
		}
		response, err := c.request(ctx, hfResolveURL(c.base, repo, commit, file.Path), start)
		if err != nil {
			return "", err
		}
		defer response.Body.Close()
		if start > 0 && response.StatusCode == http.StatusOK {
			if err := output.Truncate(0); err != nil {
				return "", err
			}
			start = 0
			if err := c.checkSpace(root, uint64(file.Size)); err != nil {
				return "", err
			}
		} else if start > 0 && response.StatusCode == http.StatusPartialContent {
			if err := checkHFContentRange(response.Header.Get("Content-Range"), start, file.Size); err != nil {
				return "", err
			}
		} else if start == 0 && response.StatusCode != http.StatusOK {
			return "", fmt.Errorf("model download returned HTTP %d", response.StatusCode)
		} else if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
			return "", fmt.Errorf("model download returned HTTP %d", response.StatusCode)
		}
		if response.ContentLength >= 0 && response.ContentLength != file.Size-start {
			return "", fmt.Errorf("model download has unexpected content length")
		}
		if _, err := output.Seek(start, io.SeekStart); err != nil {
			return "", err
		}
		if err := c.copyModel(ctx, root, output, response.Body, file.Size-start); err != nil {
			return "", err
		}
	}
	if err := output.Sync(); err != nil {
		return "", err
	}
	if err := output.Close(); err != nil {
		return "", err
	}
	if err := verifyHFFile(partial, file); err != nil {
		os.Remove(partial)
		return "", err
	}
	if err := os.Rename(partial, final); err != nil {
		if !os.IsExist(err) {
			return "", err
		}
		// Windows can refuse a rename over an existing file. Leave the old
		// model in place until the new bytes have passed verification.
		if err := os.Remove(final); err != nil {
			return "", err
		}
		if err := os.Rename(partial, final); err != nil {
			return "", err
		}
	}
	return final, nil
}

func checkHFContentRange(value string, start, total int64) error {
	if !strings.HasPrefix(value, "bytes ") {
		return fmt.Errorf("model resume omitted Content-Range")
	}
	parts := strings.Split(strings.TrimPrefix(value, "bytes "), "/")
	if len(parts) != 2 {
		return fmt.Errorf("invalid model Content-Range")
	}
	gotTotal, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || gotTotal != total {
		return fmt.Errorf("model resume has a different total size")
	}
	bounds := strings.Split(parts[0], "-")
	if len(bounds) != 2 {
		return fmt.Errorf("invalid model Content-Range bounds")
	}
	begin, err1 := strconv.ParseInt(bounds[0], 10, 64)
	end, err2 := strconv.ParseInt(bounds[1], 10, 64)
	if err1 != nil || err2 != nil || begin != start || end < begin || end >= total || end != total-1 {
		return fmt.Errorf("model resume has mismatched byte range")
	}
	return nil
}

func (c *hfClient) copyModel(ctx context.Context, root string, output *os.File, input io.Reader, remaining int64) error {
	buffer := make([]byte, 1<<20)
	var written int64
	for written < remaining {
		if err := ctx.Err(); err != nil {
			return err
		}
		want := len(buffer)
		if int64(want) > remaining-written {
			want = int(remaining - written)
		}
		n, err := input.Read(buffer[:want])
		if n > 0 {
			if _, writeErr := output.Write(buffer[:n]); writeErr != nil {
				return writeErr
			}
			written += int64(n)
			if written%(1<<30) < int64(n) {
				if err := c.checkSpace(root, uint64(remaining-written)); err != nil {
					return err
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				if written == remaining {
					break
				}
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
	var extra [1]byte
	if n, err := input.Read(extra[:]); n != 0 || err != io.EOF {
		return fmt.Errorf("model download exceeded expected size")
	}
	return nil
}

func verifyHFFile(filename string, expected HFFile) error {
	input, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer input.Close()
	var hash io.Writer
	var sum func() string
	if expected.SHA256 != "" {
		h := sha256.New()
		hash = h
		sum = func() string { return hex.EncodeToString(h.Sum(nil)) }
	} else {
		h := sha1.New()
		if _, err := fmt.Fprintf(h, "blob %d\x00", expected.Size); err != nil {
			return err
		}
		hash = h
		sum = func() string { return hex.EncodeToString(h.Sum(nil)) }
	}
	if _, err := io.Copy(hash, input); err != nil {
		return err
	}
	digest := expected.SHA256
	if digest == "" {
		digest = expected.GitSHA1
	}
	if !strings.EqualFold(sum(), digest) {
		return fmt.Errorf("GGUF checksum mismatch")
	}
	return nil
}
