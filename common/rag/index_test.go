package rag

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestShortQueryAndStaleChunks(t *testing.T) {
	t.Setenv("GOAI_ALLOW_EMPTY_INDEX", "1")
	cfg := Config{EmbeddingModel: "fake", EmbeddingBaseURL: "http://embed", QdrantURL: "http://db", Collection: "test", ProjectRoot: t.TempDir(), TopK: 5}
	stale := chunkPointID("old.txt", 2)
	deleted := false
	client := &http.Client{Timeout: time.Second, Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		body := "{}"
		switch {
		case strings.HasSuffix(r.URL.Path, "/scroll"):
			body = fmt.Sprintf(`{"result":{"points":[{"id":"%s","payload":{"source":"old.txt","chunk_id":2}},{"id":"unrelated","payload":{"source":"other","chunk_id":0}}]}}`, stale)
		case strings.HasSuffix(r.URL.Path, "/delete"):
			b, _ := io.ReadAll(r.Body)
			deleted = strings.Contains(string(b), stale) && !strings.Contains(string(b), "unrelated")
		case strings.HasSuffix(r.URL.Path, "/embed"):
			body = `{"embeddings":[[1]]}`
		case strings.HasSuffix(r.URL.Path, "/search"):
			body = `{"result":[{"score":1,"payload":{"text":"世界语","source":"世界语.txt","chunk_id":0}}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	svc := &Service{cfg: cfg, embedder: &Embedder{cfg, client}, qdrant: &QdrantClient{cfg, client}}
	if err := svc.IndexFromInfo(context.Background()); err != nil || !deleted {
		t.Fatal(err, deleted)
	}
	got, err := svc.RetrieveHits(context.Background(), "世界语", 1)
	if err != nil || len(got) != 1 {
		t.Fatal(err, got)
	}
}
