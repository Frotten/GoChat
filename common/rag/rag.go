package rag

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/uuid"
)

var (
	globalService *Service
	once          sync.Once
)

type Service struct {
	cfg      Config
	embedder *Embedder
	qdrant   *QdrantClient
}

// RetrievalHit is one ranked vector-search result with provenance.
type RetrievalHit struct {
	Text    string  `json:"text"`
	Source  string  `json:"source"`
	ChunkID int     `json:"chunk_id"`
	Score   float64 `json:"score"`
	Rank    int     `json:"rank"`
}

func GetService() *Service {
	once.Do(func() {
		cfg := LoadConfig()
		globalService = &Service{
			cfg:      cfg,
			embedder: NewEmbedder(cfg),
			qdrant:   NewQdrantClient(cfg),
		}
	})
	return globalService
}

func (s *Service) Enabled() bool {
	return s.cfg.Enabled()
}

// IndexFromInfo 扫描 PROJECT_ROOT 下的 .txt 文件并写入 Qdrant
func (s *Service) IndexFromInfo(ctx context.Context) error {
	if !s.Enabled() {
		return fmt.Errorf("RAG is not configured: set OLLAMA_EMBEDDING_MODEL, QDRANT_HTTP_URL and QDRANT_COLLECTION in Env.env")
	}
	if info, err := os.Lstat(s.cfg.ProjectRoot); err != nil || !info.IsDir() {
		return fmt.Errorf("RAG source directory unavailable; existing index retained")
	}
	if err := s.qdrant.EnsureCollection(ctx); err != nil {
		return err
	}

	var files []string
	err := filepath.Walk(s.cfg.ProjectRoot, func(path string, info os.FileInfo, err error) error {
		//匿名回调函数，filepath.Walk会遍历指定目录下的所有文件和子目录，并对每个文件或目录调用这个函数
		//用来获取所有的.txt文件路径
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if strings.EqualFold(filepath.Ext(path), ".txt") ||
			strings.EqualFold(filepath.Ext(path), ".md") ||
			strings.EqualFold(filepath.Ext(path), ".go") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	old, err := s.qdrant.indexed(ctx)
	if err != nil {
		return err
	}
	total := 0
	for _, filePath := range files {
		data, err := os.ReadFile(filePath)
		if err != nil {
			return err
		}
		//固定大小滑动窗口分割，通过字符数硬性切割，但通过重叠来弥补语义断裂的问题
		chunks := splitText(string(data), s.cfg.ChunkSize, s.cfg.ChunkOverlap)
		rel, _ := filepath.Rel(s.cfg.ProjectRoot, filePath)
		for i, chunk := range chunks {
			pointID := chunkPointID(rel, i)
			digest := fmt.Sprintf("%x", sha256.Sum256([]byte(s.cfg.EmbeddingModel+"\x00"+chunk)))
			prev := old[pointID]
			delete(old, pointID)
			if prev == digest {
				continue
			}
			vec, err := s.embedder.Embed(ctx, chunk)
			if err != nil {
				return fmt.Errorf("embed %s chunk %d: %w", rel, i, err)
			}

			point := qdrantPoint{
				ID:     pointID,
				Vector: vec,
				Payload: map[string]interface{}{
					"text":   chunk,
					"source": rel, "digest": digest,
					"chunk_id": i,
				},
			}
			if err := s.qdrant.Upsert(ctx, []qdrantPoint{point}); err != nil {
				return err
			}
			total++
		}
		log.Printf("[RAG] indexed %s (%d chunks)", rel, len(chunks))
	}
	if len(old) > 0 && len(files) == 0 && os.Getenv("GOAI_ALLOW_EMPTY_INDEX") != "1" {
		return fmt.Errorf("empty RAG directory; existing index retained")
	}
	if len(old) > 0 {
		ids := make([]string, 0, len(old))
		for id := range old {
			ids = append(ids, id)
		}
		if err := s.qdrant.post(ctx, "delete?wait=true", map[string]any{"points": ids}, nil); err != nil {
			return err
		}
	}
	log.Printf("[RAG] index complete: %d points from %d files", total, len(files))
	return nil
}

// Retrieve 根据用户问题检索相关文档片段
func (s *Service) Retrieve(ctx context.Context, query string) string {
	hits, err := s.RetrieveHits(ctx, query, s.cfg.TopK)
	if err != nil {
		log.Printf("[RAG] retrieve error: %v", err)
		return ""
	}
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	for _, hit := range hits {
		b.WriteString(fmt.Sprintf("[%d] 来源: %s#%d\n%s\n\n", hit.Rank, hit.Source, hit.ChunkID, hit.Text))
	}
	return strings.TrimSpace(b.String())
}

// RetrieveHits returns ranked chunks with source metadata for evaluation and observability.
func (s *Service) RetrieveHits(ctx context.Context, query string, limit int) ([]RetrievalHit, error) {
	query = strings.TrimSpace(query)
	if !s.Enabled() || query == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = s.cfg.TopK
	}
	vec, err := s.embedder.Embed(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	hits, err := s.qdrant.Search(ctx, vec, limit)
	if err != nil {
		return nil, fmt.Errorf("search query: %w", err)
	}
	return hits, nil
}

// chunkPointID 生成 Qdrant 要求的 UUID（同一文件+分块索引可稳定复现，便于重复索引覆盖）
func chunkPointID(source string, chunkIndex int) string {
	name := fmt.Sprintf("%s:%d", source, chunkIndex)
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(name)).String()
}
