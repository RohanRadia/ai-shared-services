// Package embed turns text into a 768-dimensional vector.
//
// The default embedder hashes tokens into a fixed vector. That is enough to
// exercise hybrid search locally and in CI, and it shares vocabulary with the
// full-text index. It is not a semantic model. Production should set
// EMBEDDER=vertex (gemini-embedding-001, outputDimensionality 768) or
// EMBEDDER=openai for any OpenAI-compatible endpoint.
package embed

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"strings"

	"github.com/example-org/ai-context-layer/internal/config"
)

const Dimensions = 768

// Embedder embeds a batch of texts. Vectors are L2-normalised.
type Embedder interface {
	Dimensions() int
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// New builds the embedder named by configuration.
func New(cfg config.Config) (Embedder, error) {
	switch strings.ToLower(cfg.Embedder) {
	case "", "hash":
		return Hash{}, nil
	case "vertex":
		if cfg.VertexProject == "" {
			return nil, fmt.Errorf("EMBEDDER=vertex requires VERTEX_PROJECT")
		}
		return &Vertex{
			Project:  cfg.VertexProject,
			Location: cfg.VertexLocation,
			Model:    cfg.VertexEmbedModel,
		}, nil
	case "openai":
		if cfg.OpenAIBaseURL == "" || cfg.OpenAIAPIKey == "" || cfg.OpenAIEmbedModel == "" {
			return nil, fmt.Errorf("EMBEDDER=openai requires OPENAI_BASE_URL, OPENAI_API_KEY and OPENAI_EMBED_MODEL")
		}
		return &OpenAI{
			BaseURL: cfg.OpenAIBaseURL,
			APIKey:  cfg.OpenAIAPIKey,
			Model:   cfg.OpenAIEmbedModel,
		}, nil
	default:
		return nil, fmt.Errorf("unknown EMBEDDER %q (hash, vertex, openai)", cfg.Embedder)
	}
}

// Hash is a feature-hashing embedder. Shared tokens land in the same
// dimensions, so cosine similarity tracks lexical overlap.
type Hash struct{}

func (Hash) Dimensions() int { return Dimensions }

func (Hash) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = hashVec(text)
	}
	return out, nil
}

func hashVec(text string) []float32 {
	v := make([]float32, Dimensions)
	fields := strings.Fields(strings.ToLower(text))
	if len(fields) == 0 {
		v[0] = 1
		return v
	}
	for _, tok := range fields {
		sum := sha256.Sum256([]byte(tok))
		idx := int(binary.BigEndian.Uint32(sum[:4]) % uint32(Dimensions))
		sign := float32(1)
		if sum[4]&1 == 1 {
			sign = -1
		}
		v[idx] += sign
	}
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	norm = math.Sqrt(norm)
	if norm == 0 {
		return v
	}
	inv := float32(1 / norm)
	for i := range v {
		v[i] *= inv
	}
	return v
}
