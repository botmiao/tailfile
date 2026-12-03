package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client talks to the local orchestrator (127.0.0.1). GUIs use this
// instead of embedding framework-specific bindings.
type Client struct {
	Base   string
	HTTP   *http.Client
	Token  string
	Origin string
}

func NewClient(base string) *Client {
	base = strings.TrimRight(base, "/")
	return &Client{
		Base: base,
		HTTP: &http.Client{Timeout: 0},
	}
}

func (c *Client) Health(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/v1/health", nil, nil)
}

func (c *Client) Nodes(ctx context.Context) ([]NodeInfo, error) {
	return c.fetchNodes(ctx, "/v1/nodes")
}

// RefreshNodes bypasses resolver cache to fetch live tailnet node and agent status.
func (c *Client) RefreshNodes(ctx context.Context) ([]NodeInfo, error) {
	return c.fetchNodes(ctx, "/v1/nodes?refresh=1")
}

func (c *Client) fetchNodes(ctx context.Context, path string) ([]NodeInfo, error) {
	var out struct {
		Nodes []NodeInfo `json:"nodes"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Nodes, nil
}

func (c *Client) List(ctx context.Context, node, path string) (Listing, error) {
	var out Listing
	q := url.Values{}
	q.Set("node", node)
	q.Set("path", path)
	err := c.do(ctx, http.MethodGet, "/v1/fs/list?"+q.Encode(), nil, &out)
	return out, err
}

func (c *Client) Stat(ctx context.Context, node, path string) (Entry, error) {
	var out Entry
	q := url.Values{}
	q.Set("node", node)
	q.Set("path", path)
	err := c.do(ctx, http.MethodGet, "/v1/fs/stat?"+q.Encode(), nil, &out)
	return out, err
}

func (c *Client) Info(ctx context.Context, node string) (Info, error) {
	var out Info
	err := c.do(ctx, http.MethodGet, "/v1/info?node="+url.QueryEscape(node), nil, &out)
	return out, err
}

// Preview is the shared text/PDF-text preview payload.
type Preview struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Mime      string `json:"mime"`
	Path      string `json:"path"`
	Text      string `json:"text,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (c *Client) Preview(ctx context.Context, node, path string) (Preview, error) {
	var out Preview
	q := url.Values{}
	q.Set("node", node)
	q.Set("path", path)
	err := c.do(ctx, http.MethodGet, "/v1/fs/preview?"+q.Encode(), nil, &out)
	return out, err
}

// Open fetches file bytes. max <= 0 means the whole file.
func (c *Client) Open(ctx context.Context, node, path string, max int64) ([]byte, error) {
	q := url.Values{}
	q.Set("node", node)
	q.Set("path", path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/v1/fs/read?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)
	resp, err := c.http().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, readAPIError(resp)
	}
	r := io.Reader(resp.Body)
	if max > 0 {
		r = io.LimitReader(resp.Body, max)
	}
	return io.ReadAll(r)
}

// ReadFile stats and fetches a file up to maxBytes (maxBytes <= 0 reads the whole file).
func (c *Client) ReadFile(ctx context.Context, node, path string, maxBytes int64) (Entry, []byte, error) {
	st, err := c.Stat(ctx, node, path)
	if err != nil {
		return Entry{}, nil, err
	}
	if st.IsDir {
		return Entry{}, nil, statusErr(http.StatusBadRequest, "cannot read directory as file")
	}
	if maxBytes > 0 && st.Size > maxBytes {
		return Entry{}, nil, statusErr(http.StatusRequestEntityTooLarge, "file size (%d bytes) exceeds maximum editable limit (%d bytes)", st.Size, maxBytes)
	}
	readMax := int64(0)
	if maxBytes > 0 {
		readMax = maxBytes + 1
	}
	data, err := c.Open(ctx, node, path, readMax)
	if err != nil {
		return Entry{}, nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return Entry{}, nil, statusErr(http.StatusRequestEntityTooLarge, "file exceeds maximum editable limit (%d bytes)", maxBytes)
	}
	return st, data, nil
}

// WriteFile writes raw bytes to node:path via the local orchestrator.
func (c *Client) WriteFile(ctx context.Context, req WriteFileRequest) (Entry, error) {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
	}
	q := url.Values{}
	q.Set("node", req.Node)
	q.Set("path", req.Path)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, c.Base+"/v1/fs/write?"+q.Encode(), bytes.NewReader(req.Data))
	if err != nil {
		return Entry{}, err
	}
	httpReq.Header.Set("Content-Type", "application/octet-stream")
	if req.Force {
		httpReq.Header.Set("X-Force", "1")
	}
	if req.CreateOnly {
		httpReq.Header.Set("X-Create-Only", "1")
	}
	if req.ExpectedMtimeUnix != 0 {
		httpReq.Header.Set("X-Expected-Mtime-Unix", strconv.FormatInt(req.ExpectedMtimeUnix, 10))
	}
	if req.ExpectedSize >= 0 {
		httpReq.Header.Set("X-Expected-Size", strconv.FormatInt(req.ExpectedSize, 10))
	}
	c.authorize(httpReq)
	resp, err := c.http().Do(httpReq)
	if err != nil {
		return Entry{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var wc WriteConflictError
		if json.Unmarshal(raw, &wc) == nil && wc.Code != "" {
			return Entry{}, &wc
		}
		var errBody struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &errBody)
		if errBody.Error == "" {
			errBody.Error = strings.TrimSpace(string(raw))
		}
		if errBody.Error == "" {
			errBody.Error = resp.Status
		}
		return Entry{}, &StatusError{Code: http.StatusConflict, Msg: errBody.Error}
	}
	if resp.StatusCode >= 300 {
		return Entry{}, readAPIError(resp)
	}
	var out Entry
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return Entry{}, fmt.Errorf("decode /v1/fs/write: %w", err)
	}
	return out, nil
}

func (c *Client) Mkdir(ctx context.Context, node, path string) error {
	return c.do(ctx, http.MethodPost, "/v1/fs/mkdir", map[string]string{"node": node, "path": path}, nil)
}

func (c *Client) Rename(ctx context.Context, node, from, to string) error {
	return c.do(ctx, http.MethodPost, "/v1/fs/rename", map[string]string{"node": node, "from": from, "to": to}, nil)
}

func (c *Client) Delete(ctx context.Context, node, path string) error {
	return c.do(ctx, http.MethodPost, "/v1/fs/delete", map[string]string{"node": node, "path": path}, nil)
}

func (c *Client) Chmod(ctx context.Context, req ChmodRequest) (Entry, error) {
	var out Entry
	err := c.do(ctx, http.MethodPost, "/v1/fs/chmod", req, &out)
	return out, err
}

func (c *Client) StartTransfer(ctx context.Context, req TransferRequest) (Transfer, error) {
	var out Transfer
	err := c.do(ctx, http.MethodPost, "/v1/transfers", req, &out)
	return out, err
}

func (c *Client) Transfers(ctx context.Context) ([]Transfer, error) {
	var out struct {
		Transfers []Transfer `json:"transfers"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/transfers", nil, &out); err != nil {
		return nil, err
	}
	return out.Transfers, nil
}

func (c *Client) CancelTransfer(ctx context.Context, id string) (Transfer, error) {
	var out Transfer
	err := c.do(ctx, http.MethodPost, "/v1/transfers/"+url.PathEscape(id)+"/cancel", nil, &out)
	return out, err
}

func (c *Client) ResumeTransfer(ctx context.Context, id string) (Transfer, error) {
	var out Transfer
	err := c.do(ctx, http.MethodPost, "/v1/transfers/"+url.PathEscape(id)+"/resume", nil, &out)
	return out, err
}

func (c *Client) DismissTransfer(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/v1/transfers/"+url.PathEscape(id), nil, nil)
}

func (c *Client) ClearTransfers(ctx context.Context) ([]Transfer, error) {
	var out struct {
		Transfers []Transfer `json:"transfers"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/transfers/clear", nil, &out); err != nil {
		return nil, err
	}
	return out.Transfers, nil
}

// AnswerTransferConflict chooses overwrite or skip for a paused transfer.
// applyToRest stores that choice for every later conflict in the same job.
func (c *Client) AnswerTransferConflict(ctx context.Context, id, action string, applyToRest bool) (Transfer, error) {
	var out Transfer
	err := c.do(ctx, http.MethodPost, "/v1/transfers/"+url.PathEscape(id)+"/conflict", map[string]any{
		"action": action, "applyToRest": applyToRest,
	}, &out)
	return out, err
}

// AnswerJobConflict answers a job directly. Imports are jobs, not transfers.
func (c *Client) AnswerJobConflict(ctx context.Context, id, action string, applyToRest bool) (Job, error) {
	var out Job
	err := c.do(ctx, http.MethodPost, "/v1/jobs/"+url.PathEscape(id)+"/conflict", map[string]any{
		"action": action, "applyToRest": applyToRest,
	}, &out)
	return out, err
}

func (c *Client) Jobs(ctx context.Context) ([]Job, error) {
	var out struct {
		Jobs []Job `json:"jobs"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/jobs", nil, &out); err != nil {
		return nil, err
	}
	return out.Jobs, nil
}

func (c *Client) SetDropTarget(ctx context.Context, node, dir string) error {
	return c.do(ctx, http.MethodPost, "/v1/local/drop-target", map[string]string{"node": node, "destDir": dir}, nil)
}

func (c *Client) Import(ctx context.Context, req ImportRequest) (Job, error) {
	var out Job
	err := c.do(ctx, http.MethodPost, "/v1/local/import", req, &out)
	return out, err
}

func (c *Client) Cache(ctx context.Context, node, path string) (CacheResult, error) {
	var out CacheResult
	err := c.do(ctx, http.MethodPost, "/v1/local/cache", CacheRequest{Node: node, Path: path}, &out)
	return out, err
}

func (c *Client) Reveal(ctx context.Context, path string) error {
	return c.do(ctx, http.MethodPost, "/v1/local/reveal", map[string]string{"path": path}, nil)
}

func (c *Client) Settings(ctx context.Context) (Settings, error) {
	var out Settings
	err := c.do(ctx, http.MethodGet, "/v1/local/settings", nil, &out)
	return out, err
}

func (c *Client) SetAuthKey(ctx context.Context, key string) (AuthKeyStatus, error) {
	var out AuthKeyStatus
	err := c.do(ctx, http.MethodPut, "/v1/local/settings/authkey", map[string]string{"authKey": key}, &out)
	return out, err
}

func (c *Client) ClearAuthKey(ctx context.Context) (AuthKeyStatus, error) {
	var out AuthKeyStatus
	err := c.do(ctx, http.MethodDelete, "/v1/local/settings/authkey", nil, &out)
	return out, err
}

func (c *Client) SetCacheDir(ctx context.Context, dir string) (Settings, error) {
	var out Settings
	err := c.do(ctx, http.MethodPut, "/v1/local/settings/cachedir", map[string]string{"cacheDir": dir}, &out)
	return out, err
}

func (c *Client) OpenCacheDir(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/v1/local/cache/open", map[string]any{}, nil)
}

func (c *Client) authorize(req *http.Request) {
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.Origin != "" {
		req.Header.Set("Origin", c.Origin)
	}
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) do(ctx context.Context, method, p string, in, out any) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+p, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c.authorize(req)
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return readAPIError(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", p, err)
	}
	return nil
}
