package invoke_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/Pfannkuchensack/openaiapi2invokeai-go/internal/invoke"
)

// Run with: INVOKE_URL=http://192.168.178.58:9090 go test -v ./internal/invoke/
// For InvokeAI in multiuser mode (the default since 7.0) also set
// INVOKE_EMAIL and INVOKE_PASSWORD.

func getClient(t *testing.T) *invoke.Client {
	t.Helper()
	invokeURL := os.Getenv("INVOKE_URL")
	if invokeURL == "" {
		t.Skip("INVOKE_URL not set, skipping integration test")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return invoke.NewClient(invokeURL, 5*time.Minute, log,
		invoke.WithCredentials(os.Getenv("INVOKE_EMAIL"), os.Getenv("INVOKE_PASSWORD")))
}

// TestIntegrationRoundTripWithoutModels runs the whole generation path (upload,
// enqueue, Socket.IO wait, results, image download) with nodes that need no
// model, so it works against any InvokeAI, including a fresh multiuser one.
func TestIntegrationRoundTripWithoutModels(t *testing.T) {
	client := getClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if st := client.AuthStatus(ctx); st.Error != "" {
		t.Fatalf("auth: %s", st.Error)
	} else {
		t.Logf("auth: multiuser=%v logged_in=%v user=%s admin=%v", st.Multiuser, st.LoggedIn, st.User, st.IsAdmin)
	}

	if _, err := client.ListModels(ctx); err != nil {
		t.Fatalf("list models: %v", err)
	}
	if _, err := client.QueueStatus(ctx); err != nil {
		t.Fatalf("queue status: %v", err)
	}

	// A small PNG to upload as input image.
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := range img.Pix {
		img.Pix[i] = 200
	}
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	uploaded, err := client.UploadImage(ctx, buf.Bytes(), "input.png", 0, 0)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}

	graph := invoke.Graph{
		"id": "roundtrip",
		"nodes": map[string]any{
			"resize": map[string]any{
				"id": "resize", "type": "img_resize", "use_cache": false, "is_intermediate": false,
				"image": map[string]any{"image_name": uploaded}, "width": 32, "height": 16,
			},
		},
		"edges": []any{},
	}
	resp, err := client.EnqueueBatch(ctx, graph)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	itemID := resp.ItemIDs[0]

	status, err := client.WaitForCompletion(ctx, resp.Batch.BatchID, itemID)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if status.Status != "completed" {
		t.Fatalf("status %s: %s", status.Status, status.Error)
	}

	detail, err := client.GetQueueItemDetail(ctx, itemID)
	if err != nil {
		t.Fatalf("detail: %v", err)
	}
	names := client.GetImageNames(detail)
	if len(names) != 1 {
		t.Fatalf("got %d images, want 1", len(names))
	}
	data, ct, err := client.GetImageBytes(ctx, names[0])
	if err != nil {
		t.Fatalf("fetch image: %v", err)
	}
	if len(data) < 8 || string(data[1:4]) != "PNG" {
		t.Fatalf("not a PNG (%s, %d bytes)", ct, len(data))
	}
	t.Logf("generated %s: %d bytes (%s)", names[0], len(data), ct)
}

func TestIntegrationFetchExistingImage(t *testing.T) {
	client := getClient(t)
	ctx := context.Background()

	// Fetch detail of a known completed item to get image names
	detail, err := client.GetQueueItemDetail(ctx, 11853)
	if err != nil {
		t.Fatalf("get item detail: %v", err)
	}

	if detail.Status != "completed" {
		t.Fatalf("expected completed, got %s", detail.Status)
	}

	names := client.GetImageNames(detail)
	if len(names) == 0 {
		t.Fatal("no images found in results")
	}

	t.Logf("found %d images", len(names))

	// Fetch first image
	imgData, contentType, err := client.GetImageBytes(ctx, names[0])
	if err != nil {
		t.Fatalf("fetch image: %v", err)
	}
	t.Logf("image %s: %d bytes, content-type: %s", names[0], len(imgData), contentType)
}

func TestIntegrationEnqueueAndWait(t *testing.T) {
	client := getClient(t)

	workflowFile := os.Getenv("INVOKE_TEST_WORKFLOW")
	if workflowFile == "" {
		t.Skip("INVOKE_TEST_WORKFLOW not set, skipping enqueue test")
	}

	data, err := os.ReadFile(workflowFile)
	if err != nil {
		t.Fatalf("read workflow file: %v", err)
	}

	var graph invoke.Graph
	if err := json.Unmarshal(data, &graph); err != nil {
		t.Fatalf("parse workflow: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Enqueue
	resp, err := client.EnqueueBatch(ctx, graph)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	if len(resp.ItemIDs) == 0 {
		t.Fatal("no items enqueued")
	}

	itemID := resp.ItemIDs[0]
	batchID := resp.Batch.BatchID
	t.Logf("enqueued item_id=%d batch_id=%s", itemID, batchID)

	// Wait for completion
	status, err := client.WaitForCompletion(ctx, batchID, itemID)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}

	t.Logf("final status: %s", status.Status)
	if status.Status != "completed" {
		t.Fatalf("expected completed, got %s (error: %s)", status.Status, status.Error)
	}

	// Fetch results
	detail, err := client.GetQueueItemDetail(ctx, itemID)
	if err != nil {
		t.Fatalf("get detail: %v", err)
	}

	names := client.GetImageNames(detail)
	t.Logf("produced %d images", len(names))
	for _, name := range names {
		imgData, ct, err := client.GetImageBytes(ctx, name)
		if err != nil {
			t.Errorf("fetch image %s: %v", name, err)
			continue
		}
		t.Logf("  %s: %d bytes (%s)", name, len(imgData), ct)
	}
}
