package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

type QdrantClient struct {
	cfg    Config
	client *http.Client
}

func NewQdrantClient(cfg Config) *QdrantClient {
	return &QdrantClient{
		cfg: cfg,
		client: &http.Client{
			Timeout: 60 * time.Second,
		},
	}
}

func (q *QdrantClient) EnsureCollection(ctx context.Context) error {
	url := q.cfg.QdrantURL + "/collections/" + q.cfg.Collection
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := q.client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}

	createBody := map[string]interface{}{ //检查到集合不存在，开始创建
		"vectors": map[string]interface{}{
			"size":     q.cfg.EmbeddingDim,
			"distance": "Cosine",
		},
	}
	data, _ := json.Marshal(createBody)
	req, err = http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err = q.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("create collection failed %d: %s", resp.StatusCode, string(b))
	}
	return nil
}

type qdrantPoint struct {
	ID      string                 `json:"id"`
	Vector  []float32              `json:"vector"`
	Payload map[string]interface{} `json:"payload"`
}

func (q *QdrantClient) Upsert(ctx context.Context, points []qdrantPoint) error {
	if len(points) == 0 {
		return nil
	}
	body := map[string]interface{}{"points": points}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	url := q.cfg.QdrantURL + "/collections/" + q.cfg.Collection + "/points?wait=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := q.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("upsert points failed %d: %s", resp.StatusCode, string(b))
	}
	return nil
}

type searchResult struct {
	Result []struct {
		Payload map[string]interface{} `json:"payload"`
		Score   float64                `json:"score"`
	} `json:"result"`
}

func (q *QdrantClient) Search(ctx context.Context, vector []float32, limit int) ([]RetrievalHit, error) {
	body := map[string]interface{}{
		"vector":          vector,
		"limit":           limit,
		"with_payload":    true,
		"score_threshold": q.cfg.MinScore,
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	url := q.cfg.QdrantURL + "/collections/" + q.cfg.Collection + "/points/search"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := q.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("search failed %d: %s", resp.StatusCode, string(respBody))
	}

	var result searchResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, err
	}

	hits := make([]RetrievalHit, 0, len(result.Result))
	seen := make(map[string]bool)
	for rank, hit := range result.Result {
		if text, ok := hit.Payload["text"].(string); ok && text != "" && !seen[text] {
			seen[text] = true
			source, _ := hit.Payload["source"].(string)
			chunkID := 0
			if raw, ok := hit.Payload["chunk_id"].(float64); ok {
				chunkID = int(raw)
			}
			hits = append(hits, RetrievalHit{
				Text: text, Source: source, ChunkID: chunkID,
				Score: hit.Score, Rank: rank + 1,
			})
		}
	}
	return hits, nil
}

// Scan only GoAI-owned deterministic IDs. Never remove unrelated collection data.
func (q *QdrantClient) indexed(ctx context.Context) (map[string]string, error) {
	existing := map[string]string{}
	var offset json.RawMessage
	for {
		body := map[string]any{"limit": 128, "with_payload": []string{"source", "chunk_id", "digest"}, "with_vector": false}
		if len(offset) > 0 {
			body["offset"] = offset
		}
		var page struct {
			Result struct {
				Points []struct {
					ID      any
					Payload struct {
						Source, Digest string
						Chunk          *int `json:"chunk_id"`
					}
				}
				Next json.RawMessage `json:"next_page_offset"`
			}
		}
		if err := q.post(ctx, "scroll", body, &page); err != nil {
			return nil, err
		}
		for _, pt := range page.Result.Points {
			p := pt.Payload
			if p.Chunk != nil && p.Source != "" && pt.ID == chunkPointID(p.Source, *p.Chunk) {
				existing[pt.ID.(string)] = p.Digest
			}
		}
		if len(page.Result.Next) == 0 || string(page.Result.Next) == "null" {
			return existing, nil
		}
		if bytes.Equal(offset, page.Result.Next) {
			return nil, fmt.Errorf("repeated Qdrant cursor")
		}
		offset = page.Result.Next
	}
}
func (q *QdrantClient) post(ctx context.Context, action string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", q.cfg.QdrantURL+"/collections/"+q.cfg.Collection+"/points/"+action, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := q.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("Qdrant %s status %d", action, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
