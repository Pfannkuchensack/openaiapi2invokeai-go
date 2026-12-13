package invoke

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"
)

// Client talks to a local InvokeAI instance.
type Client struct {
	baseURL    string
	httpClient *http.Client
	log        *slog.Logger
	auth       auth
}

// Option configures a Client.
type Option func(*Client)

// WithCredentials sets the InvokeAI account the proxy logs in with when
// InvokeAI runs in multiuser mode.
func WithCredentials(email, password string) Option {
	return func(c *Client) {
		c.auth.email = strings.TrimSpace(email)
		c.auth.password = password
	}
}

func NewClient(baseURL string, timeout time.Duration, log *slog.Logger, opts ...Option) *Client {
	c := &Client{
		// A trailing slash would double up with the API paths; a sub-path
		// (InvokeAI behind a reverse proxy at /invoke) is kept.
		baseURL: strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{
			Timeout: timeout,
		},
		log: log,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// readError turns a non-success response into an error carrying InvokeAI's message.
func readError(what string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf("%s: InvokeAI refused the login (status 401): %s", what, strings.TrimSpace(string(body)))
	case http.StatusForbidden:
		return fmt.Errorf("%s: the InvokeAI account lacks permission (status 403): %s", what, strings.TrimSpace(string(body)))
	}
	return fmt.Errorf("%s failed (status %d): %s", what, resp.StatusCode, strings.TrimSpace(string(body)))
}

// getJSON fetches path and decodes the JSON response into out.
func (c *Client) getJSON(ctx context.Context, what, path string, out any) error {
	resp, err := c.do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return readError(what, resp)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", what, err)
	}
	return nil
}

// EnqueueBatch submits a workflow graph to the default queue.
func (c *Client) EnqueueBatch(ctx context.Context, graph Graph) (*EnqueueBatchResponse, error) {
	reqBody := EnqueueBatchRequest{
		Batch: Batch{
			Graph: graph,
			Runs:  1,
		},
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal enqueue request: %w", err)
	}

	c.log.Debug("enqueuing batch")

	resp, err := c.do(ctx, http.MethodPost, "/api/v1/queue/default/enqueue_batch", body, "application/json")
	if err != nil {
		return nil, fmt.Errorf("enqueue request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, readError("enqueue", resp)
	}

	var result EnqueueBatchResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode enqueue response: %w", err)
	}

	c.log.Debug("batch enqueued", "batch_id", result.Batch.BatchID, "items", result.Enqueued)
	return &result, nil
}

// UploadImage stores an image in InvokeAI and returns its image_name, which is
// what an ImageField in a graph refers to. Graph fields cannot carry raw image
// bytes, so any input image has to be uploaded first.
//
// A non-zero width and height makes InvokeAI resize the image on the way in.
// img2img needs this: the latents an i2l node produces carry the image's own
// dimensions, and denoising fails on a tensor mismatch if the graph was told a
// different width or height.
func (c *Client) UploadImage(ctx context.Context, data []byte, filename string, width, height int) (string, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition",
		fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	h.Set("Content-Type", contentTypeFor(data))
	part, err := mw.CreatePart(h)
	if err != nil {
		return "", fmt.Errorf("build upload form: %w", err)
	}
	if _, err := part.Write(data); err != nil {
		return "", fmt.Errorf("write upload form: %w", err)
	}
	if width > 0 && height > 0 {
		if err := mw.WriteField("resize_to",
			fmt.Sprintf(`{"width":%d,"height":%d}`, width, height)); err != nil {
			return "", fmt.Errorf("write resize_to: %w", err)
		}
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	resp, err := c.do(ctx, http.MethodPost, "/api/v1/images/upload?image_category=user&is_intermediate=true",
		body.Bytes(), mw.FormDataContentType())
	if err != nil {
		return "", fmt.Errorf("upload image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", readError("upload image", resp)
	}

	var dto struct {
		ImageName string `json:"image_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&dto); err != nil {
		return "", fmt.Errorf("decode upload response: %w", err)
	}
	if dto.ImageName == "" {
		return "", fmt.Errorf("upload returned no image_name")
	}

	c.log.Debug("image uploaded", "image_name", dto.ImageName, "bytes", len(data))
	return dto.ImageName, nil
}

// contentTypeFor sniffs the image type; InvokeAI rejects a wrong one.
func contentTypeFor(data []byte) string {
	if ct := http.DetectContentType(data); strings.HasPrefix(ct, "image/") {
		return ct
	}
	return "image/png"
}

// GetQueueItemStatus polls the status of a queue item.
func (c *Client) GetQueueItemStatus(ctx context.Context, itemID int) (*QueueItemStatus, error) {
	var status QueueItemStatus
	if err := c.getJSON(ctx, "get queue item", fmt.Sprintf("/api/v1/queue/default/i/%d", itemID), &status); err != nil {
		return nil, err
	}
	if status.Error == "" {
		status.Error = status.ErrorMessage
	}
	return &status, nil
}

// GetImageBytes fetches the generated image by name.
func (c *Client) GetImageBytes(ctx context.Context, imageName string) ([]byte, string, error) {
	resp, err := c.do(ctx, http.MethodGet, "/api/v1/images/i/"+url.PathEscape(imageName)+"/full", nil, "")
	if err != nil {
		return nil, "", fmt.Errorf("fetch image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", readError("fetch image", resp)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read image body: %w", err)
	}

	contentType := resp.Header.Get("Content-Type")
	return data, contentType, nil
}

// PollUntilComplete polls a queue item until it reaches a terminal state.
// Returns the final status. Use WaitForCompletion for WebSocket-based waiting.
func (c *Client) PollUntilComplete(ctx context.Context, itemID int, interval time.Duration) (*QueueItemStatus, error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			status, err := c.GetQueueItemStatus(ctx, itemID)
			if err != nil {
				if errors.Is(err, ErrCredentialsRequired) {
					return nil, err
				}
				c.log.Warn("poll error", "item_id", itemID, "error", err)
				continue
			}

			c.log.Debug("poll status", "item_id", itemID, "status", status.Status)

			switch status.Status {
			case "completed", "failed", "canceled":
				return status, nil
			}
		}
	}
}

// GetQueueItemDetail fetches the full detail of a queue item including session results.
func (c *Client) GetQueueItemDetail(ctx context.Context, itemID int) (*QueueItemDetail, error) {
	var detail QueueItemDetail
	if err := c.getJSON(ctx, "get queue item detail", fmt.Sprintf("/api/v1/queue/default/i/%d", itemID), &detail); err != nil {
		return nil, err
	}
	return &detail, nil
}

// GetImageNames extracts all image names from a completed queue item's results.
func (c *Client) GetImageNames(detail *QueueItemDetail) []string {
	var names []string
	for _, out := range detail.Session.Results {
		if out.Image != nil && out.Image.ImageName != "" {
			names = append(names, out.Image.ImageName)
		}
	}
	return names
}

// Version returns InvokeAI's version. The route needs no login.
func (c *Client) Version(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/app/version", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", readError("version", resp)
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", fmt.Errorf("decode version: %w", err)
	}
	return v.Version, nil
}

// QueueStatus returns the counts of the default queue. In multiuser mode
// InvokeAI counts only the logged-in account's items unless it is an admin.
func (c *Client) QueueStatus(ctx context.Context) (*QueueStatus, error) {
	var s struct {
		Queue QueueStatus `json:"queue"`
	}
	if err := c.getJSON(ctx, "queue status", "/api/v1/queue/default/status", &s); err != nil {
		return nil, err
	}
	return &s.Queue, nil
}

// ListModels returns every model installed in InvokeAI.
func (c *Client) ListModels(ctx context.Context) ([]Model, error) {
	var result struct {
		Models []Model `json:"models"`
	}
	if err := c.getJSON(ctx, "list models", "/api/v2/models/", &result); err != nil {
		return nil, err
	}
	return result.Models, nil
}
